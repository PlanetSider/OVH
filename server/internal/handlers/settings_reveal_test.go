package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/ovh-buy/server/internal/types"
)

// 凭据明文只在用户点「眼睛」时按需下发,且必须禁止缓存。
// 列表接口(GET /accounts)保持掩码的行为由 sanitizeAccount 保证,这里覆盖按需展示这一条路。
func TestRevealAccountCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st, _ := newWatchTestMonitor(t)
	acc := types.OVHAccount{
		ID:          "acc-reveal",
		Name:        "主号",
		Endpoint:    "ovh-eu",
		Zone:        "IE",
		AppKey:      "ak-1234567890",
		AppSecret:   "as-1234567890",
		ConsumerKey: "ck-1234567890",
		IAM:         "go-ovh-ie",
	}
	if err := st.DB.UpsertAccount(acc); err != nil {
		t.Fatalf("upsert account: %v", err)
	}

	router := gin.New()
	router.POST("/accounts/:id/reveal", RevealAccountCredentials(st))

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts/acc-reveal/reveal", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control=%q, want no-store", got)
	}
	var body struct {
		AppKey      string `json:"appKey"`
		AppSecret   string `json:"appSecret"`
		ConsumerKey string `json:"consumerKey"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.AppKey != acc.AppKey || body.AppSecret != acc.AppSecret || body.ConsumerKey != acc.ConsumerKey {
		t.Errorf("应原样返回已保存凭据, got %+v", body)
	}

	// 不存在的账户必须 404,不能返回空字符串让前端以为"已保存值为空"
	missing := httptest.NewRecorder()
	router.ServeHTTP(missing, httptest.NewRequest(http.MethodPost, "/accounts/nope/reveal", nil))
	if missing.Code != http.StatusNotFound {
		t.Errorf("missing account status=%d", missing.Code)
	}
}

// MeoW 分类名的官方限制是 trim 后最多 10 个字、不含换行或控制字符;
// 超长必须在保存时挡住(服务端会整条拒绝,不会截断)。
func TestValidateMeowCategory(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"ten latin", "1234567890", ""},
		{"four cjk five latin", "补货告警ABCDE", ""},
		{"eleven chars", "补货告警ABCDEFG", "MeoW 分类名最多 10 个字"},
		{"newline", "补货\n告警", "MeoW 分类名不能包含换行或控制字符"},
		{"tab", "补货\t告警", "MeoW 分类名不能包含换行或控制字符"},
	} {
		if got := validateMeowCategory(tc.in); got != tc.want {
			t.Errorf("%s: validateMeowCategory(%q)=%q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

// Server酱的推送目标既可能是 Max 的 SendKey,也可能是旧的完整地址;
// 两种都要在校验阶段区分开,填错时保存就失败,而不是等通知发不出去。
func TestValidateServerChanTarget(t *testing.T) {
	validKey := "scx-123-" + strings.Repeat("a", 24)
	for _, tc := range []struct {
		name, in string
		ok       bool
	}{
		{"empty", "", true},
		{"max key", validKey, true},
		{"bad uid", "scx-0-abc", false},
		{"missing token", "scx-123-", false},
		{"legacy url", "https://9.push.ft07.com/send/sctp9tabc.send", true},
		{"plain text", "not-a-url", false},
	} {
		got := validateServerChanTarget(tc.in)
		if tc.ok && got != "" {
			t.Errorf("%s: 期望通过, got %q", tc.name, got)
		}
		if !tc.ok && got == "" {
			t.Errorf("%s: 期望拒绝", tc.name)
		}
	}
}
