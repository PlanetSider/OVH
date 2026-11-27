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
	if !cfg.IsNotifyOrderVerified() {
		t.Fatal("付款校验通知默认应为开")
	}
	if !cfg.IsNotifyOrderDelivered() {
		t.Fatal("付款交付通知默认应为开")
	}
	off := false
	cfg.NotifyOrderVerified = &off
	cfg.NotifyOrderDelivered = &off
	if cfg.IsNotifyOrderVerified() || cfg.IsNotifyOrderDelivered() {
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

	msg := buildOrderVerifiedMessage(st, entry, at)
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

	msg := buildOrderDeliveredMessage(st, entry, at)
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
	msg = buildOrderDeliveredMessage(st, entry, at)
	if !strings.Contains(msg, "耗时: 1 小时 53 分 44 秒（下单 → 已交付）") {
		t.Fatalf("缺少回退耗时:\n%s", msg)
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
