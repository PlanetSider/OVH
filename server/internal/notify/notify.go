// Package notify 把通知发到所有已配置的通道。
//
// 为什么要有第二条通道:补货监控的全部价值就是"有货的那一刻你能收到消息"。
// 而在此之前,Telegram 是唯一通道,并且监控在 Telegram 校验失败时会**自动停止**——
// 也就是说 TG bot 被封、token 失效、机器连不上 api.telegram.org 这几种情况下,
// 用户不是"少收一条通知",而是整个监控停摆,且只有翻日志才知道。
//
// 现在只要还有一条通道可用,监控就继续跑;全部通道都不可用才停。
package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ovh-buy/server/internal/app"
	"github.com/ovh-buy/server/internal/feishu"
	"github.com/ovh-buy/server/internal/telegram"
	"github.com/ovh-buy/server/internal/types"
)

// Channel 一条通知通道的状态
type Channel struct {
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	OK         bool   `json:"ok"`
	Detail     string `json:"detail,omitempty"`
}

// webhookPayload 保留自建服务原有字段,同时支持飞书的 msg_type/content。
type webhookPayload struct {
	Text          interface{} `json:"text"`
	Message       string      `json:"message"`
	Title         string      `json:"title"`
	MsgType       string      `json:"msgtype"`
	FeishuMsgType string      `json:"msg_type"`
	FeishuContent struct {
		Text string `json:"text"`
	} `json:"content"`
	Content struct {
		Text string `json:"text"`
	} `json:"text_content"`
}

// Broadcast 把一条消息发到所有已配置的通道。
// 返回成功送达的通道数 —— 调用方据此判断"这条通知到底有没有发出去"。
//
// 注意 replyMarkup 只有 Telegram 支持(一键下单按钮),webhook 那边只能收到纯文本。
// 这是有意的:让按钮在 TG 上继续可用,同时保证 TG 挂掉时消息本身还能到达。
func Broadcast(state *app.State, message string, replyMarkup map[string]interface{}) int {
	delivered, _ := BroadcastWithStatus(state, message, replyMarkup)
	return delivered
}

// BroadcastWithStatus 返回本次实际发送结果,避免测试通知拿配置状态冒充送达状态。
func BroadcastWithStatus(state *app.State, message string, replyMarkup map[string]interface{}) (int, []Channel) {
	delivered := 0
	cfg := state.Config.Get()
	tg := Channel{Name: "Telegram", Configured: strings.TrimSpace(cfg.TgToken) != "" && strings.TrimSpace(cfg.TgChatID) != ""}
	wh := Channel{Name: "Webhook", Configured: strings.TrimSpace(cfg.NotifyWebhookURL) != "" && cfg.IsWebhookEnabled()}
	if tg.Configured {
		if telegram.SendMessage(state, message, replyMarkup) {
			delivered++
			tg.OK = true
		} else {
			tg.Detail = "发送失败,请检查 Telegram 配置及网络"
		}
	}
	if wh.Configured {
		if err := sendWebhook(strings.TrimSpace(cfg.NotifyWebhookURL), message); err != nil {
			wh.Detail = err.Error()
			state.Logger.Warn("Webhook 通知发送失败: "+err.Error(), "notify")
		} else {
			delivered++
			wh.OK = true
		}
	}
	fs := feishuChannel(cfg)
	if fs.Configured {
		if err := feishu.SendAlert(message, replyMarkup); err != nil {
			fs.Detail = err.Error()
			state.Logger.Warn("飞书通知发送失败: "+err.Error(), "notify")
		} else {
			delivered++
			fs.OK = true
		}
	}
	sc := Channel{Name: "Server酱 Max", Configured: strings.TrimSpace(cfg.ServerChanURL) != "" && cfg.IsServerChanEnabled()}
	if sc.Configured {
		if err := sendServerChan(cfg.ServerChanURL, message, cfg.ServerChanTags); err != nil {
			sc.Detail = err.Error()
			state.Logger.Warn("Server酱 Max 通知发送失败: "+err.Error(), "notify")
		} else {
			delivered++
			sc.OK = true
		}
	}
	meow := Channel{Name: "MeoW", Configured: strings.TrimSpace(cfg.MeowNickname) != "" && cfg.IsMeowEnabled()}
	if meow.Configured {
		if err := sendMeow(cfg.MeowNickname, message, cfg.MeowCategory); err != nil {
			meow.Detail = err.Error()
			state.Logger.Warn("MeoW 通知发送失败: "+err.Error(), "notify")
		} else {
			delivered++
			meow.OK = true
		}
	}
	if delivered == 0 {
		state.Logger.Error("这条通知一个通道都没送达,请检查 Telegram / Webhook / 飞书 / Server酱 / MeoW 配置", "notify")
	}
	return delivered, []Channel{tg, wh, fs, sc, meow}
}

// feishuChannel 组装飞书(应用内私聊)通道的配置状态。
// 注意它与设置页里"通知"的 Webhook 不是一回事:那条走群机器人,只能发文本;
// 这条走自建应用长连接,能发带按钮的卡片。
func feishuChannel(cfg types.Config) Channel {
	ch := Channel{Name: "飞书"}
	ch.Configured = cfg.FeishuEnabled && cfg.FeishuConfigured() && strings.TrimSpace(cfg.FeishuBoundOpenID) != ""
	if ch.Configured {
		return ch
	}
	switch {
	case !cfg.FeishuEnabled:
		ch.Detail = "未启用"
	case !cfg.FeishuConfigured():
		ch.Detail = "缺少 App ID / App Secret"
	default:
		ch.Detail = "未绑定接收人"
	}
	return ch
}

// sendWebhook 发文本消息,同时检查 HTTP 状态和常见的业务状态码。
func sendWebhook(webhookURL, message string) error {
	target, err := url.Parse(webhookURL)
	if err != nil {
		return err
	}
	host := strings.ToLower(target.Hostname())
	feishu := host == "open.feishu.cn" || host == "open.larksuite.com"
	dingtalk := host == "oapi.dingtalk.com"
	var p webhookPayload
	p.Text = message
	p.Message = message
	p.Title = "OVH 控制台"
	p.MsgType = "text"
	p.Content.Text = message
	p.FeishuMsgType = "text"
	p.FeishuContent.Text = message
	// 钉钉的 text 必须是对象;自建服务保持原来的字符串字段。
	if dingtalk {
		p.Text = map[string]string{"content": message}
	}
	body, err := json.Marshal(p)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	response, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return fmt.Errorf("读取 Webhook 响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := response
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if len(response) > maxResponse {
		return fmt.Errorf("Webhook 响应过大,无法确认发送结果")
	}
	var result struct {
		Code          *json.Number `json:"code"`
		ErrCode       *json.Number `json:"errcode"`
		StatusCode    *json.Number `json:"StatusCode"`
		Msg           string       `json:"msg"`
		ErrMsg        string       `json:"errmsg"`
		StatusMessage string       `json:"StatusMessage"`
		Message       string       `json:"message"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		if feishu || dingtalk {
			return fmt.Errorf("Webhook 返回无效的业务响应: %w", err)
		}
		return nil // 自建服务允许空响应或纯文本。
	}
	if (feishu && result.Code == nil && result.StatusCode == nil) || (dingtalk && result.ErrCode == nil) {
		return fmt.Errorf("Webhook 响应缺少业务状态码,无法确认发送结果")
	}
	for _, status := range []struct {
		name    string
		code    *json.Number
		message string
	}{
		{"code", result.Code, result.Msg}, {"errcode", result.ErrCode, result.ErrMsg}, {"StatusCode", result.StatusCode, result.StatusMessage},
	} {
		if status.code == nil {
			continue
		}
		code, err := status.code.Int64()
		if err != nil {
			return fmt.Errorf("Webhook 返回无效的 %s: %s", status.name, status.code.String())
		}
		// Bark 和部分自建服务用 code=200 表示成功;飞书、钉钉用 0。
		if code != 0 && !(status.name == "code" && code == 200 && !feishu && !dingtalk) {
			detail := status.message
			if detail == "" {
				detail = result.Message
			}
			return fmt.Errorf("Webhook 返回错误 (%s %d): %s", status.name, code, detail)
		}
	}
	return nil
}

// sendServerChan 发到 Server酱。它只是两个入口的薄路由:
//
//   - scx-<uid>-<token>(Server酱 Max 的 SendKey):POST https://<uid>.max.ft07.com/v1/send,
//     Authorization: Bearer 鉴权、JSON 正文、429 按 Retry-After 退避;
//   - 完整 http(s) 地址(旧版 SC3/Turbo 推送地址):原来的 title/desp/tags 表单接口。
//
// 为什么直调而不是官方 Go SDK:SDK v1.2.0 把 Key 拼进 URL 路径、http.Client 没有超时,
// 而且只解 {code,message},读不到 429 的 Retry-After —— 这几条都不满足发送要求。
func sendServerChan(target, message, tags string) error {
	value := strings.TrimSpace(target)
	if strings.HasPrefix(value, "scx-") {
		return sendServerChanMax(value, message, tags)
	}
	if strings.Contains(value, "://") {
		return sendServerChanLegacy(value, message, tags)
	}
	return fmt.Errorf("Server酱目标格式不正确:请填写 scx-<uid>-<token> 或完整推送地址")
}

// scmaxEndpoint 单独拎出来是为了测试能指向 httptest;生产按官方文档拼专属域名。
var scmaxEndpoint = func(uid string) string {
	return "https://" + uid + ".max.ft07.com/v1/send"
}

// scmaxSendKey 官方格式 scx-<uid>-<24 位 base62>;uid 是无前导 0 的十进制整数。
var scmaxSendKey = regexp.MustCompile(`^scx-([1-9][0-9]{0,19})-(.+)$`)

// scmaxMaxRetryWait 给 Retry-After 加的上限:监控循环不能因为服务端让等很久就卡住。
const scmaxMaxRetryWait = 15 * time.Second

// sendServerChanMax 走新版 JSON 接口。SendKey 只进 Authorization 头,
// 不进 URL、不进日志、不进错误信息。
func sendServerChanMax(sendkey, message, tags string) error {
	m := scmaxSendKey.FindStringSubmatch(sendkey)
	if len(m) != 3 {
		return fmt.Errorf("Server酱 Max SendKey 格式不正确,应为 scx-<uid>-<token>")
	}
	body := map[string]interface{}{"title": "OVH 控制台", "desp": message}
	if list := splitServerChanTags(tags); len(list) > 0 {
		body["tags"] = list
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	endpoint := scmaxEndpoint(m[1])

	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		retry, wait, err := postSCMax(endpoint, sendkey, payload)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry || attempt == maxAttempts {
			return err
		}
		time.Sleep(wait)
	}
	return lastErr
}

// postSCMax 发一次。retry=true 表示是 429,wait 是要等待的时长(可能为 0,表示立即重试)。
func postSCMax(endpoint, sendkey string, payload []byte) (bool, time.Duration, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+sendkey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return false, 0, err
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if readErr != nil {
		return false, 0, fmt.Errorf("读取 Server酱 Max 响应失败")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		wait := parseRetryAfter(resp.Header.Get("Retry-After"))
		return true, wait, fmt.Errorf("Server酱 Max 触发限流 (HTTP 429),按 Retry-After 等待后重试")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, 0, nil
	}
	// 错误信息里绝不能出现 SendKey:它只可能在 header,但响应体也可能被中间层回显。
	snippet := strings.TrimSpace(string(raw))
	snippet = strings.ReplaceAll(snippet, sendkey, "***")
	if len(snippet) > 200 {
		snippet = snippet[:200]
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return false, 0, fmt.Errorf("Server酱 Max 鉴权失败 (HTTP 401):SendKey 无效或已停用")
	case http.StatusForbidden:
		return false, 0, fmt.Errorf("Server酱 Max 拒绝访问 (HTTP 403):%s", snippet)
	case http.StatusBadRequest:
		return false, 0, fmt.Errorf("Server酱 Max 请求不合法 (HTTP 400):%s", snippet)
	}
	return false, 0, fmt.Errorf("Server酱 Max 返回 HTTP %d: %s", resp.StatusCode, snippet)
}

// splitServerChanTags 把配置里的竖线分隔串转成官方要的字符串数组:
// 去空白、去空项、去重,单个超 32 字截断,最多 10 个(与官方边界一致)。
func splitServerChanTags(tags string) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for _, raw := range strings.Split(tags, "|") {
		tag := strings.TrimSpace(raw)
		if tag == "" || seen[tag] {
			continue
		}
		runes := []rune(tag)
		if len(runes) > 32 {
			tag = string(runes[:32])
		}
		if seen[tag] {
			continue
		}
		seen[tag] = true
		out = append(out, tag)
		if len(out) == 10 {
			break
		}
	}
	return out
}

// parseRetryAfter 支持秒数与 HTTP-date;缺失/非法时退 1 秒,并夹在 scmaxMaxRetryWait 内。
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Second
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return clampRetryWait(time.Duration(secs) * time.Second)
	}
	if t, err := http.ParseTime(v); err == nil {
		return clampRetryWait(time.Until(t))
	}
	return time.Second
}

func clampRetryWait(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d > scmaxMaxRetryWait {
		return scmaxMaxRetryWait
	}
	return d
}

// sendServerChanLegacy 是旧版完整推送地址的 title/desp/tags 表单协议,
// 留给已经配置了 SCT/SC3 地址的用户;新配置请直接填 Server酱 Max 的 SendKey。
func sendServerChanLegacy(apiURL, message, tags string) error {
	u, err := url.Parse(strings.TrimSpace(apiURL))
	if err != nil {
		return fmt.Errorf("Server酱地址无效: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("Server酱地址必须以 http(s) 开头")
	}
	form := url.Values{}
	form.Set("title", "OVH 控制台")
	form.Set("desp", message)
	// tags 是官方可选参数,多个标签用竖线 | 分隔;空白值不发,免得对方把空串也记成一个标签。
	if tag := strings.TrimSpace(tags); tag != "" {
		form.Set("tags", tag)
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("读取 Server酱响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := body
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	// 成功响应一般是空 body 或 {"code":0};只有明确给出非 0 code 才判失败,
	// 免得将来对方换响应格式时把"其实发成功了"误报成失败。
	var result struct {
		Code    *json.Number `json:"code"`
		Message string       `json:"message"`
	}
	if err := json.Unmarshal(body, &result); err == nil && result.Code != nil {
		if code, convErr := result.Code.Int64(); convErr == nil && code != 0 {
			return fmt.Errorf("Server酱返回错误 (%d): %s", code, result.Message)
		}
	}
	return nil
}

// meowBaseURL 单独拎出来是为了测试能指向 httptest;生产固定官方地址。
var meowBaseURL = "https://api.chuckfang.com"

// sendMeow 发到 MeoW。昵称在路径里,所以斜杠/问号这类字符直接拒绝,
// 否则会把请求打到别的路径上。
func sendMeow(nickname, message, category string) error {
	nick := strings.TrimSpace(nickname)
	if nick == "" {
		return fmt.Errorf("MeoW 昵称未配置")
	}
	if strings.ContainsAny(nick, "/\\?#") {
		return fmt.Errorf("MeoW 昵称不能包含 / \\ ? #")
	}
	endpoint := meowBaseURL + "/" + url.PathEscape(nick)
	payloadBody := map[string]string{"title": "OVH 控制台", "msg": message}
	// category 是可选项:不传这个键就等于不分类。JSON 正文里的 category 优先于
	// 查询参数,所以放 body 里最直接;空串/纯空白按官方语义等于不分类,不必发。
	if cat := strings.TrimSpace(category); cat != "" {
		payloadBody["category"] = cat
	}
	payload, err := json.Marshal(payloadBody)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("读取 MeoW 响应失败: %w", err)
	}
	var result struct {
		Status int    `json:"status"`
		Data   bool   `json:"data"`
		Msg    string `json:"msg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("MeoW 返回无效响应 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if result.Status != 200 || !result.Data {
		return fmt.Errorf("MeoW 返回错误 (%d): %s", result.Status, result.Msg)
	}
	return nil
}

// Status 逐个通道体检。verifyRemote=true 时会真的去调远端(Telegram getMe / getChat),
// 只想知道"配没配"就传 false —— 监控循环里每轮都调远端会白白打 API。
func Status(state *app.State, verifyRemote bool) []Channel {
	cfg := state.Config.Get()
	out := make([]Channel, 0, 5)

	tg := Channel{Name: "Telegram"}
	tg.Configured = strings.TrimSpace(cfg.TgToken) != "" && strings.TrimSpace(cfg.TgChatID) != ""
	if tg.Configured {
		if verifyRemote {
			ok, reason := telegram.VerifyConfig(state)
			tg.OK, tg.Detail = ok, reason
		} else {
			tg.OK = true
		}
	} else {
		tg.Detail = "未配置 Bot Token 或 Chat ID"
	}
	out = append(out, tg)

	wh := Channel{Name: "Webhook"}
	url := strings.TrimSpace(cfg.NotifyWebhookURL)
	wh.Configured = url != "" && cfg.IsWebhookEnabled()
	if wh.Configured {
		if verifyRemote {
			if err := sendWebhook(url, "OVH 控制台:通知通道连通性测试"); err != nil {
				wh.Detail = err.Error()
			} else {
				wh.OK = true
			}
		} else {
			wh.OK = true
		}
	} else if url == "" {
		wh.Detail = "未配置"
	} else {
		wh.Detail = "已关闭"
	}
	out = append(out, wh)

	fs := feishuChannel(cfg)
	if fs.Configured {
		if verifyRemote {
			if err := feishu.SendAlert("OVH 控制台:通知通道连通性测试", nil); err != nil {
				fs.Detail = err.Error()
			} else {
				fs.OK = true
			}
		} else {
			fs.OK = true
		}
	}
	out = append(out, fs)

	sc := Channel{Name: "Server酱 Max"}
	scURL := strings.TrimSpace(cfg.ServerChanURL)
	sc.Configured = scURL != "" && cfg.IsServerChanEnabled()
	if sc.Configured {
		if verifyRemote {
			if err := sendServerChan(scURL, "OVH 控制台:通知通道连通性测试", cfg.ServerChanTags); err != nil {
				sc.Detail = err.Error()
			} else {
				sc.OK = true
			}
		} else {
			sc.OK = true
		}
	} else if scURL == "" {
		sc.Detail = "未配置"
	} else {
		sc.Detail = "已关闭"
	}
	out = append(out, sc)

	meow := Channel{Name: "MeoW"}
	meowNick := strings.TrimSpace(cfg.MeowNickname)
	meow.Configured = meowNick != "" && cfg.IsMeowEnabled()
	if meow.Configured {
		if verifyRemote {
			if err := sendMeow(meowNick, "OVH 控制台:通知通道连通性测试", cfg.MeowCategory); err != nil {
				meow.Detail = err.Error()
			} else {
				meow.OK = true
			}
		} else {
			meow.OK = true
		}
	} else if meowNick == "" {
		meow.Detail = "未配置"
	} else {
		meow.Detail = "已关闭"
	}
	out = append(out, meow)

	return out
}

// AnyAvailable 是否至少还有一条通道可用。
// 监控据此决定要不要自停 —— 只要还有人能收到消息,监控就该继续跑。
func AnyAvailable(state *app.State, verifyRemote bool) (bool, string) {
	chans := Status(state, verifyRemote)
	reasons := make([]string, 0, len(chans))
	for _, c := range chans {
		if c.Configured && c.OK {
			return true, ""
		}
		if c.Configured {
			reasons = append(reasons, c.Name+": "+c.Detail)
		}
	}
	if len(reasons) == 0 {
		return false, "没有配置任何通知通道(Telegram / Webhook / 飞书 / Server酱 / MeoW)"
	}
	return false, strings.Join(reasons, "; ")
}
