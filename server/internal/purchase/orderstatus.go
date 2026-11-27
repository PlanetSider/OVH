package purchase

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	ovhsdk "github.com/ovh/go-ovh/ovh"

	"github.com/ovh-buy/server/internal/app"
	"github.com/ovh-buy/server/internal/exchange"
	"github.com/ovh-buy/server/internal/notify"
	"github.com/ovh-buy/server/internal/ovh"
	"github.com/ovh-buy/server/internal/types"
)

// 订单支付状态。
//
// "下单成功"≠"已付款":checkout 是 autoPayWithPreferredPaymentMethod:false(除非开了
// 自动付款开关),订单创建后要用户自己付,逾期作废。历史里以前只有"success",
// 用户永远不知道这单到底付了没、有没有过期。
//
// 状态来自 GET /me/order/{orderId}/status,三区都有,返回 billing.order.OrderStatusEnum:
//
//	notPaid              待付款
//	checking             付款已收到,OVH 在核验
//	delivering           已付款,交付中
//	delivered            已交付(终态)
//	cancelling/cancelled 取消中/已取消(终态;过期未付也走这里)
//	documentsRequested   OVH 要求补材料
//	unknown
//
// 注意 /me/order/{id}/payment 端点美区没有,所以只用 /status 这一条。

// orderStatusTerminal 到了这些状态就不用再刷了
var orderStatusTerminal = map[string]bool{"delivered": true, "cancelled": true}

// orderStatusMinInterval 同一单两次刷新的最小间隔:手动狂点刷新也不该打爆 OVH
const orderStatusMinInterval = 2 * time.Minute

// orderStatusMaxAge 太老的订单不再刷:超过付款窗口很久还没终态,多半是 OVH 侧
// 状态不更新了,继续刷只是浪费配额
const orderStatusMaxAge = 30 * 24 * time.Hour

// FetchOrderStatus 读一次订单状态。响应体就是一个 JSON 字符串。
func FetchOrderStatus(client *ovhsdk.Client, orderID string) (string, error) {
	var status string
	if err := client.Get("/me/order/"+orderID+"/status", &status); err != nil {
		return "", err
	}
	return strings.TrimSpace(status), nil
}

// RefreshOrderStatuses 把所有还没到终态的成功订单刷一遍状态。
// force=true 忽略节流(手动刷新用),返回更新了几条。
func RefreshOrderStatuses(state *app.State, force bool) int {
	// 先拍快照,网络请求不能拿着 HistoryMu
	state.HistoryMu.Lock()
	type target struct {
		entryID, orderID, accountID, statusAt, status, purchaseTime string
	}
	var targets []target
	for _, h := range state.History {
		if h.Status != "success" || h.OrderID == "" || orderStatusTerminal[h.OrderStatus] {
			continue
		}
		// 按历史条目自己的 ID 定位,不能按 TaskID。
		// VPS 那边一条订阅下的每一单 TaskID 都是 "vps:"+sub.ID,同一个值;
		// 按 TaskID 回写只会命中第一条,于是第二单的状态被写到第一单头上,
		// 而第二单自己永远拿不到状态 → 每一轮都重新去查,直到 30 天上限。
		targets = append(targets, target{h.ID, h.OrderID, h.AccountID, h.OrderStatusAt, h.OrderStatus, h.PurchaseTime})
	}
	state.HistoryMu.Unlock()

	now := time.Now()
	updated := 0
	for _, t := range targets {
		// 这两处以前用 time.Parse(time.RFC3339, ...) 解 NowISO 写出来的时间戳,
		// 而 NowISO 不带时区 → 每次都解析失败 → `err == nil &&` 短路 → 两个节流
		// 全是死代码:30 天上限没生效,2 分钟最小间隔也没生效,
		// 后台每 10 分钟就把所有未终态订单全查一遍,手动刷新更是完全不设防。
		if pt, ok := types.ParseTS(t.purchaseTime); ok && now.Sub(pt) > orderStatusMaxAge {
			continue
		}
		if !force && t.statusAt != "" {
			if at, ok := types.ParseTS(t.statusAt); ok && now.Sub(at) < orderStatusMinInterval {
				continue
			}
		}
		client, err := state.OVH.IsolatedClientFor(t.accountID)
		if err != nil {
			// 账户删了 —— 这单的状态永远查不到了,不用每轮都报
			continue
		}
		status, err := FetchOrderStatus(client, t.orderID)
		if err != nil {
			state.Logger.Warn(fmt.Sprintf("查询订单 %s 状态失败: %s", t.orderID, err.Error()), "purchase")
			continue
		}
		changed, from, entry := applyOrderStatus(state, t.entryID, status)
		if changed {
			updated++
			// from=="" 是从未查过状态的老订单(或首次接上),不是迁移,不该发通知;
			// 通知在锁外异步发,手动刷新接口不被网络拖住。
			if from != "" {
				// 用写回那一刻的 OrderStatusAt 做通知里的"状态变更时间",
				// 而不是 goroutine 真正跑起来的时刻。
				at := now
				if ts, ok := types.ParseTS(entry.OrderStatusAt); ok {
					at = ts
				}
				go notifyOrderStatusTransition(state, entry, from, status, at)
			}
		}
	}
	if updated > 0 {
		go state.SaveHistory()
	}
	return updated
}

// applyOrderStatus 写回一条历史的状态。状态变了才算"更新"(日志用),
// 但 OrderStatusAt 每次都记,节流靠它。
//
// 返回 from 与写回后的条目快照,给锁外的状态迁移通知用:通知不能拿着
// HistoryMu 去走网络,所以只把数据带出去,发送由调用方异步做。
func applyOrderStatus(state *app.State, entryID, status string) (bool, string, types.PurchaseHistoryEntry) {
	state.HistoryMu.Lock()
	defer state.HistoryMu.Unlock()
	for i := range state.History {
		if state.History[i].ID != entryID {
			continue
		}
		from := state.History[i].OrderStatus
		changed := from != status
		now := types.NowISO()
		if changed && from != "" {
			state.Logger.Info(fmt.Sprintf("订单 %s 状态: %s → %s", state.History[i].OrderID,
				from, status), "purchase")
		}
		state.History[i].OrderStatus = status
		state.History[i].OrderStatusAt = now
		// 只在第一次进入交付中时记录,后面再刷新不会把起点往后推。
		if status == "delivering" && state.History[i].DeliveringAt == "" {
			state.History[i].DeliveringAt = now
		}
		return changed, from, state.History[i]
	}
	return false, "", types.PurchaseHistoryEntry{}
}

// OrderStatusLoop 后台定时刷新。用户付款发生在下单之后的任意时刻,
// 只在下单那一刻查一次是不够的。
func OrderStatusLoop(state *app.State) {
	// 启动先等一会,别和开机时的一堆 OVH 请求挤在一起
	time.Sleep(90 * time.Second)
	for {
		if n := RefreshOrderStatuses(state, false); n > 0 {
			state.Logger.Info(fmt.Sprintf("后台刷新订单状态:%d 条有变化", n), "purchase")
		}
		time.Sleep(10 * time.Minute)
	}
}

// —— 订单状态迁移通知 ——
//
// 只发两条:付款校验通过(订单进入交付中)和交付完成。其余迁移(cancelled、
// documentsRequested、unknown)保持静默:用户要的是"钱到账了/机子好了",
// 而不是一条 OVH 内部状态的流水账。
//
// 为什么两条通知分别开关:付款校验是"OVH 收到钱了"的确认,交付完成是
// "真的可以用了"的结果。有人只关心最终结果,也有人想第一时间知道付款过了。

// orderStatusLocation 通知里的时间固定按北京时间展示。
// 容器时区通常是 UTC,直接用进程本地时间会让用户看到"凌晨三点"。
var orderStatusLocation = time.FixedZone("CST", 8*3600)

// notifyOrderStatusTransition 在锁外按迁移方向发通知。
// 调用方必须已经在 HistoryMu 外,且已拿到写回后的条目快照。
func notifyOrderStatusTransition(state *app.State, entry types.PurchaseHistoryEntry, from, to string, at time.Time) {
	cfg := state.Config.Get()
	switch {
	case from == "checking" && to == "delivering":
		if cfg.IsNotifyOrderVerified() {
			notify.Broadcast(state, buildOrderVerifiedMessage(state, entry, at), nil)
		}
	case from == "delivering" && to == "delivered":
		if cfg.IsNotifyOrderDelivered() {
			notify.Broadcast(state, buildOrderDeliveredMessage(state, entry, at), nil)
		}
	}
}

// buildOrderVerifiedMessage 付款校验通过:订单从 checking 进入 delivering。
func buildOrderVerifiedMessage(state *app.State, entry types.PurchaseHistoryEntry, at time.Time) string {
	return buildOrderStatusMessage(state, entry, at,
		"🚚 OVH 订单已验证，服务器交付中",
		"（订单验证完成）",
		"（下单 → 交付中）",
		orderStatusElapsed(entry.PurchaseTime, at),
		"OVH 已确认付款，正在交付服务器，通常几分钟到几小时完成。")
}

// buildOrderDeliveredMessage 服务器交付完成:订单从 delivering 进入 delivered。
//
// 耗时算"交付中 → 已交付"的增量;老订单没有 DeliveringAt(这个字段是后加的,
// 也可能直接跳过 delivering),回退用下单时间算总耗时,并在文案里说明口径。
func buildOrderDeliveredMessage(state *app.State, entry types.PurchaseHistoryEntry, at time.Time) string {
	start := entry.DeliveringAt
	label := "（交付中 → 已交付）"
	if strings.TrimSpace(start) == "" {
		start = entry.PurchaseTime
		label = "（下单 → 已交付）"
	}
	return buildOrderStatusMessage(state, entry, at,
		"✅ OVH 订单已交付完成",
		"（订单交付完成）",
		label,
		orderStatusElapsed(start, at),
		"服务器已交付，可以到控制台查看并开始使用了。")
}

// buildOrderStatusMessage 两条通知共用的版式。
// 行顺序是用户定的:账户、订单 ID、型号、机房、配置、价格、时间、耗时。
func buildOrderStatusMessage(state *app.State, entry types.PurchaseHistoryEntry, at time.Time,
	title, atLabel, durationLabel, duration, tail string) string {
	cfg := state.Config.Get()
	lines := []string{title, ""}
	if v := orderStatusAccountName(state, entry.AccountID); v != "" {
		lines = append(lines, "账户: "+v)
	}
	if v := strings.TrimSpace(entry.OrderID); v != "" {
		lines = append(lines, "订单 ID: "+v)
	}
	if v := strings.TrimSpace(entry.PlanCode); v != "" {
		lines = append(lines, "服务器型号: "+v)
	}
	if v := strings.TrimSpace(entry.Datacenter); v != "" {
		lines = append(lines, "数据中心: "+v)
	}
	if v := describeOrderOptions(entry.Options); v != "" {
		lines = append(lines, "配置: "+v)
	}
	if v := orderStatusPriceText(cfg, entry); v != "" {
		lines = append(lines, "价格: "+v)
	}
	lines = append(lines, "时间: "+orderStatusTimeText(at)+atLabel)
	if strings.TrimSpace(duration) != "" {
		lines = append(lines, "耗时: "+duration+durationLabel)
	}
	lines = append(lines, "", tail)
	if link := orderStatusLink(state, entry); link != "" {
		lines = append(lines, "订单链接: "+link)
	}
	return strings.Join(lines, "\n")
}

// orderStatusAccountName 账户显示名;账户被删了就退回 ID,至少还能对上号。
func orderStatusAccountName(state *app.State, accountID string) string {
	if account, ok := state.FindAccount(accountID); ok {
		if name := strings.TrimSpace(account.Name); name != "" {
			return name
		}
	}
	return strings.TrimSpace(accountID)
}

// orderStatusPriceText 与 API 设置里的「价格显示」同一口径:
// 只显示原币种,或原币种 + ≈¥ 参考价。汇率没就绪、币种不在表里时只显示原币,
// 不印一个会误导人的假数字。
func orderStatusPriceText(cfg types.Config, entry types.PurchaseHistoryEntry) string {
	if entry.Price == nil || entry.Price.WithTax == nil {
		return ""
	}
	amount := *entry.Price.WithTax
	currency := entry.Price.CurrencyCode
	text := formatOrderAmount(currency, amount)
	if types.NormalizeDisplayMode(cfg.DisplayMode) == types.DisplayModeBoth {
		if cny, ok := exchange.CNY(currency, amount); ok {
			text += " ≈ " + exchange.FormatCNY(cny)
		}
	}
	return text + "（含税）"
}

// formatOrderAmount 与 monitor.formatAmount 保持同一套币种符号。
// 不跨包复用是因为 purchase 不应依赖 monitor(monitor 反过来依赖 purchase)。
func formatOrderAmount(currency string, v float64) string {
	switch strings.ToUpper(currency) {
	case "EUR":
		return fmt.Sprintf("€%.2f", v)
	case "GBP":
		return fmt.Sprintf("£%.2f", v)
	case "INR":
		return fmt.Sprintf("₹%.2f", v)
	case "PLN":
		return fmt.Sprintf("%.2f zł", v)
	case "USD":
		return fmt.Sprintf("US$%.2f", v)
	case "CAD":
		return fmt.Sprintf("CA$%.2f", v)
	case "AUD":
		return fmt.Sprintf("A$%.2f", v)
	case "SGD":
		return fmt.Sprintf("S$%.2f", v)
	case "":
		return fmt.Sprintf("%.2f(币种未知)", v)
	default:
		return fmt.Sprintf("%.2f %s", v, strings.ToUpper(currency))
	}
}

// orderStatusTimeText 状态迁移时刻。北京时间,精确到分钟。
func orderStatusTimeText(at time.Time) string {
	return at.In(orderStatusLocation).Format("2006-01-02 15:04")
}

// orderStatusElapsed 从 since 到 at 的墙钟耗时。
// 时间戳解析不了就返回空,调用方整行省略,不显示一个可疑的 0 秒。
func orderStatusElapsed(since string, at time.Time) string {
	start, ok := types.ParseTS(since)
	if !ok {
		return ""
	}
	d := at.Sub(start)
	if d < 0 {
		d = 0
	}
	sec := int(d.Seconds())
	h, m, s := sec/3600, (sec%3600)/60, sec%60
	switch {
	case h > 0:
		return fmt.Sprintf("%d 小时 %d 分 %d 秒", h, m, s)
	case m > 0:
		return fmt.Sprintf("%d 分 %d 秒", m, s)
	default:
		return fmt.Sprintf("%d 秒", s)
	}
}

// orderStatusLink 优先用账户 endpoint 拼管理台链接;账户没了就退回下单时
// 记下的 checkout URL(如果当时拿到了)。
func orderStatusLink(state *app.State, entry types.PurchaseHistoryEntry) string {
	if account, ok := state.FindAccount(entry.AccountID); ok {
		if link := strings.TrimSpace(ovh.OrderLink(account.Endpoint, entry.OrderID, entry.OrderURL)); link != "" {
			return link
		}
	}
	return strings.TrimSpace(entry.OrderURL)
}

// —— 配置(addon planCode)友好化 ——
//
// 队列/监控里存的是下单那一刻的 addon planCode 快照,机型可能已下架、
// 目录可能拉不到,所以不能依赖 catalog 里的 label。规则与前端
// web/src/lib/option-groups.ts 的 describeOptionCode 对齐:
// 内存/磁盘/带宽/内网能翻译成人话,认不出的原样显示。

var (
	orderOptionRamRe       = regexp.MustCompile(`(?i)ram-(\d+)g`)
	orderOptionDDRRe       = regexp.MustCompile(`^ddr\d+$`)
	orderOptionFreqRe      = regexp.MustCompile(`^\d{3,5}$`)
	orderOptionRaidRe      = regexp.MustCompile(`(?i)^(hybridsoftraid|softraid|hardraid|raid|noraid)-`)
	orderOptionDisksRe     = regexp.MustCompile(`(?i)(\d+)x(\d+)(nvme|ssd|hdd|sata|sas|sa)`)
	orderOptionNoDiskRe    = regexp.MustCompile(`(?i)noraid-0|0disk`)
	orderOptionTrafficComb = regexp.MustCompile(`(?i)traffic-(\d+)(tb|gb|mb)-(\d+)`)
	orderOptionTrafficRe   = regexp.MustCompile(`(?i)traffic-(\d+)(tb|gb)`)
	orderOptionBandwidthRe = regexp.MustCompile(`(?i)bandwidth-(\d+)`)
	orderOptionVrackRe     = regexp.MustCompile(`(?i)vrack-bandwidth-(\d+)`)
)

func describeOrderOptions(options []string) string {
	parts := make([]string, 0, len(options))
	for _, code := range options {
		if v := describeOrderOption(code); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " · ")
}

func describeOrderOption(code string) string {
	v := strings.TrimSpace(code)
	if v == "" {
		return ""
	}
	switch classifyOrderOption(v) {
	case "memory":
		if m := orderOptionRamRe.FindStringSubmatch(v); m != nil {
			tokens := strings.Split(strings.ToLower(v), "-")
			out := []string{m[1] + " GB"}
			for _, token := range tokens {
				if orderOptionDDRRe.MatchString(token) {
					out = append(out, strings.ToUpper(token))
				}
			}
			switch {
			case hasString(tokens, "noecc"):
				out = append(out, "Non-ECC")
			case hasString(tokens, "ecc"):
				if hasString(tokens, "die") {
					out = append(out, "On-die ECC")
				} else {
					out = append(out, "ECC")
				}
			}
			for _, token := range tokens {
				if orderOptionFreqRe.MatchString(token) {
					out = append(out, token+" MHz")
					break
				}
			}
			return strings.Join(out, " · ")
		}
	case "storage", "systemStorage":
		raid := orderOptionRaidRe.FindStringSubmatch(v)
		disks := orderOptionDisksRe.FindAllStringSubmatch(v, -1)
		if raid != nil && len(disks) > 0 {
			parts := make([]string, 0, len(disks))
			for _, d := range disks {
				count, size, kind := d[1], d[2], strings.ToLower(d[3])
				capacity := size + "GB"
				if n, err := strconv.Atoi(size); err == nil && n >= 1000 {
					capacity = fmt.Sprintf("%gTB", float64(n)/1000)
				}
				medium := strings.ToUpper(d[3])
				switch kind {
				case "sa":
					medium = "HDD"
				case "nvme":
					medium = "NVMe"
				}
				parts = append(parts, count+"× "+capacity+" "+medium)
			}
			return strings.ToUpper(raid[1]) + " " + strings.Join(parts, " + ")
		}
		if orderOptionNoDiskRe.MatchString(v) {
			return "无盘"
		}
	case "bandwidth":
		if strings.Contains(strings.ToLower(v), "unlimited") {
			return "无限流量"
		}
		if m := orderOptionTrafficComb.FindStringSubmatch(v); m != nil {
			return m[3] + " Mbps · " + m[1] + " " + strings.ToUpper(m[2]) + " 流量"
		}
		if m := orderOptionTrafficRe.FindStringSubmatch(v); m != nil {
			return m[1] + " " + strings.ToUpper(m[2]) + " 流量"
		}
		if m := orderOptionBandwidthRe.FindStringSubmatch(v); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 1000 {
				return fmt.Sprintf("%g Gbps", float64(n)/1000)
			}
			return m[1] + " Mbps"
		}
	case "vrack":
		if m := orderOptionVrackRe.FindStringSubmatch(v); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 1000 {
				return fmt.Sprintf("%g Gbps 内网", float64(n)/1000)
			}
			return m[1] + " Mbps 内网"
		}
	}
	return v
}

func classifyOrderOption(v string) string {
	l := strings.ToLower(v)
	switch {
	case strings.Contains(l, "-system-"):
		return "systemStorage"
	case strings.HasPrefix(l, "ram-") || strings.Contains(l, "-ram-"):
		return "memory"
	case strings.Contains(l, "vrack"):
		return "vrack"
	case strings.Contains(l, "softraid") || strings.Contains(l, "hardraid") || strings.Contains(l, "noraid") ||
		strings.Contains(l, "ssd") || strings.Contains(l, "hdd") || strings.Contains(l, "nvme"):
		return "storage"
	case strings.HasPrefix(l, "bandwidth-") || strings.HasPrefix(l, "traffic-"):
		return "bandwidth"
	}
	return "other"
}

func hasString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
