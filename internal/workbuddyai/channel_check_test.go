package workbuddyai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/provider"
)

// TestChatHeadersDesktopIdentity 国际版桌面端 5.8.4 出站身份：
// 渠道校验缺 UA / X-Conversation-ID / X-Agent-* / X-Product=SaaS 即回 400 code=11-128。
func TestChatHeadersDesktopIdentity(t *testing.T) {
	a := &auth.Auth{UID: "u1", Domain: "www.workbuddy.ai"}
	a.AccessToken = "tok-test"
	req, _ := http.NewRequest(http.MethodPost, "https://www.workbuddy.ai/v2/chat/completions", nil)
	chatHeaders(req, a)

	if got := req.Header.Get("User-Agent"); got != chatClientUA {
		t.Fatalf("User-Agent = %q, want %q", got, chatClientUA)
	}
	wantPresent := []string{
		"X-Conversation-ID", "X-Conversation-Request-ID", "X-Conversation-Message-ID",
		"X-Request-ID", "X-Root-Request-ID", "X-Trace-ID", "traceparent", "b3",
		"X-B3-TraceId", "X-B3-SpanId",
	}
	for _, k := range wantPresent {
		if req.Header.Get(k) == "" {
			t.Errorf("missing required header %s", k)
		}
	}
	if got := req.Header.Get("X-Product"); got != "SaaS" {
		t.Errorf("X-Product = %q, want SaaS", got)
	}
	if got := req.Header.Get("X-Agent-Intent"); got != "craft" {
		t.Errorf("X-Agent-Intent = %q, want craft", got)
	}
	if got := req.Header.Get("X-Agent-Type"); got != "main" {
		t.Errorf("X-Agent-Type = %q, want main", got)
	}
	if got := req.Header.Get("X-Private-Data"); got != "true" {
		t.Errorf("X-Private-Data = %q, want true", got)
	}
	if got := req.Header.Get("X-CodeBuddy-Request"); got != "1" {
		t.Errorf("X-CodeBuddy-Request = %q, want 1", got)
	}
	if got := req.Header.Get("X-IDE-Version"); got != chatIDEVersion {
		t.Errorf("X-IDE-Version = %q, want %s", got, chatIDEVersion)
	}
	// 安全红线：绝不带 X-Refresh-Token。
	if req.Header.Get("X-Refresh-Token") != "" {
		t.Error("chat request must never carry X-Refresh-Token")
	}
}

func resetCatalogCacheForTest() {
	cache.mu.Lock()
	cache.models = nil
	cache.fetched = time.Time{}
	cache.v3 = nil
	cache.v3OK = false
	cache.v3Fetched = time.Time{}
	cache.mu.Unlock()
}

// TestFetchCatalogConsoleFallback v2 目录 404 时回退 /console 目录并缓存促销倍率。
func TestFetchCatalogConsoleFallback(t *testing.T) {
	resetCatalogCacheForTest()
	defer resetCatalogCacheForTest()

	var v2Hits, consoleHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case EpCatalog:
			atomic.AddInt32(&v2Hits, 1)
			http.NotFound(w, r)
		case EpCatalogConsole:
			atomic.AddInt32(&consoleHits, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"agents": []any{map[string]any{"name": "cli", "models": []string{"hy3"}}},
					"models": []any{map[string]any{"id": "hy3", "name": "Hy3", "credits": "x0.50"}},
					"modelPromotions": []any{
						map[string]any{"enabled": true, "modelIds": []string{"hy3"}, "discount": map[string]any{"factor": 0}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewWithBase(srv.URL)
	out, err := c.fetchCatalog(&auth.Auth{})
	if err != nil || len(out) != 1 || out[0].ID != "hy3" {
		t.Fatalf("console fallback failed: out=%v err=%v", out, err)
	}
	if atomic.LoadInt32(&v2Hits) != 1 || atomic.LoadInt32(&consoleHits) != 1 {
		t.Fatalf("unexpected hits: v2=%d console=%d", v2Hits, consoleHits)
	}
	promo := c.fetchPromotions(&auth.Auth{})
	if v, ok := promo["hy3"]; !ok || v != 0 {
		t.Fatalf("promotion discount not cached: %+v", promo)
	}
}

// TestFetchModelsV3FallbackWhenCatalogDown 当 v2/console 目录全部失败时回退 /v3/config。
func TestFetchModelsV3FallbackWhenCatalogDown(t *testing.T) {
	resetCatalogCacheForTest()
	defer resetCatalogCacheForTest()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == EpCatalogV3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"models": []any{map[string]any{"id": "v3-only-model", "name": "V3 Only", "maxInputTokens": 128000}},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error_msg":"404 Route Not Found"}`)
	}))
	defer srv.Close()

	c := NewWithBase(srv.URL)
	models, err := c.FetchModels(&auth.Auth{})
	if err != nil {
		t.Fatalf("FetchModels should fall back to v3, got err=%v", err)
	}
	found := false
	for _, m := range models {
		if m.ID == "v3-only-model" {
			found = true
		}
	}
	if !found {
		t.Fatalf("v3-only model missing from result: %+v", models)
	}
}

// TestClassifyChannelCheckNotAccountFault 11-128 渠道校验属请求级拦截，不得冷却/禁用账号。
func TestClassifyChannelCheckNotAccountFault(t *testing.T) {
	cases := []string{
		`{"code":11-128,"msg":"request illegal","displayTips":{"zh":"这次调用没通过渠道校验，可能不是官方客户端发出的。"}}`,
		`{"code":"11-128","msg":"request illegal"}`,
		`{"code":11-128,"msg":"Illegal API invocation from an unapproved channel"}`,
	}
	for _, body := range cases {
		if got := Classify(400, body); got != provider.ErrContentBlocked {
			t.Errorf("Classify(400, %s) = %v, want ErrContentBlocked(%v)", body, got, provider.ErrContentBlocked)
		}
	}
	// 真实账号级 request illegal（非 11-128）仍保留原分类，不回归。
	if got := Classify(400, `{"code":11140,"msg":"request illegal"}`); got != provider.ErrAccountFault {
		t.Errorf("non-11-128 request illegal should stay ErrAccountFault, got %v", got)
	}
}
