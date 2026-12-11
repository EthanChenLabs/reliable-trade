// Command reconcile 是订单、支付、库存的对账脚本（只读，不修改业务数据）。
//
//	reconcile [-tenant 0] [-since 24h | -from T -to T] [-grace 5m] [-dry-run] [-format text|json]
//
// 检查项见 internal/reconcile。默认对全部租户、最近 24 小时创建的订单与收到的回调做检查，
// 并把结果写入 reconciliation_runs / reconciliation_issues；-dry-run 只输出报告。
//
// 退出码：0 = 无 ERROR 级问题；2 = 存在 ERROR 级问题（-strict 时 WARN 也算）；1 = 运行失败。
// 便于在 cron / CI / 发布后检查里直接用退出码判断。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/logger"
	"github.com/EthanChenLabs/reliable-trade/internal/reconcile"
)

const exitIssues = 2

func main() {
	code, err := run(os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reconcile:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

type flags struct {
	configPath string
	tenant     uint64
	since      time.Duration
	from, to   string
	grace      time.Duration
	dryRun     bool
	strict     bool
	format     string
}

func parseFlags(args []string) (flags, reconcile.Options, error) {
	var f flags
	fs := flag.NewFlagSet("reconcile", flag.ContinueOnError)
	fs.StringVar(&f.configPath, "config", "", "配置文件路径（也可用 RT_CONFIG）")
	fs.Uint64Var(&f.tenant, "tenant", 0, "只对账该租户；0 = 全部租户")
	fs.DurationVar(&f.since, "since", 24*time.Hour, "窗口 = [now-since, now)；与 -from 互斥")
	fs.StringVar(&f.from, "from", "", "窗口起点（RFC 3339，UTC 或带时区）")
	fs.StringVar(&f.to, "to", "", "窗口终点（RFC 3339，默认 now）")
	fs.DurationVar(&f.grace, "grace", 5*time.Minute, "超过支付截止多久仍未关闭才报 ORDER_OVERDUE")
	fs.BoolVar(&f.dryRun, "dry-run", false, "只输出报告，不写 reconciliation_* 表")
	fs.BoolVar(&f.strict, "strict", false, "WARN 级问题也返回退出码 2")
	fs.StringVar(&f.format, "format", "text", "text | json")
	if err := fs.Parse(args); err != nil {
		return f, reconcile.Options{}, err
	}
	if f.format != "text" && f.format != "json" {
		return f, reconcile.Options{}, fmt.Errorf("unknown -format %q", f.format)
	}
	now := time.Now().UTC()
	opts := reconcile.Options{TenantID: f.tenant, OverdueGrace: f.grace, DryRun: f.dryRun, To: now, From: now.Add(-f.since)}
	if f.to != "" {
		t, err := time.Parse(time.RFC3339, f.to)
		if err != nil {
			return f, opts, fmt.Errorf("-to: %w", err)
		}
		opts.To = t.UTC()
		opts.From = opts.To.Add(-f.since)
	}
	if f.from != "" {
		t, err := time.Parse(time.RFC3339, f.from)
		if err != nil {
			return f, opts, fmt.Errorf("-from: %w", err)
		}
		opts.From = t.UTC()
	}
	if !opts.From.Before(opts.To) {
		return f, opts, errors.New("window is empty: -from must be before -to")
	}
	return f, opts, nil
}

func run(args []string, out io.Writer) (int, error) {
	f, opts, err := parseFlags(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, nil
		}
		return 1, err
	}
	cfg, err := config.Load(f.configPath)
	if err != nil {
		return 1, err
	}
	log := logger.New(os.Stderr, cfg.Log.Level, cfg.Log.Format, "service", cfg.App.Name, "component", "reconcile")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	db, err := database.Open(ctx, cfg.MySQL, log)
	if err != nil {
		return 1, err
	}
	defer database.Close(db)

	start := time.Now()
	rep, err := reconcile.Run(ctx, db, opts)
	if err != nil {
		return 1, err
	}
	log.Info("reconcile finished", "run_id", rep.RunID, "tenants", rep.Tenants, "orders", rep.OrdersChecked,
		"errors", rep.Count(reconcile.SeverityError), "warnings", rep.Count(reconcile.SeverityWarn),
		"elapsed", time.Since(start).Round(time.Millisecond).String())

	if err := write(out, f.format, rep); err != nil {
		return 1, err
	}
	return exitCode(rep, f.strict), nil
}

func exitCode(rep reconcile.Report, strict bool) int {
	if rep.Count(reconcile.SeverityError) > 0 || (strict && rep.Count(reconcile.SeverityWarn) > 0) {
		return exitIssues
	}
	return 0
}

func write(w io.Writer, format string, rep reconcile.Report) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	scope := "全部租户"
	if rep.TenantID != 0 {
		scope = fmt.Sprintf("租户 %d", rep.TenantID)
	}
	run := "dry-run，未写库"
	if rep.RunID != 0 {
		run = fmt.Sprintf("run_id=%d", rep.RunID)
	}
	fmt.Fprintf(w, "对账 %s · 窗口 [%s, %s) · %s\n", scope,
		rep.From.Format(time.RFC3339), rep.To.Format(time.RFC3339), run)
	fmt.Fprintf(w, "检查：租户 %d，订单 %d，SKU %d\n", rep.Tenants, rep.OrdersChecked, rep.SKUsChecked)
	fmt.Fprintf(w, "结果：ERROR %d，WARN %d\n", rep.Count(reconcile.SeverityError), rep.Count(reconcile.SeverityWarn))
	if len(rep.Issues) == 0 {
		return nil
	}
	byType := rep.ByType()
	keys := make([]string, 0, len(byType))
	for k := range byType {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintln(w, "\n按类型：")
	for _, k := range keys {
		fmt.Fprintf(w, "  %-24s %d\n", k, byType[k])
	}
	fmt.Fprintln(w, "\n明细：")
	for _, is := range rep.Issues {
		d, _ := json.Marshal(is.Detail)
		fmt.Fprintf(w, "  %-5s tenant=%d %-24s %-32s %s\n", is.Severity, is.TenantID, is.Type, is.RefNo, d)
	}
	return nil
}
