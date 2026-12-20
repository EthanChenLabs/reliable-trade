package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/mq"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/outbox"
)

func requireRabbitMQ(t *testing.T) string {
	t.Helper()
	u := os.Getenv("RT_TEST_RABBITMQ_URL")
	if u == "" {
		t.Skip("RT_TEST_RABBITMQ_URL not set")
	}
	return u
}

func dialTestMQ(t *testing.T, brokerURL string) *mq.Conn {
	t.Helper()
	c, err := mq.Dial(config.RabbitMQConfig{
		URL:          brokerURL,
		ReconnectMin: 50 * time.Millisecond,
		ReconnectMax: 200 * time.Millisecond,
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("dial rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func cleanupTestQueues(t *testing.T, conn *mq.Conn, prefix string, consumers ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ch, err := conn.Channel(ctx)
		if err != nil {
			return
		}
		defer func() { _ = ch.Close() }()
		for _, c := range consumers {
			m, r, d := outbox.QueueNames(prefix, c)
			_, _ = ch.QueueDelete(m, false, false, false)
			_, _ = ch.QueueDelete(r, false, false, false)
			_, _ = ch.QueueDelete(d, false, false, false)
		}
	})
}

func drainRelayForTenant(t *testing.T, relay *outbox.Relay, tenantID uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var pending int64
		must(t, env.db.Raw(`SELECT COUNT(*) FROM outbox_events WHERE tenant_id = ? AND status = 'PENDING'`, tenantID).Scan(&pending).Error)
		if pending == 0 {
			return
		}
		_, _, err := relay.RunOnce(context.Background())
		must(t, err)
	}
	t.Fatalf("timed out draining outbox for tenant %d", tenantID)
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func insertNotificationTx(ctx context.Context, tx *gorm.DB, env outbox.Envelope) error {
	p, err := outbox.DecodePayload[outbox.OrderPaidPayload](env)
	if err != nil {
		return err
	}
	return tx.WithContext(ctx).Create(&outbox.OrderNotification{
		TenantID:      env.TenantID,
		EventID:       env.EventID,
		OrderNo:       p.OrderNo,
		PaymentNo:     p.PaymentNo,
		Amount:        p.Amount,
		Currency:      p.Currency,
		SchemaVersion: env.SchemaVersion,
		Note:          p.Note,
		CreatedAt:     time.Now().UTC(),
	}).Error
}

// TestOutboxEndToEndRedeliveryAndConcurrency 覆盖：
// 1. 支付回调同事务写 outbox_events -> Relay 以 Publisher Confirm 发布；
// 2. 3 个并发消费者 + 重复投递 5 份同一事件，逐事件核对去重与业务副作用严格只发生 1 次；
// 3. 退款申请写 outbox_events -> Relay 发布 -> refund.executor 重复投递下只退款/回补库存 1 次，对账零差异。
func TestOutboxEndToEndRedeliveryAndConcurrency(t *testing.T) {
	conn := dialTestMQ(t, requireRabbitMQ(t))
	prefix := fmt.Sprintf("rt.test.%s.", randHex(4))
	orderConsumer := "order.notifier." + randHex(3)
	refundConsumer := "refund.executor." + randHex(3)
	cleanupTestQueues(t, conn, prefix, orderConsumer, refundConsumer)

	orderSpec := outbox.ConsumerSpec{
		Name:           orderConsumer,
		RoutingKeys:    []string{outbox.EventOrderPaid},
		MinVersion:     1,
		MaxVersion:     1,
		MaxRetries:     2,
		RetryBaseDelay: 50 * time.Millisecond,
		Prefetch:       5,
		QueuePrefix:    prefix,
	}
	refundSpec := outbox.ConsumerSpec{
		Name:           refundConsumer,
		RoutingKeys:    []string{outbox.EventRefundRequested},
		MinVersion:     1,
		MaxVersion:     1,
		MaxRetries:     2,
		RetryBaseDelay: 50 * time.Millisecond,
		Prefetch:       5,
		QueuePrefix:    prefix,
	}
	must(t, outbox.EnsureTopology(context.Background(), conn, orderSpec, refundSpec))

	f := newTenant(t, 10)
	orderNo, total := f.mustCreateOrder(t, line{SKU: "SKU-A", Quantity: 2})
	payNo := f.mustCreatePayment(t, orderNo)
	cb := callback(t, paySuccess(t, payNo, total), env.cfg.Payment.MockSecret)
	if cb.Code != http.StatusOK || cb.Body["result"] != "APPLIED" {
		t.Fatalf("pay callback: %d %s", cb.Code, cb.Raw)
	}

	// 验证同事务写入 outbox_events（PENDING）
	eventID := "evt_order_paid_" + orderNo
	var ob outbox.Event
	must(t, env.db.Where("tenant_id = ? AND event_id = ?", f.TenantID, eventID).Take(&ob).Error)
	if ob.Status != outbox.StatusPending || ob.EventType != outbox.EventOrderPaid || ob.SchemaVersion != 1 {
		t.Fatalf("unexpected outbox row: %+v", ob)
	}

	// 启动 3 个并发 order.notifier 消费者
	stopCtx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var handlerCalls atomic.Int32
	for range 3 {
		c := outbox.NewConsumer(env.db, conn, orderSpec, slog.New(slog.DiscardHandler))
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.RunTx(stopCtx, stopCtx, func(ctx context.Context, tx *gorm.DB, e outbox.Envelope) error {
				if e.EventID == eventID {
					handlerCalls.Add(1)
				}
				return insertNotificationTx(ctx, tx, e)
			})
		}()
	}

	// Relay 发布 + 人为额外重复投递 5 份相同 event_id
	relay := outbox.NewRelay(env.db, conn, env.cfg.Outbox, "v0.4-test", slog.New(slog.DiscardHandler))
	drainRelayForTenant(t, relay, f.TenantID)
	must(t, env.db.Where("id = ?", ob.ID).Take(&ob).Error)
	if ob.Status != outbox.StatusPublished || ob.PublishedAt == nil {
		t.Fatalf("outbox not marked PUBLISHED: %+v", ob)
	}

	dupBody, err := outbox.EncodeEnvelope(outbox.Envelope{
		EventID: eventID, EventType: outbox.EventOrderPaid, SchemaVersion: 1,
		TenantID: f.TenantID, AggregateType: "order", AggregateID: orderNo,
		OccurredAt: time.Now().UTC(), Payload: json.RawMessage(ob.Payload),
	})
	must(t, err)
	mainQ, _, _ := outbox.QueueNames(prefix, orderConsumer)
	for range 5 {
		must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, mainQ, amqp.Publishing{
			ContentType: "application/json", DeliveryMode: amqp.Persistent,
			MessageId: eventID, Type: outbox.EventOrderPaid, Body: dupBody,
		}))
	}

	waitUntil(t, 5*time.Second, "order notification consumed once", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo) == 1
	})
	// 等待队列消化全部重复投递
	waitUntil(t, 5*time.Second, "main queue drained", func() bool {
		return queueMessages(t, conn, mainQ) == 0
	})
	if got := f.count(t, `SELECT COUNT(*) FROM mq_consumed_events WHERE tenant_id = ? AND consumer = ? AND event_id = ?`, orderConsumer, eventID); got != 1 {
		t.Fatalf("mq_consumed_events count=%d, want 1", got)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo); got != 1 {
		t.Fatalf("order_notifications count=%d, want 1", got)
	}
	if handlerCalls.Load() != 1 {
		t.Fatalf("business handler invoked %d times, want 1", handlerCalls.Load())
	}

	// 申请用户退款 -> Outbox -> refund.executor 消费并重复投递一次，验证只退款 1 次且库存回补守恒
	refResp := do(t, http.MethodPost, "/api/v1/orders/"+orderNo+"/refunds", f.Token, nil,
		map[string]string{"Idempotency-Key": "ref-ob-" + randHex(6)})
	if refResp.Code != http.StatusCreated {
		t.Fatalf("request refund: %d %s", refResp.Code, refResp.Raw)
	}
	refundNo := refResp.Body["refund_no"].(string)
	refEventID := "evt_refund_req_" + refundNo

	paySvc := payment.NewService(env.orders)
	refConsumer := outbox.NewConsumer(env.db, conn, refundSpec, slog.New(slog.DiscardHandler))
	wg.Add(1)
	go func() {
		defer wg.Done()
		refConsumer.RunDirect(stopCtx, stopCtx, func(ctx context.Context, e outbox.Envelope) (bool, error) {
			p, err := outbox.DecodePayload[outbox.RefundRequestedPayload](e)
			if err != nil {
				return false, err
			}
			done, err := outbox.IsConsumed(ctx, env.db, refundConsumer, e.EventID)
			if err != nil || done {
				return done, err
			}
			if _, err := paySvc.ExecuteRefund(ctx, env.db, payment.RefundCandidate{ID: p.RefundID, TenantID: e.TenantID},
				env.cfg.Payment.MockSecret, env.cfg.Payment.MockRefundResult); err != nil {
				return false, err
			}
			var dup bool
			err = env.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var rerr error
				dup, rerr = outbox.RecordConsumed(ctx, tx, refundConsumer, e, time.Now().UTC())
				return rerr
			})
			return dup, err
		})
	}()

	drainRelayForTenant(t, relay, f.TenantID)
	waitUntil(t, 5*time.Second, "refund completed via MQ", func() bool {
		return f.orderStatus(t, orderNo) == "REFUNDED"
	})
	// 再重投 2 次同一退款事件，确保不重复回补库存
	var refOB outbox.Event
	must(t, env.db.Where("tenant_id = ? AND event_id = ?", f.TenantID, refEventID).Take(&refOB).Error)
	refBody, err := outbox.EncodeEnvelope(outbox.Envelope{
		EventID: refEventID, EventType: outbox.EventRefundRequested, SchemaVersion: 1,
		TenantID: f.TenantID, AggregateType: "refund", AggregateID: refundNo,
		OccurredAt: time.Now().UTC(), Payload: json.RawMessage(refOB.Payload),
	})
	must(t, err)
	refQ, _, _ := outbox.QueueNames(prefix, refundConsumer)
	for range 2 {
		must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, refQ, amqp.Publishing{
			ContentType: "application/json", DeliveryMode: amqp.Persistent,
			MessageId: refEventID, Type: outbox.EventRefundRequested, Body: refBody,
		}))
	}
	waitUntil(t, 5*time.Second, "refund queue drained", func() bool {
		return queueMessages(t, conn, refQ) == 0
	})

	stop()
	wg.Wait()
	if s := f.stock(t, "SKU-A"); s.Available != 10 || s.Reserved != 0 {
		t.Fatalf("stock after refund: %+v, want available=10 reserved=0", s)
	}
	f.assertStockInvariants(t, "SKU-A", 10)
	f.assertReconciled(t)
}

// TestMQCommitBeforeAckCrash 演练「DB 事务提交成功、发送 AMQP ACK 前进程退出」：
// RabbitMQ 重投消息后，消费者命中 mq_consumed_events 唯一键直接去重并 ACK，业务副作用严格为 1。
func TestMQCommitBeforeAckCrash(t *testing.T) {
	conn := dialTestMQ(t, requireRabbitMQ(t))
	prefix := fmt.Sprintf("rt.test.%s.", randHex(4))
	consumerName := "crash.before.ack." + randHex(3)
	cleanupTestQueues(t, conn, prefix, consumerName)

	var crashedOnce atomic.Bool
	var sideEffects atomic.Int32
	spec := outbox.ConsumerSpec{
		Name:           consumerName,
		RoutingKeys:    []string{outbox.EventOrderPaid},
		MinVersion:     1,
		MaxVersion:     1,
		MaxRetries:     2,
		RetryBaseDelay: 50 * time.Millisecond,
		QueuePrefix:    prefix,
		BeforeAck: func(env outbox.Envelope) error {
			if crashedOnce.CompareAndSwap(false, true) {
				return errors.New("simulated crash right after commit before ack")
			}
			return nil
		},
	}
	must(t, outbox.EnsureTopology(context.Background(), conn, spec))

	f := newTenant(t, 5)
	orderNo := "O-CRASH-" + randHex(4)
	eventID := "evt_crash_" + randHex(6)
	payload, _ := json.Marshal(outbox.OrderPaidPayload{
		OrderNo: orderNo, PaymentNo: "P1", Amount: 1000, Currency: "CNY", PaidAt: time.Now().UTC(),
	})
	body, err := outbox.EncodeEnvelope(outbox.Envelope{
		EventID: eventID, EventType: outbox.EventOrderPaid, SchemaVersion: 1,
		TenantID: f.TenantID, AggregateType: "order", AggregateID: orderNo,
		OccurredAt: time.Now().UTC(), Payload: payload,
	})
	must(t, err)

	mainQ, _, _ := outbox.QueueNames(prefix, consumerName)
	must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, mainQ, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent,
		MessageId: eventID, Type: outbox.EventOrderPaid, Body: body,
	}))

	stopCtx, stop := context.WithCancel(context.Background())
	c := outbox.NewConsumer(env.db, conn, spec, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.RunTx(stopCtx, stopCtx, func(ctx context.Context, tx *gorm.DB, e outbox.Envelope) error {
			sideEffects.Add(1)
			return insertNotificationTx(ctx, tx, e)
		})
	}()

	waitUntil(t, 10*time.Second, "redelivered event acked after crash", func() bool {
		return crashedOnce.Load() &&
			f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo) == 1 &&
			queueMessages(t, conn, mainQ) == 0
	})
	stop()
	<-done

	if sideEffects.Load() != 1 {
		t.Fatalf("sideEffects=%d, want 1 (must deduplicate redelivery after commit)", sideEffects.Load())
	}
	if got := f.count(t, `SELECT COUNT(*) FROM mq_consumed_events WHERE tenant_id = ? AND consumer = ? AND event_id = ?`, consumerName, eventID); got != 1 {
		t.Fatalf("consumed rows=%d, want 1", got)
	}
}

// TestMQDualVersionCompatibilityUpgradeAndDLQReplay 演练：
// 1. 旧版 v1 消息由新版消费者（[1,2]）处理成功；
// 2. 新版兼容消息（含未知新增字段，v1）由旧版消费者（[1,1]）处理成功；
// 3. 新版不兼容消息（v2）被旧版消费者隔离至 DLQ（unsupported_version），dry-run 查看不丢失；
// 4. 升级消费者至 [1,2] 后执行 ReplayDLQ，v2 消息重放并处理成功。
func TestMQDualVersionCompatibilityUpgradeAndDLQReplay(t *testing.T) {
	conn := dialTestMQ(t, requireRabbitMQ(t))
	prefix := fmt.Sprintf("rt.test.%s.", randHex(4))
	oldConsumerName := "dual.old." + randHex(3)
	newConsumerName := "dual.new." + randHex(3)
	cleanupTestQueues(t, conn, prefix, oldConsumerName, newConsumerName)

	oldSpec := outbox.ConsumerSpec{
		Name: oldConsumerName, RoutingKeys: []string{outbox.EventOrderPaid},
		MinVersion: 1, MaxVersion: 1, MaxRetries: 2, RetryBaseDelay: 50 * time.Millisecond, QueuePrefix: prefix,
	}
	newSpec := outbox.ConsumerSpec{
		Name: newConsumerName, RoutingKeys: []string{outbox.EventOrderPaid},
		MinVersion: 1, MaxVersion: 2, MaxRetries: 2, RetryBaseDelay: 50 * time.Millisecond, QueuePrefix: prefix,
	}
	must(t, outbox.EnsureTopology(context.Background(), conn, oldSpec, newSpec))

	f := newTenant(t, 5)
	oldMainQ, _, oldDLQ := outbox.QueueNames(prefix, oldConsumerName)
	newMainQ, _, _ := outbox.QueueNames(prefix, newConsumerName)

	// 1. 旧版 v1 最小消息 -> 新版消费者 [1,2]
	oOld := "O-OLD-" + randHex(4)
	eOld := "evt_old_" + randHex(5)
	oldMsg := fmt.Sprintf(`{"event_id":%q,"event_type":"order.paid","schema_version":1,"tenant_id":%d,"aggregate_type":"order","aggregate_id":%q,"occurred_at":"2026-12-20T08:00:00Z","payload":{"order_no":%q,"payment_no":"P-OLD","amount":1000,"currency":"CNY","paid_at":"2026-12-20T08:00:00Z"}}`,
		eOld, f.TenantID, oOld, oOld)
	must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, newMainQ, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, MessageId: eOld, Type: outbox.EventOrderPaid, Body: []byte(oldMsg),
	}))

	// 2. 新版兼容消息（额外未知字段，schema_version=1）-> 旧版消费者 [1,1]
	oCompat := "O-CMP-" + randHex(4)
	eCompat := "evt_cmp_" + randHex(5)
	compatMsg := fmt.Sprintf(`{"event_id":%q,"event_type":"order.paid","schema_version":1,"tenant_id":%d,"aggregate_type":"order","aggregate_id":%q,"producer":"v0.4.1","extra_envelope":"ignored","occurred_at":"2026-12-20T08:00:00Z","payload":{"order_no":%q,"payment_no":"P-CMP","amount":2000,"currency":"CNY","paid_at":"2026-12-20T08:00:00Z","note":"compat-note","unknown_nested":{"k":1}}}`,
		eCompat, f.TenantID, oCompat, oCompat)
	must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, oldMainQ, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, MessageId: eCompat, Type: outbox.EventOrderPaid, Body: []byte(compatMsg),
	}))

	// 3. 新版不兼容消息（schema_version=2）-> 先投递给旧版消费者 [1,1]，应立即进入 DLQ
	oV2 := "O-V2-" + randHex(4)
	eV2 := "evt_v2_" + randHex(5)
	v2Msg := fmt.Sprintf(`{"event_id":%q,"event_type":"order.paid","schema_version":2,"tenant_id":%d,"aggregate_type":"order","aggregate_id":%q,"producer":"v0.5.0","occurred_at":"2026-12-20T08:00:00Z","payload":{"order_no":%q,"payment_no":"P-V2","amount":3000,"currency":"CNY","paid_at":"2026-12-20T08:00:00Z","note":"v2-only"}}`,
		eV2, f.TenantID, oV2, oV2)
	must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, oldMainQ, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, MessageId: eV2, Type: outbox.EventOrderPaid, Body: []byte(v2Msg),
	}))

	stopOld, cancelOld := context.WithCancel(context.Background())
	stopNew, cancelNew := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		outbox.NewConsumer(env.db, conn, oldSpec, slog.New(slog.DiscardHandler)).RunTx(stopOld, stopOld, insertNotificationTx)
	}()
	go func() {
		defer wg.Done()
		outbox.NewConsumer(env.db, conn, newSpec, slog.New(slog.DiscardHandler)).RunTx(stopNew, stopNew, insertNotificationTx)
	}()

	waitUntil(t, 5*time.Second, "old->new and compat->old processed, v2 routed to DLQ", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, oOld) == 1 &&
			f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, oCompat) == 1 &&
			queueMessages(t, conn, oldDLQ) == 1
	})
	cancelOld()
	cancelNew()
	wg.Wait()

	// Dry-run 查看 DLQ：确认原因为 unsupported_version，且消息原样留在 DLQ 中
	dryRep, err := outbox.ReplayDLQ(context.Background(), conn, outbox.ReplayOptions{
		Consumer: oldConsumerName, QueuePrefix: prefix, DryRun: true,
	})
	must(t, err)
	if dryRep.Scanned != 1 || dryRep.Replayed != 0 || len(dryRep.Entries) != 1 ||
		dryRep.Entries[0].Reason != outbox.DLQReasonUnsupportedVersion || dryRep.Entries[0].SchemaVersion != 2 {
		t.Fatalf("unexpected dry-run report: %+v", dryRep)
	}
	if queueMessages(t, conn, oldDLQ) != 1 {
		t.Fatal("dry-run must leave message in DLQ")
	}

	// 4. 将 oldConsumer 升级为支持 [1,2]，再从 DLQ 重放 unsupported_version 消息
	upgradedSpec := oldSpec
	upgradedSpec.MaxVersion = 2
	stopUp, cancelUp := context.WithCancel(context.Background())
	upDone := make(chan struct{})
	go func() {
		defer close(upDone)
		outbox.NewConsumer(env.db, conn, upgradedSpec, slog.New(slog.DiscardHandler)).RunTx(stopUp, stopUp, insertNotificationTx)
	}()

	rep, err := outbox.ReplayDLQ(context.Background(), conn, outbox.ReplayOptions{
		Consumer: oldConsumerName, QueuePrefix: prefix, Reason: outbox.DLQReasonUnsupportedVersion,
	})
	must(t, err)
	if rep.Replayed != 1 || rep.Skipped != 0 {
		t.Fatalf("unexpected replay report: %+v", rep)
	}
	waitUntil(t, 5*time.Second, "replayed v2 event processed by upgraded consumer", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ? AND schema_version = 2`, oV2) == 1
	})
	cancelUp()
	<-upDone
}

// TestMQRetriesExhaustedDLQAndReplay 演练：
// 消费临时失败触发延迟重试队列（失败事务回滚不留去重记录）-> 耗尽次数入 DLQ -> 修复后重放成功。
func TestMQRetriesExhaustedDLQAndReplay(t *testing.T) {
	conn := dialTestMQ(t, requireRabbitMQ(t))
	prefix := fmt.Sprintf("rt.test.%s.", randHex(4))
	consumerName := "retry.dlq." + randHex(3)
	cleanupTestQueues(t, conn, prefix, consumerName)

	spec := outbox.ConsumerSpec{
		Name:           consumerName,
		RoutingKeys:    []string{outbox.EventOrderPaid},
		MinVersion:     1,
		MaxVersion:     1,
		MaxRetries:     2,
		RetryBaseDelay: 60 * time.Millisecond,
		QueuePrefix:    prefix,
	}
	must(t, outbox.EnsureTopology(context.Background(), conn, spec))

	f := newTenant(t, 5)
	orderNo := "O-RETRY-" + randHex(4)
	eventID := "evt_retry_" + randHex(5)
	payload, _ := json.Marshal(outbox.OrderPaidPayload{
		OrderNo: orderNo, PaymentNo: "P-R", Amount: 1500, Currency: "CNY", PaidAt: time.Now().UTC(),
	})
	body, err := outbox.EncodeEnvelope(outbox.Envelope{
		EventID: eventID, EventType: outbox.EventOrderPaid, SchemaVersion: 1,
		TenantID: f.TenantID, AggregateType: "order", AggregateID: orderNo,
		OccurredAt: time.Now().UTC(), Payload: payload,
	})
	must(t, err)

	mainQ, _, dlqQ := outbox.QueueNames(prefix, consumerName)
	must(t, conn.PublishConfirm(context.Background(), outbox.ExchangeDirect, mainQ, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent, MessageId: eventID, Type: outbox.EventOrderPaid, Body: body,
	}))

	var failMode atomic.Bool
	failMode.Store(true)
	var attempts atomic.Int32
	stopCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbox.NewConsumer(env.db, conn, spec, slog.New(slog.DiscardHandler)).RunTx(stopCtx, stopCtx, func(ctx context.Context, tx *gorm.DB, e outbox.Envelope) error {
			attempts.Add(1)
			if failMode.Load() {
				return errors.New("downstream temporary error")
			}
			return insertNotificationTx(ctx, tx, e)
		})
	}()

	// 初始 1 次 + 重试 2 次 = 3 次失败后进入 DLQ
	waitUntil(t, 8*time.Second, "message moved to DLQ after max retries", func() bool {
		return queueMessages(t, conn, dlqQ) == 1
	})
	if attempts.Load() != 3 {
		t.Fatalf("attempts=%d, want 3 (1 initial + 2 retries)", attempts.Load())
	}
	// 失败时事务必须回滚：去重表和业务表均无残留记录
	if got := f.count(t, `SELECT COUNT(*) FROM mq_consumed_events WHERE tenant_id = ? AND consumer = ? AND event_id = ?`, consumerName, eventID); got != 0 {
		t.Fatalf("failed attempts left dedup row: %d", got)
	}
	if got := f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo); got != 0 {
		t.Fatalf("failed attempts left side effect: %d", got)
	}

	// 恢复正常处理并从 DLQ 重放
	failMode.Store(false)
	rep, err := outbox.ReplayDLQ(context.Background(), conn, outbox.ReplayOptions{
		Consumer: consumerName, QueuePrefix: prefix, Reason: outbox.DLQReasonMaxRetriesExceeded,
	})
	must(t, err)
	if rep.Replayed != 1 || rep.Entries[0].RetryCount != 2 {
		t.Fatalf("unexpected replay report: %+v", rep)
	}
	waitUntil(t, 5*time.Second, "replayed event succeeded", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo) == 1
	})
	stop()
	<-done
}

// TestOutboxBrokerOutageAndRollbackCoexistence 演练：
// 1. RabbitMQ 中断期间产生支付与退款，Outbox 留在 PENDING 不丢失；
// 2. 模拟应用回滚至旧版 worker（直接从 MySQL 扫描执行退款）；
// 3. RabbitMQ 恢复并重新升级后，Outbox 自动补发，order.notifier 补记通知，refund.executor 幂等跳过已完成退款，对账零差异。
func TestOutboxBrokerOutageAndRollbackCoexistence(t *testing.T) {
	proxy := newAMQPFaultProxy(t, requireRabbitMQ(t))
	conn := dialTestMQ(t, proxy.url)
	prefix := fmt.Sprintf("rt.test.%s.", randHex(4))
	orderConsumer := "outage.order." + randHex(3)
	refundConsumer := "outage.refund." + randHex(3)
	cleanupTestQueues(t, conn, prefix, orderConsumer, refundConsumer)

	orderSpec := outbox.ConsumerSpec{
		Name: orderConsumer, RoutingKeys: []string{outbox.EventOrderPaid},
		MinVersion: 1, MaxVersion: 1, MaxRetries: 2, RetryBaseDelay: 50 * time.Millisecond, QueuePrefix: prefix,
	}
	refundSpec := outbox.ConsumerSpec{
		Name: refundConsumer, RoutingKeys: []string{outbox.EventRefundRequested},
		MinVersion: 1, MaxVersion: 1, MaxRetries: 2, RetryBaseDelay: 50 * time.Millisecond, QueuePrefix: prefix,
	}
	must(t, outbox.EnsureTopology(context.Background(), conn, orderSpec, refundSpec))

	// 先清空共享测试库中其他测试遗留的 PENDING 事件，避免影响断网批次观察。
	relayCfg := env.cfg.Outbox
	relayCfg.BatchSize = 200
	relay := outbox.NewRelay(env.db, conn, relayCfg, "v0.4-test", slog.New(slog.DiscardHandler))
	for {
		pub, _, err := relay.RunOnce(context.Background())
		must(t, err)
		if pub == 0 {
			break
		}
	}

	// 1. 切断 RabbitMQ
	proxy.cut()
	waitUntil(t, 5*time.Second, "rabbitmq disconnected", func() bool { return !conn.Connected() })

	// 2. 断网期间完成下单、支付与退款申请（MySQL 写入成功，Outbox 写入 PENDING）
	f := newTenant(t, 8)
	orderNo, total := f.mustCreateOrder(t, line{SKU: "SKU-A", Quantity: 3})
	payNo := f.mustCreatePayment(t, orderNo)
	cb := callback(t, paySuccess(t, payNo, total), env.cfg.Payment.MockSecret)
	if cb.Code != http.StatusOK {
		t.Fatalf("pay callback while mq down: %d %s", cb.Code, cb.Raw)
	}
	refResp := do(t, http.MethodPost, "/api/v1/orders/"+orderNo+"/refunds", f.Token, nil,
		map[string]string{"Idempotency-Key": "outage-ref-" + randHex(6)})
	if refResp.Code != http.StatusCreated {
		t.Fatalf("refund request while mq down: %d %s", refResp.Code, refResp.Raw)
	}
	refundNo := refResp.Body["refund_no"].(string)

	// Relay 尝试投递失败，事件留在 PENDING 且记录 last_error，不丢失
	_, failed, err := relay.RunOnce(context.Background())
	if err != nil || failed < 2 {
		t.Fatalf("expected relay failures while mq down: failed=%d err=%v", failed, err)
	}
	if pending := f.count(t, `SELECT COUNT(*) FROM outbox_events WHERE tenant_id = ? AND status = 'PENDING'`); pending != 2 {
		t.Fatalf("expected 2 pending outbox events, got %d", pending)
	}

	// 3. 模拟回滚到 V0.3 worker：直接扫 MySQL 执行退款，无需依赖 MQ
	paySvc := payment.NewService(env.orders)
	var refID uint64
	must(t, env.db.Raw(`SELECT id FROM refunds WHERE tenant_id = ? AND refund_no = ?`, f.TenantID, refundNo).Scan(&refID).Error)
	applied, err := paySvc.ExecuteRefund(context.Background(), env.db, payment.RefundCandidate{ID: refID, TenantID: f.TenantID},
		env.cfg.Payment.MockSecret, env.cfg.Payment.MockRefundResult)
	if err != nil || !applied {
		t.Fatalf("v0.3 fallback refund execution: applied=%v err=%v", applied, err)
	}

	// 4. 恢复 RabbitMQ 并重新升级到 V0.4：重置 next_attempt_at 立即补发，验证恢复且不重复退款
	proxy.restore()
	waitUntil(t, 10*time.Second, "rabbitmq reconnected", func() bool { return conn.Connected() })
	must(t, env.db.Exec(`UPDATE outbox_events SET next_attempt_at = ? WHERE tenant_id = ? AND status = 'PENDING'`,
		time.Now().UTC().Add(-time.Second), f.TenantID).Error)

	stopCtx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		outbox.NewConsumer(env.db, conn, orderSpec, slog.New(slog.DiscardHandler)).RunTx(stopCtx, stopCtx, insertNotificationTx)
	}()
	go func() {
		defer wg.Done()
		outbox.NewConsumer(env.db, conn, refundSpec, slog.New(slog.DiscardHandler)).RunDirect(stopCtx, stopCtx, func(ctx context.Context, e outbox.Envelope) (bool, error) {
			p, err := outbox.DecodePayload[outbox.RefundRequestedPayload](e)
			if err != nil {
				return false, err
			}
			if _, err := paySvc.ExecuteRefund(ctx, env.db, payment.RefundCandidate{ID: p.RefundID, TenantID: e.TenantID},
				env.cfg.Payment.MockSecret, env.cfg.Payment.MockRefundResult); err != nil {
				return false, err
			}
			var dup bool
			err = env.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var rerr error
				dup, rerr = outbox.RecordConsumed(ctx, tx, refundConsumer, e, time.Now().UTC())
				return rerr
			})
			return dup, err
		})
	}()

	drainRelayForTenant(t, relay, f.TenantID)
	waitUntil(t, 5*time.Second, "both pending events recovered", func() bool {
		return f.count(t, `SELECT COUNT(*) FROM order_notifications WHERE tenant_id = ? AND order_no = ?`, orderNo) == 1 &&
			f.count(t, `SELECT COUNT(*) FROM mq_consumed_events WHERE tenant_id = ? AND consumer = ?`, refundConsumer) == 1
	})
	stop()
	wg.Wait()

	if pending := f.count(t, `SELECT COUNT(*) FROM outbox_events WHERE tenant_id = ? AND status = 'PENDING'`); pending != 0 {
		t.Fatalf("expected 0 pending outbox events after recovery, got %d", pending)
	}
	if s := f.stock(t, "SKU-A"); s.Available != 8 || s.Reserved != 0 {
		t.Fatalf("stock after recovery: %+v, want available=8 reserved=0", s)
	}
	f.assertStockInvariants(t, "SKU-A", 8)
	f.assertReconciled(t)
}

func queueMessages(t *testing.T, conn *mq.Conn, name string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ch, err := conn.Channel(ctx)
	if err != nil {
		t.Fatalf("inspect queue %s: %v", name, err)
	}
	defer func() { _ = ch.Close() }()
	q, err := ch.QueueDeclarePassive(name, true, false, false, false, nil)
	if err != nil {
		t.Fatalf("queue inspect %s: %v", name, err)
	}
	return q.Messages
}

type amqpFaultProxy struct {
	url      string
	upstream string
	ln       net.Listener

	mu      sync.Mutex
	blocked bool
	conns   map[net.Conn]struct{}
}

func newAMQPFaultProxy(t *testing.T, brokerURL string) *amqpFaultProxy {
	t.Helper()
	u, err := url.Parse(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	upstream := u.Host
	if u.Port() == "" {
		upstream = net.JoinHostPort(u.Hostname(), "5672")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u.Host = ln.Addr().String()
	p := &amqpFaultProxy{url: u.String(), upstream: upstream, ln: ln, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	return p
}

func (p *amqpFaultProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		blocked := p.blocked
		p.mu.Unlock()
		if blocked {
			_ = in.Close()
			continue
		}
		out, err := net.DialTimeout("tcp", p.upstream, 3*time.Second)
		if err != nil {
			_ = in.Close()
			continue
		}
		p.mu.Lock()
		p.conns[in], p.conns[out] = struct{}{}, struct{}{}
		p.mu.Unlock()
		pipe := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
		}
		go pipe(out, in)
		go pipe(in, out)
	}
}

func (p *amqpFaultProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = true
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *amqpFaultProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = false
}
