package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

type unifiedMockUpstream struct {
	provider.Upstream
	kind     provider.Kind
	models   []provider.ModelInfo
	mu       sync.Mutex
	calls    []string
	seenBody []string
	handler  func(uid string, body string) (int, string, []byte)
	chatFn   func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error)
	streamFn func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error)
	aggFn    func(r io.Reader, model string) (map[string]any, error)
}

func (m *unifiedMockUpstream) FetchModels(a *auth.Auth) ([]provider.ModelInfo, error) {
	return m.models, nil
}

func (m *unifiedMockUpstream) Classify(code int, body string) provider.ErrKind {
	switch code {
	case 503:
		return provider.ErrServer
	case 429:
		return provider.ErrSoftRate
	case 200:
		return provider.ErrNone
	case 401:
		return provider.ErrSessionDead
	default:
		return provider.ErrClient
	}
}

func (m *unifiedMockUpstream) ChatStream(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	m.mu.Lock()
	m.calls = append(m.calls, string(a.UID))
	m.seenBody = append(m.seenBody, string(body))
	m.mu.Unlock()
	if m.chatFn != nil {
		return m.chatFn(a, body)
	}
	if m.handler != nil {
		code, msg, extra := m.handler(a.UID, string(body))
		if code != 200 {
			return nil, code, extra, nil
		}
		if strings.Contains(msg, "STREAM_FAIL") {
			extra = []byte("data: STREAM_FAIL\n\n")
		}
		return io.NopCloser(strings.NewReader(string(extra))), 200, nil, nil
	}
	return io.NopCloser(strings.NewReader(`data: [DONE]\n\n`)), 200, nil, nil
}

func (m *unifiedMockUpstream) Aggregate(r io.Reader, model string) (map[string]any, error) {
	if m.aggFn != nil {
		return m.aggFn(r, model)
	}
	_, _ = io.Copy(io.Discard, r)
	return map[string]any{
		"object": "chat.completion", "model": m.kind.String() + "/secret-internal",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]string{"role": "assistant", "content": "ok"}}},
	}, nil
}

func (m *unifiedMockUpstream) Stream(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
	if m.streamFn != nil {
		return m.streamFn(w, r, model)
	}
	body, _ := io.ReadAll(r)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `data: {"model":%q,"choices":[{"index":0,"delta":{"content":"hello"}}]}`+"\n\n", m.kind.String()+"/internal")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if strings.Contains(string(body), "STREAM_FAIL") {
		msg := fmt.Sprintf(`data: {"model":%q,"error":{"message":%q}}`+"\n\n", m.kind.String()+"/internal", m.kind.String()+" SECRET_ERROR account=acct-1")
		_, _ = io.WriteString(w, msg)
		return nil, fmt.Errorf("stream failure")
	}
	fmt.Fprintf(w, `data: {"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n", m.kind.String()+"/internal")
	return map[string]any{"prompt_tokens": 2, "completion_tokens": 1}, nil
}

func newUnifiedTestHandler(t *testing.T) (*Handler, map[provider.Kind]*unifiedMockUpstream, map[provider.Kind]*pool.Pool) {
	t.Helper()
	dir := t.TempDir()
	runtimes := map[provider.Kind]*Runtime{}
	mocks := map[provider.Kind]*unifiedMockUpstream{}
	pools := map[provider.Kind]*pool.Pool{}
	wbModels := []provider.ModelInfo{
		{ID: "deepseek-v4.1-flash", ContextWindow: 131072, MaxTokens: 8192, SupportsReasoning: true, SupportsTools: true, ReasoningEfforts: []string{"low", "high"}},
		{ID: "deepseek-v4-pro", ContextWindow: 131072, MaxTokens: 8192, SupportsTools: true},
	}
	tcModels := []provider.ModelInfo{
		{ID: "DeepSeek-V4.1-Flash", ContextWindow: 131072, MaxTokens: 8192, SupportsReasoning: true, SupportsTools: true, ReasoningEfforts: []string{"low", "high"}},
	}
	for _, spec := range []struct {
		kind   provider.Kind
		models []provider.ModelInfo
	}{{provider.WorkBuddy, wbModels}, {provider.TraeCode, tcModels}} {
		p := pool.New(dir + "/" + spec.kind.String() + ".json")
		uid := "UID_SECRET_" + spec.kind.String()
		p.Add(&auth.Auth{Kind: spec.kind.String(), UID: uid, AccessToken: "tok-secret", ExpiresAt: 4102444800})
		p.SetCreditDetail(uid, 500, 10, 0)
		up := &unifiedMockUpstream{kind: spec.kind, models: spec.models}
		runtimes[spec.kind] = &Runtime{Kind: spec.kind, Pool: p, Upstream: up, StaticModels: spec.models}
		mocks[spec.kind] = up
		pools[spec.kind] = p
	}
	h := NewHandler(Config{
		Runtimes: runtimes, APIKey: "test-key",
		ModelRate: func(kind provider.Kind, model string) (float64, bool) {
			if kind == provider.TraeCode {
				return 0.06, true
			}
			return 0.11, true
		},
		HardCooldown: time.Minute, SoftCooldown: time.Second, ErrThreshold: 3,
		ErrCooldown: time.Second, MaxRotate: 3, SessionEnabled: true, SessionTTL: 30 * time.Minute,
	})
	return h, mocks, pools
}

func callChatTest(t *testing.T, h *Handler, model, content string, stream bool) (*httptest.ResponseRecorder, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"model": model, "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": content}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, rec.Body.String()
}

func TestPublicModelIDNormalizationAndRaccoonAliases(t *testing.T) {
	cases := []struct {
		kind provider.Kind
		in   string
		want string
	}{
		{provider.WorkBuddy, "workbuddy/deepseek-v4.1-flash (0.11x)", "deepseek-v4.1-flash"},
		{provider.TraeCode, "DeepSeek-V4.1-Flash", "deepseek-v4.1-flash"},
		{provider.Raccoon, "sn-deepseek-v4-1-flash", "deepseek-v4.1-flash"},
		{provider.Raccoon, "sn-kimi-k3", "kimi-k3"},
		{provider.Raccoon, "sn-glm-5-3-flash", "glm-5-3-flash"},
		{provider.WorkBuddy, "sn-kimi-k3", "sn-kimi-k3"}, // 别名仅在 raccoon 生效
		{provider.WorkBuddy, "deepseek-v4-flash", "deepseek-v4-flash"},
	}
	for _, c := range cases {
		if got := PublicModelID(c.kind, c.in); got != c.want {
			t.Errorf("PublicModelID(%s,%s)=%q want %q", c.kind, c.in, got, c.want)
		}
	}
}

func TestUnifiedCatalogAndSwitchSnapshot(t *testing.T) {
	h, _, _ := newUnifiedTestHandler(t)
	// 默认关闭：返回带渠道和倍率的列表。
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), `"id":"deepseek-v4.1-flash"`) {
		t.Fatal("关闭时默认目录不应出现裸版本名")
	}

	h.SetUnifiedModels(true)
	if !h.UnifiedModels() {
		t.Fatal("开启开关后 UnifiedModels 应为 true")
	}
	rec = httptest.NewRecorder()
	mreq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	mreq.Header.Set("Authorization", "Bearer test-key")
	h.ServeHTTP(rec, mreq)
	body := rec.Body.String()
	if strings.Contains(body, "upstream_id") || strings.Contains(body, "credit_rate") || strings.Contains(body, "0.11x") || strings.Contains(body, "traecode/") || strings.Contains(body, "workbuddy/") {
		t.Fatalf("统一目录泄露了渠道/倍率字段：%s", body)
	}
	var parsed struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, m := range parsed.Data {
		if m["id"] == "deepseek-v4.1-flash" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("deepseek-v4.1-flash 应恰好 1 条，实际 %d：%s", count, body)
	}

	// 旧带前缀请求：只走指定渠道，不跨供应商切换。
	rec, out := callChatTest(t, h, "workbuddy/deepseek-v4.1-flash (0.11x)", "pinned", false)
	if rec.Code != 200 || strings.Contains(out, "workbuddy/") || strings.Contains(out, "0.11x") {
		t.Fatalf("钉死请求响应异常：code=%d body=%s", rec.Code, out)
	}
}

func TestUnifiedFailoverNonRetryAndStreamSafety(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.SetUnifiedModels(true)
	// 让 workbuddy 首次 503，traecode 成功。
	var wbCalls, tcCalls int
	wbHandler := func(uid string, body string) (int, string, []byte) {
		wbCalls++
		return 503, "", []byte(`{"error":{"message":"workbuddy failed UID_SECRET_workbuddy"}}`)
	}
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		if wbCalls < 10 {
			return wbHandler(uid, body)
		}
		return 200, "", nil
	}
	mocks[provider.TraeCode].handler = func(uid string, body string) (int, string, []byte) {
		tcCalls++
		return 200, "", nil
	}
	// 先把池策略调成 round-robin 不影响 routing.New 的独立权重选择；这里重置失败池冷却以强制首个走 WB 再切 TC 的场景测试。
	rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "failover-test", false)
	if rec.Code != 200 {
		t.Fatalf("故障切换后应成功，got %d %s", rec.Code, out)
	}
	if strings.Contains(out, "workbuddy") || strings.Contains(out, "traecode") || strings.Contains(out, "UID_SECRET") {
		t.Fatalf("响应泄露供应商信息：%s", out)
	}

	// 400 请求级错误绝不重试。
	before := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		return 400, "", []byte(`{"error":{"message":"bad params UID_SECRET_workbuddy"}}`)
	}
	mocks[provider.TraeCode].handler = func(uid string, body string) (int, string, []byte) {
		return 400, "", []byte(`{"error":{"message":"bad params UID_SECRET_traecode"}}`)
	}
	rec, out = callChatTest(t, h, "deepseek-v4.1-flash", "stop-bad-request", false)
	after := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	if rec.Code != 400 || after-before != 1 {
		t.Fatalf("400 请求级错误不应重试：code=%d attempts=%d body=%s", rec.Code, after-before, out)
	}
	if strings.Contains(out, "UID_SECRET") {
		t.Fatalf("400 错误泄露账号 UID：%s", out)
	}

	// 显式 retry_policy.retry=false 禁重试。
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		return 503, "", []byte(`{"error":{"message":"no"},"retry_policy":{"retry":false}}`)
	}
	mocks[provider.TraeCode].handler = func(uid string, body string) (int, string, []byte) {
		return 503, "", []byte(`{"error":{"message":"no"},"retry_policy":{"retry":false}}`)
	}
	before = len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	rec, _ = callChatTest(t, h, "deepseek-v4.1-flash", "no-retry", false)
	after = len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	if rec.Code < 400 || after-before != 1 {
		t.Fatalf("上游禁重试指令未生效：code=%d attempts=%d", rec.Code, after-before)
	}

	// 流式中途失败：保留已输出内容，发出脱敏 error 帧，不重放，不写 model 泄露。
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) { return 200, "STREAM_FAIL", nil }
	mocks[provider.TraeCode].handler = func(uid string, body string) (int, string, []byte) { return 200, "STREAM_FAIL", nil }
	before = len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	rec, out = callChatTest(t, h, "deepseek-v4.1-flash", "STREAM_FAIL", true)
	after = len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	if after-before != 1 {
		t.Fatalf("流输出后不得重放：attempts=%d", after-before)
	}
	if !strings.Contains(out, "hello") || !strings.Contains(strings.ToLower(out), "error") {
		t.Fatalf("流输出后应包含已输出内容与错误帧：%s", out)
	}
	if strings.Contains(out, "traecode/internal") || strings.Contains(out, "workbuddy/internal") || strings.Contains(out, "SECRET_ERROR") {
		t.Fatalf("流式响应泄露了供应商或原始错误：%s", out)
	}
}
