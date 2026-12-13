// Command demo creates and verifies simulated trades for two lab tenants.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
)

var demoTenants = []string{"demo-north", "demo-south"}
var demoSKUs = []string{"DEMO-001", "DEMO-002"}

type tenantResult struct {
	Code          string `json:"tenant"`
	TenantID      uint64 `json:"tenant_id"`
	Email         string `json:"email"`
	Paid          int    `json:"paid"`
	Cancelled     int    `json:"cancelled"`
	ReconcileRun  uint64 `json:"reconcile_run_id,omitempty"`
	OrdersChecked int    `json:"orders_checked"`
	Errors        int    `json:"errors"`
	Warnings      int    `json:"warnings"`
	Failure       string `json:"failure,omitempty"`
}

func main() {
	origin := flag.String("api", "http://127.0.0.1:8080", "实验环境的 server 地址")
	orders := flag.Int("orders", 6, "每租户订单数（2–20），0 只初始化数据和注册账号")
	configPath := flag.String("config", "", "应用配置文件路径，也可设置 RT_CONFIG")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if err := run(ctx, *origin, *configPath, *orders); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, origin, configPath string, count int) error {
	if count != 0 && (count < 2 || count > 20) {
		return errors.New("-orders must be 0 or between 2 and 20")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	switch cfg.App.Env {
	case "local", "test", "dev":
	default:
		return errors.New("demo requires local, test or dev environment configuration")
	}
	password := os.Getenv("RT_DEMO_PASSWORD")
	if password == "" {
		password = rand.Text()
	}
	if len(password) < 8 || len(password) > 72 {
		return errors.New("RT_DEMO_PASSWORD must be 8–72 bytes")
	}

	client, err := newClient(origin, cfg.Payment.MockSecret)
	if err != nil {
		return err
	}
	defer client.http.CloseIdleConnections()
	if err := client.waitReady(ctx); err != nil {
		return err
	}

	log := logger.New(os.Stderr, "warn", "text")
	db, err := database.Open(ctx, cfg.MySQL, log)
	if err != nil {
		return err
	}
	defer database.Close(db)

	runID := "demo-" + strings.ToLower(rand.Text())
	enc := json.NewEncoder(os.Stdout)
	var failures []error
	for index, code := range demoTenants {
		res, err := runTenant(ctx, db, client, code, runID, password, index, count)
		if err != nil {
			res.Failure = err.Error()
			failures = append(failures, fmt.Errorf("%s: %w", code, err))
		}
		if res.TenantID != 0 {
			if err := enc.Encode(res); err != nil {
				return err
			}
		}
	}
	return errors.Join(failures...)
}

func seedTenant(ctx context.Context, db *gorm.DB, code string) (uint64, error) {
	var tenantID uint64
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("INSERT INTO tenants(code,name) VALUES (?,?) ON DUPLICATE KEY UPDATE id=id", code, code).Error; err != nil {
			return err
		}
		if err := tx.Raw("SELECT id FROM tenants WHERE code=? AND status='ACTIVE'", code).Row().Scan(&tenantID); err != nil {
			return err
		}
		for i, sku := range demoSKUs {
			err := tx.Exec("INSERT INTO products(tenant_id,sku,name,price_amount) VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE id=id",
				tenantID, sku, "Synthetic item "+sku, (i+1)*990).Error
			if err != nil {
				return err
			}
			var productID uint64
			if err := tx.Raw("SELECT id FROM products WHERE tenant_id=? AND sku=?", tenantID, sku).Row().Scan(&productID); err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO inventories(tenant_id,product_id,available) VALUES (?,?,100) ON DUPLICATE KEY UPDATE id=id",
				tenantID, productID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return tenantID, err
}

func runTenant(ctx context.Context, db *gorm.DB, client *demoClient, code, runID, password string, index, count int) (tenantResult, error) {
	res := tenantResult{Code: code, Email: runID + "@example.test"}
	var err error
	res.TenantID, err = seedTenant(ctx, db, code)
	if err != nil {
		return res, fmt.Errorf("seed: %w", err)
	}

	token, err := client.registerAndLogin(ctx, code, res.Email, password)
	if err != nil || count == 0 {
		return res, err
	}

	// Include the DB's millisecond timestamp resolution around each batch.
	from := time.Now().UTC().Add(-time.Second)
	expected := make(map[string]string, count)
	for i := 0; i < count; i++ {
		key := fmt.Sprintf("%s-%d-%d", runID, index, i)
		sku := demoSKUs[i/2%len(demoSKUs)]
		no, state, err := client.trade(ctx, token, key, sku, i%2 == 0)
		if err != nil {
			return res, fmt.Errorf("trade %s: %w", key, err)
		}
		expected[no] = state
		if state == order.StatusPaid {
			res.Paid++
		} else {
			res.Cancelled++
		}
	}

	// Confirm that the exact API orders are present for the expected tenant.
	numbers := make([]string, 0, len(expected))
	for no := range expected {
		numbers = append(numbers, no)
	}
	var actual []order.Order
	if err := db.WithContext(ctx).Select("order_no", "status").
		Where("tenant_id = ? AND order_no IN ?", res.TenantID, numbers).Find(&actual).Error; err != nil {
		return res, err
	}
	if len(expected) != count || len(actual) != count {
		return res, fmt.Errorf("expected %d distinct orders for tenant %d, found %d", count, res.TenantID, len(actual))
	}
	for _, row := range actual {
		if expected[row.OrderNo] != row.Status {
			return res, fmt.Errorf("unexpected database status for %s: %s", row.OrderNo, row.Status)
		}
	}

	rep, err := reconcile.Run(ctx, db, reconcile.Options{
		TenantID: res.TenantID, From: from, To: time.Now().UTC().Add(time.Second),
	})
	if err != nil {
		return res, fmt.Errorf("reconcile: %w", err)
	}
	res.ReconcileRun, res.OrdersChecked = rep.RunID, rep.OrdersChecked
	res.Errors, res.Warnings = rep.Count(reconcile.SeverityError), rep.Count(reconcile.SeverityWarn)
	if res.Errors != 0 || res.OrdersChecked < count {
		return res, fmt.Errorf("reconcile run %d checked %d orders with %d errors", res.ReconcileRun, res.OrdersChecked, res.Errors)
	}
	return res, nil
}

// Check that the target answers before seeding any rows.
func (c *demoClient) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		var status struct{ Status string }
		err := c.request(ctx, http.MethodGet, "/readyz", "", nil, nil, &status, http.StatusOK)
		if err == nil && status.Status == "ok" {
			return nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return fmt.Errorf("server readiness: %w", ctx.Err())
		}
	}
}
