package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/ledger"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	statsEngine "workbuddy-api/internal/stats"
)

// udbBaseUpstream 不实现 ChatStreamContext，用于验证旧 ChatStream 兼容路径。
type udbBaseUpstream struct {
	provider.Upstream
	kind       provider.Kind
	models     []provider.ModelInfo
	chatFn     func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error)
	streamFn   func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error)
	aggFn      func(r io.Reader, model string) (map[string]any, error)
	classifyFn func(status int, body string) provider.ErrKind

	mu         sync.Mutex
	chatCalls  int
	seenBodies []string
}

func (u *udbBaseUpstream) FetchModels(*auth.Auth) ([]provider.ModelInfo, error) {
	return u.models, nil
}

func (u *udbBaseUpstream) RefreshToken(*auth.Auth) error { return nil }

func (u *udbBaseUpstream) Classify(status int, body string) provider.ErrKind {
	if u.classifyFn != nil {
		return u.classifyFn(status, body)
	}
	switch {
	case status == http.StatusTooManyRequests:
		return provider.ErrSoftRate
	case status == http.StatusUnauthorized:
		return provider.ErrSessionDead
	case status >= 500:
		return provider.ErrServer
	case status >= 400:
		return provider.ErrClient
	default:
		return provider.ErrNone
	}
}

func (u *udbBaseUpstream) ChatStream(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	u.mu.Lock()
	u.chatCalls++
	u.seenBodies = append(u.seenBodies, string(body))
	u.mu.Unlock()
	if u.chatFn != nil {
		return u.chatFn(a, body)
	}
	return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), http.StatusOK, nil, nil
}

func (u *udbBaseUpstream) Aggregate(r io.Reader, model string) (map[string]any, error) {
	if u.aggFn != nil {
		return u.aggFn(r, model)
	}
	_, _ = io.Copy(io.Discard, r)
	return map[string]any{
		"id": "chatcmpl-udb", "object": "chat.completion", "model": model,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "ok"},
		}},
	}, nil
}

func (u *udbBaseUpstream) Stream(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
	if u.streamFn != nil {
		return u.streamFn(w, r, model)
	}
	_, _ = io.Copy(io.Discard, r)
	_, _ = io.WriteString(w, `data: {"id":"c1","model":"`+model+`","choices":[{"index":0,"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
	return nil, nil
}

func (u *udbBaseUpstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.chatCalls
}

// udbCtxUpstream 显式实现 provider.ContextChatStreamer。
type udbCtxUpstream struct {
	*udbBaseUpstream
	ctxFn    func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error)
	ctxCalls atomic.Int32
}

func (u *udbCtxUpstream) ChatStreamContext(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	u.ctxCalls.Add(1)
	u.mu.Lock()
	u.chatCalls++
	u.seenBodies = append(u.seenBodies, string(body))
	u.mu.Unlock()
	return u.ctxFn(ctx, a, body)
}

func newUDBHandler(t *testing.T, runtimes map[provider.Kind]*Runtime, maxRotate int) *Handler {
	t.Helper()
	h := NewHandler(Config{
		Runtimes:     runtimes,
		APIKey:       "udb-key",
		MaxRotate:    maxRotate,
		HardCooldown: time.Minute,
		SoftCooldown: time.Second,
		ErrThreshold: 3,
		ErrCooldown:  time.Second,
		ModelRate: func(kind provider.Kind, model string) (float64, bool) {
			if kind == provider.WorkBuddy {
				return 0.05, true // 优先选 WorkBuddy，便于确定性测试故障转移顺序
			}
			return 0.5, true
		},
	})
	h.SetUnifiedModels(true)
	return h
}

func newUDBRuntime(kind provider.Kind, uid string, models []provider.ModelInfo, up *udbBaseUpstream) *Runtime {
	p := pool.New("")
	p.Add(&auth.Auth{
		Kind: kind.String(), UID: uid, AccessToken: "synthetic-token",
		ExpiresAt: time.Now().Add(2 * time.Hour).Unix(),
	})
	up.kind = kind
	up.models = models
	return &Runtime{Kind: kind, Pool: p, Upstream: up, StaticModels: models}
}

func callUDB(t *testing.T, h *Handler, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer udb-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func udbChatPayload(model string, stream bool) map[string]any {
	return map[string]any{
		"model": model, "stream": stream,
		"messages": []any{map[string]any{"role": "user", "content": "synthetic prompt"}},
	}
}

func assertSingleJSONErrorWithReqID(t *testing.T, rec *httptest.ResponseRecorder, forbidden ...string) {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("响应不是单个合法 JSON（疑似空体或重复写入）: code=%d body=%q err=%v", rec.Code, rec.Body.String(), err)
	}
	errObj, ok := obj["error"].(map[string]any)
	if !ok {
		t.Fatalf("缺少 error 对象: %s", rec.Body.String())
	}
	reqID, _ := errObj["request_id"].(string)
	if reqID == "" || reqID != rec.Header().Get("X-Request-ID") {
		t.Fatalf("错误响应缺少匹配 request_id: header=%q body=%s", rec.Header().Get("X-Request-ID"), rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("非 2xx 错误响应不得包含 [DONE]: %s", rec.Body.String())
	}
	for _, s := range forbidden {
		if s != "" && strings.Contains(rec.Body.String(), s) {
			t.Fatalf("错误响应泄露未脱敏内容 %q: %s", s, rec.Body.String())
		}
	}
}

// ---------------------------------------------------------------------------
// 1. 能力未知 ≠ 明确不支持；ContextFromAPI=true 缺失工具字段仍允许 DSH 工具路由
// ---------------------------------------------------------------------------

func TestUDBCapabilityUnknownNotRejectedAndDSHToolRouting(t *testing.T) {
	unknownAPI := provider.ModelInfo{
		ID: "DeepSeek-DSH-Flash", ContextFromAPI: true,
		ContextWindow: 128000, MaxTokens: 8192,
	}
	toolReq := unifiedRequirements{tools: true}
	if got := itemCapabilityVerdict(unknownAPI, toolReq); got == capFitNo {
		t.Fatalf("ContextFromAPI=true 但工具字段缺失只能算未知，不得判为禁止: %v", got)
	}
	multiUnknown := unifiedRequirements{tools: true, images: true, needReas: true, effort: "high"}
	if got := itemCapabilityVerdict(unknownAPI, multiUnknown); got != capFitUnknown {
		t.Fatalf("工具/图片/推理均未知时应返回 capFitUnknown，got=%v", got)
	}

	// 档位可邻近映射时视为满足；真正未声明的未知档位、已知 MaxTokens / ContextWindow 超限仍必须排除。
	if got := itemCapabilityVerdict(provider.ModelInfo{
		ContextFromAPI: true, ReasoningEfforts: []string{"low", "high"},
	}, unifiedRequirements{effort: "max", needReas: true}); got != capFitYes {
		t.Fatalf("max 应能邻近映射到 high，不应判为明确不支持，got=%v", got)
	}
	if got := itemCapabilityVerdict(provider.ModelInfo{
		ContextFromAPI: true, ReasoningEfforts: []string{"low", "high"},
	}, unifiedRequirements{effort: "unknown-effort", needReas: true}); got != capFitNo {
		t.Fatalf("未在档表中精确声明的未知努力级别必须排除，got=%v", got)
	}
	if got := itemCapabilityVerdict(unknownAPI, unifiedRequirements{tools: true, maxOut: 16384}); got != capFitNo {
		t.Fatalf("已知输出上限超限必须排除，got=%v", got)
	}
	if got := itemCapabilityVerdict(unknownAPI, unifiedRequirements{ctxLen: 256000}); got != capFitNo {
		t.Fatalf("已知上下文超限必须排除，got=%v", got)
	}

	// 混合目录：有明确支持工具时优先明确支持；全部未知时保留 DSH 候选。
	explicit := unknownAPI
	explicit.ID = "deepseek-explicit-tools"
	explicit.SupportsTools = true
	pWB := newUDBRuntime(provider.WorkBuddy, "uid-unknown-dsh", []provider.ModelInfo{unknownAPI}, &udbBaseUpstream{})
	pTC := newUDBRuntime(provider.TraeCode, "uid-explicit-tools", []provider.ModelInfo{explicit}, &udbBaseUpstream{})
	hMix := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: pWB, provider.TraeCode: pTC}, 3)
	_, cands := hMix.unifiedCandidatesFor("deepseek-dsh-flash", toolReq)
	if len(cands) != 1 || cands[0].kind != provider.WorkBuddy {
		t.Fatalf("单一未知候选应保留给 DSH 工具请求: %+v", cands)
	}

	m2 := unknownAPI
	m2.ID = "DeepSeek-V4.1-Flash"
	m2.SupportsTools = true
	unknownSameGroup := unknownAPI
	unknownSameGroup.ID = "DeepSeek-V4.1-Flash"
	upTC := &udbBaseUpstream{}
	rtWB := newUDBRuntime(provider.WorkBuddy, "uid-u1", []provider.ModelInfo{unknownSameGroup}, &udbBaseUpstream{})
	rtTC := newUDBRuntime(provider.TraeCode, "uid-u2", []provider.ModelInfo{m2}, upTC)
	hSame := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC}, 3)
	_, cands = hSame.unifiedCandidatesFor("deepseek-v4.1-flash", toolReq)
	if len(cands) != 1 || cands[0].kind != provider.TraeCode {
		t.Fatalf("存在明确支持工具的候选时应优先明确支持，got=%+v", cands)
	}

	// DSH 端到端回归：唯一候选 ContextFromAPI=true、SupportsTools 缺失，带工具请求必须能路由成功。
	up := &udbBaseUpstream{
		aggFn: func(r io.Reader, model string) (map[string]any, error) {
			_, _ = io.Copy(io.Discard, r)
			return map[string]any{
				"object": "chat.completion", "model": model,
				"choices": []any{map[string]any{
					"index": 0, "finish_reason": "tool_calls",
					"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
						map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "ping", "arguments": "{}"}},
					}},
				}},
			}, nil
		},
	}
	rt := newUDBRuntime(provider.WorkBuddy, "uid-dsh", []provider.ModelInfo{unknownAPI}, up)
	hDSH := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rt}, 3)
	payload := udbChatPayload("deepseek-dsh-flash", false)
	payload["tools"] = []any{map[string]any{
		"type": "function", "function": map[string]any{"name": "ping", "parameters": map[string]any{"type": "object"}},
	}}
	rec := callUDB(t, hDSH, payload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ping") {
		t.Fatalf("ContextFromAPI=true 且工具字段缺失的 DSH 模型应允许带工具调用: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if up.calls() != 1 {
		t.Fatalf("DSH 工具请求应命中上游 1 次，实际 %d", up.calls())
	}
}

// ---------------------------------------------------------------------------
// 2. 流前错误在 iter+1 == maxRotate / maxRotate=1 时必须写脱敏非 2xx + reqID
// ---------------------------------------------------------------------------

func TestUDBLastStreamAttemptWritesNon2xxInsteadOfEmpty200(t *testing.T) {
	t.Run("maxRotate1_rate_limit_frame_with_done", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		up := &udbBaseUpstream{
			streamFn: func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.Copy(io.Discard, r)
				_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"SECRET_LIMIT uid=UID_SECRET\"}}\n\ndata: [DONE]\n\n")
				return nil, nil
			},
		}
		rt := newUDBRuntime(provider.WorkBuddy, "UID_SECRET", []provider.ModelInfo{{ID: "deepseek-v4.1-flash", SupportsTools: true}}, up)
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rt}, 1)
		h.stats = st
		rec := callUDB(t, h, udbChatPayload("deepseek-v4.1-flash", true))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("maxRotate=1 流前限流耗尽预算应返回 429，实际 %d body=%q", rec.Code, rec.Body.String())
		}
		assertSingleJSONErrorWithReqID(t, rec, "SECRET_LIMIT", "UID_SECRET")
		if logs := st.Logs(5); len(logs) != 1 || logs[0].Status != http.StatusTooManyRequests {
			t.Fatalf("运行统计请求行应记录 429 失败，got=%+v", logs)
		}
		if snap := st.Snapshot(time.Now()); snap.Reqs != 0 {
			t.Fatalf("失败请求不得计入 AddUsage 成功请求数，got Reqs=%d", snap.Reqs)
		}
	})

	t.Run("multi_attempt_budget_exhausted_keeps_last_429", func(t *testing.T) {
		upWB := &udbBaseUpstream{
			streamFn: func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.Copy(io.Discard, r)
				_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"WB_SECRET\"}}\n\ndata: [DONE]\n\n")
				return nil, nil
			},
		}
		upTC := &udbBaseUpstream{
			streamFn: func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.Copy(io.Discard, r)
				_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"TC_SECRET\"}}\n\ndata: [DONE]\n\n")
				return nil, nil
			},
		}
		mWB := provider.ModelInfo{ID: "deepseek-v4.1-flash", SupportsTools: true}
		mTC := provider.ModelInfo{ID: "DeepSeek-V4.1-Flash", SupportsTools: true}
		rtWB := newUDBRuntime(provider.WorkBuddy, "uid-wb", []provider.ModelInfo{mWB}, upWB)
		rtTC := newUDBRuntime(provider.TraeCode, "uid-tc", []provider.ModelInfo{mTC}, upTC)
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC}, 2)
		rec := callUDB(t, h, udbChatPayload("deepseek-v4.1-flash", true))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("两次可重试限流耗尽后应返回 429 而非 200/503，实际 %d body=%q", rec.Code, rec.Body.String())
		}
		assertSingleJSONErrorWithReqID(t, rec, "WB_SECRET", "TC_SECRET")
		if upWB.calls()+upTC.calls() != 2 {
			t.Fatalf("maxRotate=2 应恰好尝试 2 次，实际 %d", upWB.calls()+upTC.calls())
		}
	})

	t.Run("committed_stream_failure_never_retries_or_appends_done", func(t *testing.T) {
		upWB := &udbBaseUpstream{
			streamFn: func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.Copy(io.Discard, r)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"COMMITTED_SECRET\"}}\n\n")
				return nil, errors.New("committed stream broke SECRET")
			},
		}
		upTC := &udbBaseUpstream{}
		rtWB := newUDBRuntime(provider.WorkBuddy, "uid-wb-c", []provider.ModelInfo{{ID: "deepseek-v4.1-flash"}}, upWB)
		rtTC := newUDBRuntime(provider.TraeCode, "uid-tc-c", []provider.ModelInfo{{ID: "DeepSeek-V4.1-Flash"}}, upTC)
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC}, 3)
		rec := callUDB(t, h, udbChatPayload("deepseek-v4.1-flash", true))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "partial") {
			t.Fatalf("已提交流应保持 HTTP 200 与已输出内容: code=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("已提交失败流绝不能补成功 [DONE]: %s", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "COMMITTED_SECRET") {
			t.Fatalf("已提交失败流错误帧未脱敏: %s", rec.Body.String())
		}
		if upWB.calls()+upTC.calls() != 1 {
			t.Fatalf("已提交 200 后绝不重试换号，实际总调用=%d", upWB.calls()+upTC.calls())
		}
	})
}

// ---------------------------------------------------------------------------
// 3. provider.ContextChatStreamer / veto / 超时 504 / 客户端取消不重放
// ---------------------------------------------------------------------------

func TestUDBContextStreamerVetoTimeoutAndCancellation(t *testing.T) {
	t.Run("transport_error_respBody_retry_false_veto_respected", func(t *testing.T) {
		// veto 体藏在 terr 同时返回的 respBody 中（terr 分类本身可重试）。
		// 修复前 classifyUnifiedTransportError(ctx, terr, nil) 丢 body 导致 veto 被忽略、继续换号。
		mk := func(uid string) (*udbCtxUpstream, *Runtime) {
			base := &udbBaseUpstream{}
			cu := &udbCtxUpstream{udbBaseUpstream: base}
			cu.ctxFn = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
				return nil, http.StatusServiceUnavailable, []byte(`{"error":{"message":"SECRET_VETO"},"retry_policy":{"retry":false}}`),
					&provider.Error{Kind: provider.ErrServer, Status: http.StatusServiceUnavailable, Msg: "secret"}
			}
			rt := newUDBRuntime(provider.WorkBuddy, uid, nil, base)
			rt.Upstream = cu
			return cu, rt
		}
		cu1, rt1 := mk("uid-v1")
		cu2, rt2 := mk("uid-v2")
		// 两个独立账号放在同一池，让 retry=true 时有号可换；veto 生效则只调 1 次。
		rt1.Pool.Add(&auth.Auth{Kind: provider.WorkBuddy.String(), UID: "uid-v2", AccessToken: "tok2", ExpiresAt: time.Now().Add(time.Hour).Unix()})
		rt2.Pool = rt1.Pool
		_ = cu2
		cu1.ctxFn = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return nil, 0, []byte(`{"retry":false,"error":"SECRET_VETO"}`),
				&provider.Error{Kind: provider.ErrServer, Status: http.StatusServiceUnavailable, Msg: "secret"}
		}
		rt1.StaticModels = []provider.ModelInfo{{ID: "deepseek-v4.1-flash"}}
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rt1}, 3)
		rec := callUDB(t, h, udbChatPayload("workbuddy/deepseek-v4.1-flash", false))
		if rec.Code < 400 {
			t.Fatalf("上游 retry:false veto 必须返回非 2xx，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		assertSingleJSONErrorWithReqID(t, rec, "SECRET_VETO")
		if n := cu1.ctxCalls.Load(); n != 1 {
			t.Fatalf("transport error 携带 retry:false 时 veto 被忽略导致重试，调用次数=%d want 1", n)
		}
	})

	t.Run("deadline_exceeded_uncommitted_writes_504_once", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		base := &udbBaseUpstream{}
		cu := &udbCtxUpstream{udbBaseUpstream: base}
		cu.ctxFn = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			<-ctx.Done()
			return nil, 0, nil, ctx.Err()
		}
		rt := newUDBRuntime(provider.WorkBuddy, "uid-to", []provider.ModelInfo{{ID: "deepseek-v4.1-flash"}}, base)
		rt.Upstream = cu
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rt}, 3)
		h.cfg.UpstreamTimeout = 50 * time.Millisecond
		h.stats = st
		rec := callUDB(t, h, udbChatPayload("workbuddy/deepseek-v4.1-flash", false))
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("总超时未提交响应必须明确写 504，实际 %d body=%q", rec.Code, rec.Body.String())
		}
		assertSingleJSONErrorWithReqID(t, rec)
		if cu.ctxCalls.Load() != 1 {
			t.Fatalf("总超时不得重放上游，调用次数=%d", cu.ctxCalls.Load())
		}
		if logs := st.Logs(5); len(logs) != 1 || logs[0].Status != http.StatusGatewayTimeout {
			t.Fatalf("超时 StatRow 应为 504: %+v", logs)
		}
	})

	t.Run("client_cancellation_never_replays_or_writes_body", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		base := &udbBaseUpstream{}
		cu := &udbCtxUpstream{udbBaseUpstream: base}
		cu.ctxFn = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			close(started)
			<-ctx.Done()
			return nil, 0, nil, ctx.Err()
		}
		rtWB := newUDBRuntime(provider.WorkBuddy, "uid-cwb", []provider.ModelInfo{{ID: "deepseek-v4.1-flash"}}, base)
		rtWB.Upstream = cu
		upTC := &udbBaseUpstream{}
		rtTC := newUDBRuntime(provider.TraeCode, "uid-ctc", []provider.ModelInfo{{ID: "DeepSeek-V4.1-Flash"}}, upTC)
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC}, 3)
		h.stats = st

		body, _ := json.Marshal(udbChatPayload("deepseek-v4.1-flash", true))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer udb-key")
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(rec, req)
		}()
		<-started
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("客户端取消后 handler 未及时退出")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("客户端主动取消且未提交响应时不应再写响应体，got=%q", rec.Body.String())
		}
		if cu.ctxCalls.Load() != 1 || upTC.calls() != 0 {
			t.Fatalf("客户端取消绝不换号重放: WB=%d TC=%d", cu.ctxCalls.Load(), upTC.calls())
		}
		if logs := st.Logs(5); len(logs) != 1 || logs[0].Status < 400 {
			t.Fatalf("客户端取消必须记为非成功状态: %+v", logs)
		}
	})

	t.Run("legacy_chatStream_mock_still_works", func(t *testing.T) {
		up := &udbBaseUpstream{} // 仅实现 ChatStream，不实现 ChatStreamContext
		rt := newUDBRuntime(provider.WorkBuddy, "uid-legacy", []provider.ModelInfo{{ID: "deepseek-v4.1-flash"}}, up)
		h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rt}, 1)
		rec := callUDB(t, h, udbChatPayload("workbuddy/deepseek-v4.1-flash", false))
		if rec.Code != http.StatusOK || up.calls() != 1 {
			t.Fatalf("旧 ChatStream 兼容路径异常: code=%d calls=%d body=%s", rec.Code, up.calls(), rec.Body.String())
		}
	})
}

// ---------------------------------------------------------------------------
// 4. HTTP 错误/流计入尝试与统计；无 usage 的真实成功请求也计 AddUsage，且不因重试重复计数
// ---------------------------------------------------------------------------

func TestUDBUsageAndAttemptAccountingMatchesProjectSemantics(t *testing.T) {
	st, err := statsEngine.New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ld, err := ledger.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ld.Close()

	m := provider.ModelInfo{ID: "deepseek-v4.1-flash"}
	upWB := &udbBaseUpstream{
		chatFn: func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return nil, http.StatusServiceUnavailable, []byte(`{"error":"wb down SECRET"}`), nil
		},
	}
	upTC := &udbBaseUpstream{
		aggFn: func(r io.Reader, model string) (map[string]any, error) {
			_, _ = io.Copy(io.Discard, r)
			// 真实成功但没有 usage 字段：仍须按原项目口径计 1 次请求、0 token。
			return map[string]any{
				"object": "chat.completion", "model": model,
				"choices": []any{map[string]any{
					"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok-no-usage"},
				}},
			}, nil
		},
	}
	rtWB := newUDBRuntime(provider.WorkBuddy, "uid-acc-wb", []provider.ModelInfo{m}, upWB)
	rtTC := newUDBRuntime(provider.TraeCode, "uid-acc-tc", []provider.ModelInfo{{ID: "DeepSeek-V4.1-Flash"}}, upTC)
	h := newUDBHandler(t, map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC}, 3)
	h.stats = st
	h.ledger = ld

	// 第 1 次：WB HTTP 503 → 换 TC 非流成功（无 usage）。
	rec := callUDB(t, h, udbChatPayload("deepseek-v4.1-flash", false))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok-no-usage") {
		t.Fatalf("非流故障切换成功预期 200: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if snap := st.Snapshot(time.Now()); snap.Reqs != 1 || snap.Tokens != 0 {
		t.Fatalf("非流无 usage 的真实成功请求必须计 AddUsage(Reqs+1, Tokens+0)，got Reqs=%d Tokens=%d", snap.Reqs, snap.Tokens)
	}
	routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 10})
	if len(routes) != 1 || !routes[0].Success || len(routes[0].Attempts) != 2 {
		t.Fatalf("路由日志应含 1 条成功逻辑请求与 2 次尝试（首败后成）: %+v", routes)
	}
	if routes[0].Attempts[0].Status != http.StatusServiceUnavailable || routes[0].Attempts[1].Status != http.StatusOK {
		t.Fatalf("两次尝试状态记录不符: %+v", routes[0].Attempts)
	}
	if logs := st.Logs(10); len(logs) != 1 || logs[0].Status != http.StatusOK {
		t.Fatalf("逻辑请求日志每客户端请求只应一行且为 200: %+v", logs)
	}

	// 第 2 次：WB 直接成功（无 usage 的流式收尾），验证流成功无 usage 同样计 AddUsage。
	rtWB.Pool = newUDBRuntime(provider.WorkBuddy, "uid-acc-wb2", nil, &udbBaseUpstream{}).Pool
	upWB2 := &udbBaseUpstream{
		chatFn: func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return io.NopCloser(strings.NewReader("data: ok\n\n")), http.StatusOK, nil, nil
		},
		streamFn: func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
			_, _ = io.Copy(io.Discard, r)
			_, _ = io.WriteString(w, fmt.Sprintf("data: {\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"stream-ok\"}}]}\n\ndata: [DONE]\n\n", model))
			return nil, nil // 无 usage
		},
	}
	rtWB.Upstream = upWB2
	h.cfg.Runtimes[provider.WorkBuddy].StaticModels = []provider.ModelInfo{m}
	rec2 := callUDB(t, h, udbChatPayload("workbuddy/deepseek-v4.1-flash", true))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "stream-ok") {
		t.Fatalf("流式成功预期 200: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if snap := st.Snapshot(time.Now()); snap.Reqs != 2 || snap.Tokens != 0 {
		t.Fatalf("流式无 usage 的成功请求也应计 AddUsage，got Reqs=%d Tokens=%d want Reqs=2", snap.Reqs, snap.Tokens)
	}

	// 第 3 次：不可重试 400 失败，不应计入 AddUsage。
	upErr := &udbBaseUpstream{}
	rtErr := newUDBRuntime(provider.QoderCN, "uid-acc-err", []provider.ModelInfo{{ID: "err-model"}}, upErr)
	upErr.chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
		return nil, http.StatusBadRequest, []byte(`{"error":"bad request"}`), nil
	}
	h.cfg.Runtimes[provider.QoderCN] = rtErr
	rec3 := callUDB(t, h, udbChatPayload("qodercn/err-model", false))
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("固定 400 预期原样失败，got %d", rec3.Code)
	}
	if snap := st.Snapshot(time.Now()); snap.Reqs != 2 {
		t.Fatalf("失败请求不得增加 AddUsage 请求计数: Reqs=%d want 2", snap.Reqs)
	}
}
