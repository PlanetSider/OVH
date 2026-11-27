package purchase

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ovh-buy/server/internal/app"
	"github.com/ovh-buy/server/internal/config"
	"github.com/ovh-buy/server/internal/db"
	"github.com/ovh-buy/server/internal/logger"
	"github.com/ovh-buy/server/internal/storage"
	"github.com/ovh-buy/server/internal/types"
)

func newOrderStatusTestState(t *testing.T) *app.State {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	lg := logger.New(filepath.Join(dir, "test.log"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	st := app.NewState(storage.Paths{DataDir: dir}, config.New(database), lg, database)
	st.Accounts = []types.OVHAccount{{ID: "eu", Name: "主号", Endpoint: "ovh-eu"}}
	return st
}

func TestOrderStatusNoticeSwitchesDefaultOn(t *testing.T) {
	cfg := types.Config{}
	for name, on := range map[string]bool{
		"付款校验": cfg.IsNotifyOrderVerified(),
		"付款交付": cfg.IsNotifyOrderDelivered(),
		"取消":   cfg.IsNotifyOrderCancelled(),
		"补材料":  cfg.IsNotifyOrderDocuments(),
	} {
		if !on {
			t.Fatalf("%s通知默认应为开", name)
		}
	}
	off := false
	cfg.NotifyOrderVerified = &off
	cfg.NotifyOrderDelivered = &off
	cfg.NotifyOrderCancelled = &off
	cfg.NotifyOrderDocuments = &off
	if cfg.IsNotifyOrderVerified() || cfg.IsNotifyOrderDelivered() || cfg.IsNotifyOrderCancelled() || cfg.IsNotifyOrderDocuments() {
		t.Fatal("显式关闭后不应再发")
	}
}

func TestApplyOrderStatusReturnsTransitionAndKeepsDeliveringAt(t *testing.T) {
	st := newOrderStatusTestState(t)
	st.History = []types.PurchaseHistoryEntry{{
		ID:           "h1",
		OrderID:      "123",
		OrderStatus:  "checking",
		PurchaseTime: "2026-11-27T20:46:28",
	}}

	changed, from, entry := applyOrderStatus(st, "h1", "delivering")
	if !changed || from != "checking" {
		t.Fatalf("checking → delivering: changed=%v from=%q", changed, from)
	}
	if entry.DeliveringAt == "" {
		t.Fatal("进入 delivering 时应记录 DeliveringAt")
	}
	first := entry.DeliveringAt

	// 同状态重复刷新不算变化，并且不能把首次进入时间往后推。
	changed, _, entry = applyOrderStatus(st, "h1", "delivering")
	if changed {
		t.Fatal("同状态重复刷新不应算状态变化")
	}
	if entry.DeliveringAt != first {
		t.Fatalf("DeliveringAt 被重复刷新改写: %q → %q", first, entry.DeliveringAt)
	}

	changed, from, entry = applyOrderStatus(st, "h1", "delivered")
	if !changed || from != "delivering" {
		t.Fatalf("delivering → delivered: changed=%v from=%q", changed, from)
	}
	if entry.OrderStatus != "delivered" {
		t.Fatalf("OrderStatus=%q", entry.OrderStatus)
	}
}

func TestOrderStatusPriceTextFollowsDisplayMode(t *testing.T) {
	amount := 14.99
	entry := types.PurchaseHistoryEntry{Price: &types.PriceInfo{
		WithTax:      &amount,
		CurrencyCode: "EUR",
	}}

	cfg := types.Config{DisplayMode: types.DisplayModeOff}
	got := orderStatusPriceText(cfg, entry)
	if got != "€14.99（含税）" {
		t.Fatalf("只显示原币种: %q", got)
	}

	// both 模式在汇率服务未启动时也只能显示原币（不印假数字）。
	cfg.DisplayMode = types.DisplayModeBoth
	got = orderStatusPriceText(cfg, entry)
	if !strings.HasPrefix(got, "€14.99") || !strings.HasSuffix(got, "（含税）") {
		t.Fatalf("原币种 + 人民币: %q", got)
	}

	// 没有价格就不出现价格行。
	if got := orderStatusPriceText(cfg, types.PurchaseHistoryEntry{}); got != "" {
		t.Fatalf("无价格时应返回空: %q", got)
	}
}

func TestBuildOrderVerifiedMessage(t *testing.T) {
	st := newOrderStatusTestState(t)
	amount := 14.99
	entry := types.PurchaseHistoryEntry{
		ID:           "h1",
		AccountID:    "eu",
		OrderID:      "12345678",
		PlanCode:     "KS-LE-1",
		Datacenter:   "GRA",
		Options:      []string{"ram-64g-ecc-2133", "softraid-2x960ssd", "bandwidth-1000"},
		Price:        &types.PriceInfo{WithTax: &amount, CurrencyCode: "EUR"},
		PurchaseTime: "2026-11-27T20:46:28",
	}
	at := time.Date(2026, 11, 27, 21, 5, 0, 0, orderStatusLocation)

	msg := buildOrderDeliveringMessage(st, entry, "checking", at)
	for _, want := range []string{
		"🚚 OVH 订单已验证，服务器交付中",
		"账户: 主号",
		"订单 ID: 12345678",
		"服务器型号: KS-LE-1",
		"数据中心: GRA",
		"配置: 64 GB · ECC · 2133 MHz · SOFTRAID 2× 960GB SSD · 1 Gbps",
		"价格: €14.99",
		"时间: 2026-11-27 21:05（订单验证完成）",
		"耗时: 18 分 32 秒（下单 → 交付中）",
		"订单链接: ",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("交付中通知缺少 %q:\n%s", want, msg)
		}
	}
}

func TestBuildOrderDeliveredMessageUsesDeliveringAt(t *testing.T) {
	st := newOrderStatusTestState(t)
	entry := types.PurchaseHistoryEntry{
		AccountID:    "eu",
		OrderID:      "12345678",
		PlanCode:     "KS-LE-1",
		Datacenter:   "GRA",
		PurchaseTime: "2026-11-27T20:46:28",
		DeliveringAt: "2026-11-27T21:05:00",
	}
	at := time.Date(2026, 11, 27, 22, 40, 12, 0, orderStatusLocation)

	msg := buildOrderDeliveredMessage(st, entry, "delivering", at)
	for _, want := range []string{
		"✅ OVH 订单已交付完成",
		"时间: 2026-11-27 22:40（订单交付完成）",
		"耗时: 1 小时 35 分 12 秒（交付中 → 已交付）",
		"服务器已交付，可以到控制台查看并开始使用了。",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("已交付通知缺少 %q:\n%s", want, msg)
		}
	}

	// 老订单没有 DeliveringAt：回退总耗时，并把口径写清楚。
	entry.DeliveringAt = ""
	msg = buildOrderDeliveredMessage(st, entry, "delivering", at)
	if !strings.Contains(msg, "耗时: 1 小时 53 分 44 秒（下单 → 已交付）") {
		t.Fatalf("缺少回退耗时:\n%s", msg)
	}
}

func TestOrderStatusNoticeRouting(t *testing.T) {
	st := newOrderStatusTestState(t)
	at := time.Date(2026, 11, 27, 21, 5, 0, 0, orderStatusLocation)
	entry := types.PurchaseHistoryEntry{ID: "h1", AccountID: "eu", OrderID: "12345678", PlanCode: "KS-LE-1", Datacenter: "GRA", PurchaseTime: "2026-11-27T20:46:28"}
	cases := []struct {
		name                string
		from, to            string
		wantOK              bool
		wantKind, wantTitle string
	}{
		{"checking → delivering", "checking", "delivering", true, "verified", "🚚 OVH 订单已验证，服务器交付中"},
		{"notPaid → delivering", "notPaid", "delivering", true, "verified", "🚚 OVH 订单已进入交付"},
		{"delivering → delivered", "delivering", "delivered", true, "delivered", "✅ OVH 订单已交付完成"},
		{"checking → delivered 跳变", "checking", "delivered", true, "delivered", "✅ OVH 订单已交付完成"},
		{"notPaid → cancelled", "notPaid", "cancelled", true, "cancelled", "⚠️ OVH 订单已取消"},
		{"checking → cancelling", "checking", "cancelling", true, "cancelled", "⚠️ OVH 订单正在取消"},
		{"delivering → cancelled", "delivering", "cancelled", true, "cancelled", "⚠️ OVH 订单已取消"},
		{"documentsRequested → cancelled", "documentsRequested", "cancelled", true, "cancelled", "⚠️ OVH 订单已取消"},
		{"notPaid → documentsRequested", "notPaid", "documentsRequested", true, "documents", "📝 OVH 订单需要补充材料"},
		{"checking → documentsRequested", "checking", "documentsRequested", true, "documents", "📝 OVH 订单需要补充材料"},
		{"delivering → documentsRequested", "delivering", "documentsRequested", true, "documents", "📝 OVH 订单需要补充材料"},
		{"documentsRequested → notPaid", "documentsRequested", "notPaid", true, "documents-resume", "📄 OVH 订单材料已提交"},
		{"documentsRequested → checking", "documentsRequested", "checking", true, "documents-resume", "📄 OVH 订单材料已提交"},
		{"cancelling → cancelled 过渡", "cancelling", "cancelled", false, "", ""},
		{"unknown → cancelled", "unknown", "cancelled", false, "", ""},
		{"checking → unknown", "checking", "unknown", false, "", ""},
		{"notPaid → checking", "notPaid", "checking", false, "", ""},
		{"首次接上状态", "", "delivered", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, msg, ok := orderStatusNotice(types.Config{}, st, entry, tc.from, tc.to, at)
			if ok != tc.wantOK {
				t.Fatalf("ok=%v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if kind != tc.wantKind {
				t.Fatalf("kind=%q, want %q", kind, tc.wantKind)
			}
			if !strings.Contains(msg, tc.wantTitle) {
				t.Fatalf("通知缺少标题 %q:\n%s", tc.wantTitle, msg)
			}
		})
	}
}

func TestOrderStatusNoticeRespectsSwitches(t *testing.T) {
	st := newOrderStatusTestState(t)
	entry := types.PurchaseHistoryEntry{ID: "h1", OrderID: "123"}
	off := false
	cfg := types.Config{NotifyOrderCancelled: &off}
	if _, _, ok := orderStatusNotice(cfg, st, entry, "notPaid", "cancelled", time.Now()); ok {
		t.Fatal("关闭取消通知后不应再发")
	}
	cfg = types.Config{NotifyOrderDocuments: &off}
	if _, _, ok := orderStatusNotice(cfg, st, entry, "notPaid", "documentsRequested", time.Now()); ok {
		t.Fatal("关闭补材料通知后不应再发")
	}
	if _, _, ok := orderStatusNotice(cfg, st, entry, "documentsRequested", "checking", time.Now()); ok {
		t.Fatal("关闭补材料通知后恢复通知也不应再发")
	}
}

func TestOrderStatusNotifyDedupWindow(t *testing.T) {
	resetOrderStatusNotifyState()
	defer resetOrderStatusNotifyState()
	at := time.Date(2026, 11, 27, 21, 5, 0, 0, orderStatusLocation)
	if !orderStatusNotifyAllowed("h1", "documents", at) {
		t.Fatal("第一次应放行")
	}
	if orderStatusNotifyAllowed("h1", "documents", at.Add(30*time.Minute)) {
		t.Fatal("窗口内同类通知不应重复")
	}
	if !orderStatusNotifyAllowed("h1", "documents", at.Add(2*time.Hour)) {
		t.Fatal("超过窗口后应重新放行")
	}
	if !orderStatusNotifyAllowed("h2", "documents", at.Add(time.Minute)) {
		t.Fatal("不同订单不应互相去重")
	}
}

func TestBuildOrderCancelledMessage(t *testing.T) {
	st := newOrderStatusTestState(t)
	entry := types.PurchaseHistoryEntry{AccountID: "eu", OrderID: "12345678", PlanCode: "KS-LE-1", Datacenter: "GRA", PurchaseTime: "2026-11-27T20:46:28"}
	at := time.Date(2026, 11, 27, 22, 40, 0, 0, orderStatusLocation)
	msg := buildOrderCancelledMessage(st, entry, "checking", "cancelled", at)
	for _, want := range []string{
		"⚠️ OVH 订单已取消",
		"时间: 2026-11-27 22:40（取消确认）",
		"耗时: 1 小时 53 分 32 秒（下单 → 取消）",
		"阶段: 付款核验之后",
		"常见原因: 付款验证未通过、风控拦截或退款，以 OVH 订单页为准。",
		"如已扣款，请到 OVH 订单页核对退款状态。",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("取消通知缺少 %q:\n%s", want, msg)
		}
	}
	if msg := buildOrderCancelledMessage(st, entry, "checking", "cancelling", at); !strings.Contains(msg, "⚠️ OVH 订单正在取消") {
		t.Fatalf("取消中标题应区分:\n%s", msg)
	}
}

func TestBuildOrderDocumentsMessages(t *testing.T) {
	st := newOrderStatusTestState(t)
	entry := types.PurchaseHistoryEntry{AccountID: "eu", OrderID: "12345678", PurchaseTime: "2026-11-27T20:46:28"}
	at := time.Date(2026, 11, 27, 21, 30, 0, 0, orderStatusLocation)
	msg := buildOrderDocumentsRequestedMessage(st, entry, "checking", at)
	for _, want := range []string{
		"📝 OVH 订单需要补充材料",
		"时间: 2026-11-27 21:30（需补材料确认）",
		"阶段: 付款核验之后",
		"请到 OVH 订单页查看并提交所需材料；材料通过后会继续核验/交付。",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("补材料通知缺少 %q:\n%s", want, msg)
		}
	}
	if msg := buildOrderDocumentsResumedMessage(st, entry, "notPaid", at); !strings.Contains(msg, "阶段: 材料已提交，回到待付款") || !strings.Contains(msg, "请到 OVH 订单页继续完成付款。") {
		t.Fatalf("回到待付款的通知不对:\n%s", msg)
	}
	if msg := buildOrderDocumentsResumedMessage(st, entry, "checking", at); !strings.Contains(msg, "阶段: 材料已提交，进入付款核验") {
		t.Fatalf("进入付款核验的通知不对:\n%s", msg)
	}
}

func TestDescribeOrderOption(t *testing.T) {
	cases := map[string]string{
		"ram-64g-ecc-2133":      "64 GB · ECC · 2133 MHz",
		"ram-32g-noecc-2400":    "32 GB · Non-ECC · 2400 MHz",
		"softraid-2x960ssd":     "SOFTRAID 2× 960GB SSD",
		"hardraid-2x1920sas":    "HARDRAID 2× 1.92TB SAS",
		"noraid-0disk":          "无盘",
		"traffic-100tb-1000":    "1000 Mbps · 100 TB 流量",
		"bandwidth-1000":        "1 Gbps",
		"vrack-bandwidth-10000": "10 Gbps 内网",
		"os-ubuntu2404":         "os-ubuntu2404",
		"":                      "",
	}
	for code, want := range cases {
		if got := describeOrderOption(code); got != want {
			t.Fatalf("describeOrderOption(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestOrderStatusElapsedGracefulOnBadTimestamp(t *testing.T) {
	if got := orderStatusElapsed("not-a-time", time.Now()); got != "" {
		t.Fatalf("解析失败应返回空, 得到 %q", got)
	}
	if got := orderStatusElapsed("2026-11-27T20:46:28", time.Date(2026, 11, 27, 20, 46, 0, 0, orderStatusLocation)); got != "0 秒" {
		t.Fatalf("负时长应夹到 0 秒, 得到 %q", got)
	}
}
