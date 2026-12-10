package notify

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

func testState(t *testing.T) *app.State {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(dir)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	lg := logger.New(filepath.Join(dir, "t.log"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	return app.NewState(storage.Paths{DataDir: dir}, config.New(database), lg, database)
}

// webhook 的接收端五花八门(钉钉/飞书/Bark/自建),各家读的字段名不一样。
// 同一条文本要同时出现在几个最常见的字段里,少一个就是"某一类接收端收到空消息"。
func TestWebhookPayloadCarriesTextInEveryCommonField(t *testing.T) {
	var got map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := sendWebhook(srv.URL, "有货了"); err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	if got["text"] != "有货了" || got["message"] != "有货了" {
		t.Errorf("text / message 字段不对: %v", got)
	}
	tc, _ := got["text_content"].(map[string]interface{})
	if tc == nil || tc["text"] != "有货了" {
		t.Errorf("text_content.text 不对: %v", got["text_content"])
	}
	fc, _ := got["content"].(map[string]interface{})
	if got["msg_type"] != "text" || fc == nil || fc["text"] != "有货了" {
		t.Errorf("飞书 msg_type/content.text 不对: %v", got)
	}
	if got["msgtype"] != "text" {
		t.Errorf("msgtype 应该是 text,实际 %v", got["msgtype"])
	}
}

// 非 2xx 必须当失败:静默吞掉的话 Broadcast 会把它算作"已送达",
// 于是所有通道都挂了的时候监控还以为通知发出去了
func TestWebhookNon2xxIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "队列满了", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	err := sendWebhook(srv.URL, "x")
	if err == nil {
		t.Fatal("503 应该报错")
	}
	// 报错里要带上对方说了什么,否则用户只知道"失败了"却不知道为什么
	if !contains(err.Error(), "队列满了") || !contains(err.Error(), "503") {
		t.Errorf("错误信息应该带上状态码和响应内容,实际: %v", err)
	}
}

// 只配 webhook 也算"有通道可用" —— 这正是这个包存在的理由:
// 以前 Telegram 一挂,监控就整个停掉
func TestAnyAvailableWithWebhookOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	state := testState(t)
	state.Config.Set(types.Config{NotifyWebhookURL: srv.URL})

	ok, reason := AnyAvailable(state, true)
	if !ok {
		t.Errorf("只配 webhook 应该算可用,实际被拒: %s", reason)
	}
	if n := Broadcast(state, "测试", nil); n != 1 {
		t.Errorf("应该送达 1 个通道,实际 %d", n)
	}
}

// 一条都没配 = 不可用,而且要说清楚是"没配"而不是"配了但连不上"
func TestAnyAvailableWithNothingConfigured(t *testing.T) {
	state := testState(t)
	ok, reason := AnyAvailable(state, false)
	if ok {
		t.Error("什么都没配不该算可用")
	}
	if !contains(reason, "没有配置") {
		t.Errorf("原因应该说明是没配置,实际: %q", reason)
	}
}

// 配了但连不上:Broadcast 要返回 0,监控据此才知道这条通知根本没发出去
func TestBroadcastReturnsZeroWhenWebhookDown(t *testing.T) {
	state := testState(t)
	// 关掉的服务器地址:连接直接被拒
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	state.Config.Set(types.Config{NotifyWebhookURL: url})

	if n := Broadcast(state, "测试", nil); n != 0 {
		t.Errorf("通道连不上时应该返回 0,实际 %d", n)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// These requests never leave the process, including fixtures using vendor hostnames.
type webhookTransport func(*http.Request) (*http.Response, error)

func (f webhookTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWebhookBusinessResponsesAndVendorPayloads(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, tc := range []struct{ name, host, response, wantError string }{
		{"feishu accepted", "open.feishu.cn", `{"code":0,"msg":"success"}`, ""},
		{"lark accepted", "open.larksuite.com", `{"code":0}`, ""},
		{"feishu rejected", "open.feishu.cn", `{"code":19002,"data":{},"msg":"params error, msg_type need"}`, "19002"},
		{"feishu security rejected", "open.feishu.cn", `{"code":19021,"msg":"sign match fail"}`, "sign match fail"},
		{"feishu legacy accepted", "open.feishu.cn", `{"StatusCode":0,"StatusMessage":"success"}`, ""},
		{"feishu legacy rejected", "open.feishu.cn", `{"StatusCode":19024,"StatusMessage":"keyword missing"}`, "keyword missing"},
		{"feishu malformed", "open.feishu.cn", `ok`, "无效"},
		{"feishu missing result", "open.feishu.cn", `{}`, "缺少"},
		{"feishu code 200 is not success", "open.feishu.cn", `{"code":200}`, "code 200"},
		{"dingtalk accepted", "oapi.dingtalk.com", `{"errcode":0,"errmsg":"ok"}`, ""},
		{"dingtalk rejected", "oapi.dingtalk.com", `{"errcode":310000,"errmsg":"keywords not in content"}`, "keywords not in content"},
		{"quoted error code", "open.feishu.cn", `{"code":"19002","msg":"bad"}`, "19002"},
		{"custom proxy feishu response", "hooks.invalid", `{"code":19002,"msg":"rejected"}`, "19002"},
		{"custom proxy dingtalk response", "hooks.invalid", `{"errcode":310000,"errmsg":"rejected"}`, "310000"},
		{"one successful field cannot mask failure", "hooks.invalid", `{"code":0,"errcode":310000,"errmsg":"rejected"}`, "310000"},
		{"custom empty response", "hooks.invalid", ``, ""},
		{"custom text response", "hooks.invalid", `ok`, ""},
		{"custom JSON response", "hooks.invalid", `{"ok":true}`, ""},
		{"custom textual code", "hooks.invalid", `{"code":"OK"}`, ""},
		{"bark style code 200", "hooks.invalid", `{"code":200,"message":"success"}`, ""},
		{"custom error with message", "hooks.invalid", `{"code":500,"message":"queue full"}`, "queue full"},
		{"oversized response", "hooks.invalid", strings.Repeat(" ", (64<<10)+1), "过大"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			http.DefaultTransport = webhookTransport(func(r *http.Request) (*http.Response, error) {
				var payload map[string]interface{}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if r.Header.Get("Content-Type") != "application/json" {
					t.Fatal("missing JSON header")
				}
				if tc.host == "oapi.dingtalk.com" {
					text, _ := payload["text"].(map[string]interface{})
					if text == nil || text["content"] != "有货了" || payload["msgtype"] != "text" {
						t.Fatalf("invalid DingTalk payload: %v", payload)
					}
				} else if payload["text"] != "有货了" || payload["message"] != "有货了" {
					t.Fatalf("legacy fields changed: %v", payload)
				}
				content, _ := payload["content"].(map[string]interface{})
				if content == nil || content["text"] != "有货了" || payload["msg_type"] != "text" {
					t.Fatalf("invalid Feishu payload: %v", payload)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.response)), Request: r}, nil
			})
			err := sendWebhook("https://"+tc.host+"/fixture", "有货了")
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %q, got %v", tc.wantError, err)
			}
		})
	}
}

func TestWebhookBusinessErrorNotCountedAsDelivered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":19002,"msg":"msg_type need"}`)
	}))
	defer srv.Close()
	state := testState(t)
	state.Config.Set(types.Config{NotifyWebhookURL: srv.URL})
	delivered, channels := BroadcastWithStatus(state, "测试", nil)
	if delivered != 0 || len(channels) != 5 || channels[1].OK || !strings.Contains(channels[1].Detail, "19002") {
		t.Fatalf("false success: %d %+v", delivered, channels)
	}
	if ok, reason := AnyAvailable(state, true); ok || !strings.Contains(reason, "19002") {
		t.Fatalf("false healthy: %v %s", ok, reason)
	}
}

func TestSendServerChanPostsTitleAndDesp(t *testing.T) {
	var title, desp string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		title = r.PostForm.Get("title")
		desp = r.PostForm.Get("desp")
		io.WriteString(w, `{"code":0,"message":"ok"}`)
	}))
	defer srv.Close()
	if err := sendServerChan(srv.URL, "24sk602 有货了", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if title == "" || desp != "24sk602 有货了" {
		t.Fatalf("unexpected form: title=%q desp=%q", title, desp)
	}
}

// tags 是官方可选参数:有值时按原样放进表单(多个标签用竖线分隔),
// 空白值不发,免得对方把空串也记成一个标签。
func TestSendServerChanIncludesTags(t *testing.T) {
	var tags string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		tags = r.PostForm.Get("tags")
		io.WriteString(w, `{"code":0,"message":"ok"}`)
	}))
	defer srv.Close()
	if err := sendServerChan(srv.URL, "有货了", "  补货|OVH  "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tags != "补货|OVH" {
		t.Fatalf("tags 应变 trim 后原样发出, got %q", tags)
	}
}

func TestSendServerChanBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"code":40001,"message":"bad sendkey"}`)
	}))
	defer srv.Close()
	err := sendServerChan(srv.URL, "x", "")
	if err == nil || !strings.Contains(err.Error(), "40001") {
		t.Fatalf("expected business error, got %v", err)
	}
}

func TestSendServerChanRejectsNonHTTP(t *testing.T) {
	if err := sendServerChan("ftp://example.com/send/x.send", "x", ""); err == nil {
		t.Fatal("expected scheme error")
	}
}

// Server酱 Max 走新版 JSON 接口:SendKey 只进 Bearer 头,tags 必须是数组。
func TestSendServerChanMaxSendsBearerJSON(t *testing.T) {
	var gotPath, gotAuth, gotCT string
	var body map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"pushid":"401","message_id":"401"}`)
	}))
	defer srv.Close()
	old := scmaxEndpoint
	scmaxEndpoint = func(uid string) string { return srv.URL + "/" + uid + ".max.ft07.com/v1/send" }
	defer func() { scmaxEndpoint = old }()

	key := "scx-123-" + strings.Repeat("a", 24)
	if err := sendServerChan(key, "有货了", "  补货 || OVH  "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotPath != "/123.max.ft07.com/v1/send" {
		t.Errorf("endpoint path=%q", gotPath)
	}
	if gotAuth != "Bearer "+key {
		t.Errorf("SendKey 必须放 Authorization: Bearer 头, got %q", gotAuth)
	}
	if !strings.Contains(gotCT, "application/json") {
		t.Errorf("Content-Type=%q", gotCT)
	}
	if body["title"] != "OVH 控制台" || body["desp"] != "有货了" {
		t.Errorf("body=%v", body)
	}
	tags, ok := body["tags"].([]interface{})
	if !ok || len(tags) != 2 || tags[0] != "补货" || tags[1] != "OVH" {
		t.Errorf("tags 应为去空去重后的数组, got %v", body["tags"])
	}
}

// 429 必须按 Retry-After 退避后重试;Retry-After:0 表示立即重试。
func TestSendServerChanMaxRetries429WithRetryAfter(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":"rate_limited"}`)
			return
		}
		io.WriteString(w, `{"pushid":"1","message_id":"1"}`)
	}))
	defer srv.Close()
	old := scmaxEndpoint
	scmaxEndpoint = func(uid string) string { return srv.URL + "/v1/send" }
	defer func() { scmaxEndpoint = old }()
	start := time.Now()
	if err := sendServerChan("scx-9-abc", "x", ""); err != nil {
		t.Fatalf("Retry-After 后应重试成功: %v", err)
	}
	if calls != 2 {
		t.Fatalf("应重试一次, calls=%d", calls)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Retry-After:0 应立刻重试")
	}
}

// 401 的报错要说明原因,但绝不能把 SendKey 带出去。
func TestSendServerChanMaxAuthErrorHidesKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"invalid_key"}`)
	}))
	defer srv.Close()
	old := scmaxEndpoint
	scmaxEndpoint = func(uid string) string { return srv.URL + "/v1/send" }
	defer func() { scmaxEndpoint = old }()
	key := "scx-7-supersecret-token-value"
	err := sendServerChan(key, "x", "")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
	if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("错误信息泄露了 SendKey: %v", err)
	}
}

// 既不是 scx- SendKey 也不是完整 URL 时要在发请求之前报错。
func TestSendServerChanRejectsUnknownTarget(t *testing.T) {
	for _, target := range []string{"scx-0-abc", "scx-no-uid", "not-a-url"} {
		if err := sendServerChan(target, "x", ""); err == nil {
			t.Errorf("%q 应被拒绝", target)
		}
	}
}

// Retry-After 支持秒数与 HTTP-date;缺失/非法退 1 秒,过大的值夹到上限。
func TestParseRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     time.Duration
	}{
		{"empty", "", time.Second},
		{"seconds", "5", 5 * time.Second},
		{"zero", "0", 0},
		{"clamped", "99999", scmaxMaxRetryWait},
		{"invalid", "later", time.Second},
		{"http date past", "Wed, 21 Oct 2015 07:28:00 GMT", 0},
	} {
		if got := parseRetryAfter(tc.in); got != tc.want {
			t.Errorf("%s: parseRetryAfter(%q)=%v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSendMeowPostsJSON(t *testing.T) {
	var path string
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":200,"data":true,"msg":"发送成功"}`)
	}))
	defer srv.Close()
	old := meowBaseURL
	meowBaseURL = srv.URL
	defer func() { meowBaseURL = old }()
	if err := sendMeow("JohnDoe", "有货了", ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if path != "/JohnDoe" || body["msg"] != "有货了" || body["title"] == "" {
		t.Fatalf("unexpected request: path=%q body=%v", path, body)
	}
}

// 分类是可选字段:填了就必须原样出现在 JSON body 里(官方按 Unicode 字符计长度,
// 前端/后端已各自校验),首尾空白要在发出前去掉。
func TestSendMeowPostsCategory(t *testing.T) {
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"status":200,"data":true,"msg":"发送成功"}`)
	}))
	defer srv.Close()
	old := meowBaseURL
	meowBaseURL = srv.URL
	defer func() { meowBaseURL = old }()
	if err := sendMeow("JohnDoe", "有货了", "  补货告警  "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body["category"] != "补货告警" {
		t.Fatalf("category 应变 trim 后原样发出, got %q", body["category"])
	}
}

// 没填分类时不能发空串:少了这个键,服务端的"未设置"和"设置了空值"才分得开。
func TestSendMeowOmitsEmptyCategory(t *testing.T) {
	var body map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, `{"status":200,"data":true,"msg":"发送成功"}`)
	}))
	defer srv.Close()
	old := meowBaseURL
	meowBaseURL = srv.URL
	defer func() { meowBaseURL = old }()
	if err := sendMeow("JohnDoe", "有货了", "   "); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := body["category"]; ok {
		t.Fatalf("空白分类不应发送 category 键, got %q", body["category"])
	}
}

func TestSendMeowBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"status":404,"data":false,"msg":"昵称未注册"}`)
	}))
	defer srv.Close()
	old := meowBaseURL
	meowBaseURL = srv.URL
	defer func() { meowBaseURL = old }()
	err := sendMeow("Nobody", "x", "")
	if err == nil || !strings.Contains(err.Error(), "昵称未注册") {
		t.Fatalf("expected business error, got %v", err)
	}
}

func TestSendMeowRejectsBadNickname(t *testing.T) {
	if err := sendMeow("a/b", "x", ""); err == nil {
		t.Fatal("expected nickname error")
	}
}
