// Command devtool 是本地联调工具（仅用于开发环境）。
//
//	devtool seed                                   创建演示租户、用户、商品与库存（可重复执行）
//	devtool token  -tenant 1 -user 1 [-ttl 24h]    仅限本地调试，绕过登录直接签发 JWT
//	devtool mockpay -payment P... -amount 1990 [-result SUCCESS|FAILED] [-txn T...] [-repeat 3]
//	devtool mockrefund -refund R... -amount 1990 [-attempt 1] [-result SUCCESS|FAILED] [-repeat 3]
//	                                               以模拟渠道身份发送签名回调，-repeat 演示重复投递
//	devtool mq-replay -consumer order.notifier [-reason unsupported_version] [-event-id ...] [-limit 100] [-dry-run]
//	                                               查看或安全重放指定消费者的死信队列消息
//
// 读取与 server 相同的配置（-config / RT_CONFIG / RT_* 环境变量）。
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/mq"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "devtool:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: devtool seed | token | mockpay | mockrefund | mq-replay  (-h for flags)")
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configPath := fs.String("config", "", "配置文件路径（也可用 RT_CONFIG）")
	switch cmd {
	case "seed":
		_ = fs.Parse(args)
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		return seed(cfg)
	case "token":
		tid := fs.Uint64("tenant", 1, "tenant id")
		uid := fs.Uint64("user", 1, "user id")
		ttl := fs.Duration("ttl", 24*time.Hour, "token lifetime")
		_ = fs.Parse(args)
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		v, err := auth.NewHS256(cfg.Auth.JWTSecret)
		if err != nil {
			return err
		}
		now := time.Now()
		tok, err := v.Sign(auth.Claims{Subject: fmt.Sprint(*uid), TenantID: *tid, IssuedAt: now.Unix(), ExpiresAt: now.Add(*ttl).Unix()})
		if err != nil {
			return err
		}
		fmt.Println(tok)
		return nil
	case "mockpay", "mockrefund":
		kind := "payment"
		var attempt int
		if cmd == "mockrefund" {
			kind = "refund"
			fs.IntVar(&attempt, "attempt", 1, "refund attempt number")
		}
		url := fs.String("url", "http://127.0.0.1:8080/api/v1/"+kind+"s/callbacks/mock", "callback endpoint")
		pno := fs.String(kind, "", kind+"_no (required)")
		amount := fs.Int64("amount", 0, "amount in cents (required)")
		currency := fs.String("currency", "CNY", "currency")
		result := fs.String("result", mockchannel.ResultSuccess, "SUCCESS | FAILED")
		txn := fs.String("txn", "", "channel_txn_id (default random)")
		repeat := fs.Int("repeat", 1, "deliver the same notification N times")
		_ = fs.Parse(args)
		if *pno == "" || *amount <= 0 {
			return fmt.Errorf("%s: -%s and -amount are required", cmd, kind)
		}
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		if *txn == "" {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			*txn = "MOCKTXN" + strings.ToUpper(hex.EncodeToString(b))
		}
		var body []byte
		var sig string
		if cmd == "mockrefund" {
			body, sig = mockchannel.EncodeRefund(cfg.Payment.MockSecret, mockchannel.RefundNotification{
				RefundNo: *pno, Attempt: attempt, ChannelTxnID: *txn, Result: strings.ToUpper(*result), Amount: *amount, Currency: *currency})
		} else {
			body, sig = mockchannel.Encode(cfg.Payment.MockSecret, mockchannel.PaymentNotification{
				PaymentNo: *pno, ChannelTxnID: *txn, Result: strings.ToUpper(*result), Amount: *amount, Currency: *currency})
		}
		for i := 1; i <= *repeat; i++ {
			req, err := http.NewRequest(http.MethodPost, *url, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(mockchannel.SignatureHeader, sig)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			fmt.Printf("delivery %d: %d %s\n", i, resp.StatusCode, strings.TrimSpace(string(b)))
		}
		return nil
	case "mq-replay":
		consumer := fs.String("consumer", "", "目标消费者名，如 order.notifier / refund.executor (required)")
		prefix := fs.String("queue-prefix", outbox.DefaultQueuePrefix, "队列前缀")
		reason := fs.String("reason", "", "按 x-dlq-reason 过滤（如 unsupported_version / max_retries_exceeded）")
		eventID := fs.String("event-id", "", "只重放指定 event_id")
		limit := fs.Int("limit", 100, "单次最多扫描/重放条数")
		dryRun := fs.Bool("dry-run", false, "只查看死信队列内容，不重放")
		_ = fs.Parse(args)
		if *consumer == "" {
			return errors.New("mq-replay: -consumer is required")
		}
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		return replayDLQ(cfg, outbox.ReplayOptions{
			Consumer:    *consumer,
			QueuePrefix: *prefix,
			Reason:      *reason,
			EventID:     *eventID,
			Limit:       *limit,
			DryRun:      *dryRun,
		})
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// seed 写入演示数据：租户 demo（id 由数据库分配）、用户 demo@example.com、三个商品各 100 件库存。
func seed(cfg config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log := logger.New(os.Stderr, "warn", "text")
	db, err := database.Open(ctx, cfg.MySQL, log)
	if err != nil {
		return err
	}
	defer database.Close(db)

	stmts := []string{
		`INSERT INTO tenants (code, name) VALUES ('demo', 'Demo Tenant') ON DUPLICATE KEY UPDATE name = VALUES(name)`,
		`INSERT INTO users (tenant_id, email, password_hash, role)
		   SELECT id, 'demo@example.com', '!dev-seed-no-login', 'CUSTOMER' FROM tenants WHERE code = 'demo'
		   ON DUPLICATE KEY UPDATE role = VALUES(role)`,
		`INSERT INTO products (tenant_id, sku, name, price_amount, currency)
		   SELECT t.id, p.sku, p.name, p.price, 'CNY' FROM tenants t
		   JOIN (SELECT 'SKU-001' sku, 'Coffee Beans 1kg' name, 12900 price
		         UNION ALL SELECT 'SKU-002', 'Pour-over Kettle', 25900
		         UNION ALL SELECT 'SKU-003', 'Paper Filters x100', 1990) p
		   WHERE t.code = 'demo'
		   ON DUPLICATE KEY UPDATE name = VALUES(name)`,
		`INSERT INTO inventories (tenant_id, product_id, available, reserved)
		   SELECT p.tenant_id, p.id, 100, 0 FROM products p JOIN tenants t ON t.id = p.tenant_id
		   WHERE t.code = 'demo'
		   ON DUPLICATE KEY UPDATE product_id = product_id`,
	}
	for _, s := range stmts {
		if err := db.WithContext(ctx).Exec(s).Error; err != nil {
			return err
		}
	}
	var ids struct{ TenantID, UserID uint64 }
	err = db.WithContext(ctx).Raw(`SELECT t.id AS tenant_id, u.id AS user_id FROM tenants t
		JOIN users u ON u.tenant_id = t.id AND u.email = 'demo@example.com' WHERE t.code = 'demo'`).Scan(&ids).Error
	if err != nil {
		return err
	}
	fmt.Printf("seeded: tenant_id=%d user_id=%d skus=SKU-001,SKU-002,SKU-003 (100 each)\n", ids.TenantID, ids.UserID)
	fmt.Println("register a new customer with tenant_code=demo, then log in at /api/v1/auth/login")
	return nil
}

func replayDLQ(cfg config.Config, opts outbox.ReplayOptions) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	log := logger.New(os.Stderr, "warn", "text")
	conn, err := mq.Dial(cfg.RabbitMQ, log)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	rep, err := outbox.ReplayDLQ(ctx, conn, opts)
	if err != nil {
		return err
	}
	mode := "replay"
	if opts.DryRun {
		mode = "dry-run"
	}
	fmt.Printf("dlq %s (%s): scanned=%d replayed=%d skipped=%d\n", rep.Queue, mode, rep.Scanned, rep.Replayed, rep.Skipped)
	for _, e := range rep.Entries {
		fmt.Printf("  event_id=%s type=%s v=%d reason=%s retries=%d replayed=%v err=%q\n",
			e.EventID, e.EventType, e.SchemaVersion, e.Reason, e.RetryCount, e.Replayed, e.LastError)
	}
	return nil
}
