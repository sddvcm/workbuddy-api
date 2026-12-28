package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/server"
)

type gatewayUnifiedMockUpstream struct {
	provider.Upstream
	kind       provider.Kind
	models     []provider.ModelInfo
	chatFn     func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error)
	streamFn   func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error)
	aggFn      func(r io.Reader, model string) (map[string]any, error)
	fetchCalls atomic.Int32
}

func (u *gatewayUnifiedMockUpstream) FetchModels(a *auth.Auth) ([]provider.ModelInfo, error) {
	u.fetchCalls.Add(1)
	return u.models, nil
}
func (u *gatewayUnifiedMockUpstream) Classify(code int, body string) provider.ErrKind {
	if code == 429 {
		return provider.ErrSoftRate
	}
	if code >= 500 {
		return provider.ErrServer
	}
	if code >= 400 {
		return provider.ErrBadParams
	}
	return provider.ErrNone
}
func (u *gatewayUnifiedMockUpstream) ChatStream(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	if u.chatFn != nil {
		return u.chatFn(a, body)
	}
	return io.NopCloser(strings.NewReader(`data: [DONE]` + "\n\n")), 200, nil, nil
}
func (u *gatewayUnifiedMockUpstream) Aggregate(r io.Reader, model string) (map[string]any, error) {
	if u.aggFn != nil {
		return u.aggFn(r, model)
	}
	return map[string]any{
		"id": "chatcmpl-ok", "object": "chat.completion", "model": model,
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
	}, nil
}
func (u *gatewayUnifiedMockUpstream) Stream(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
	if u.streamFn != nil {
		return u.streamFn(w, r, model)
	}
	_, _ = io.WriteString(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"ok"}}]}`+"\n\n"+`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	return map[string]any{"prompt_tokens": float64(2), "completion_tokens": float64(1)}, nil
}

func newGatewayUnifiedPair(t *testing.T) (*server.Handler, *Gateway, map[provider.Kind]*gatewayUnifiedMockUpstream) {
	t.Helper()
	runtimes := map[provider.Kind]*server.Runtime{}
	ups := map[provider.Kind]*gatewayUnifiedMockUpstream{}
	for _, spec := range []struct {
		kind provider.Kind
		id   string
	}{{provider.WorkBuddy, "deepseek-v4.1-flash"}, {provider.TraeCode, "DeepSeek-V4.1-Flash"}} {
		p := pool.New("")
		p.Add(&auth.Auth{Kind: spec.kind.String(), UID: "gw-uid-" + spec.kind.String(), AccessToken: "tok", ExpiresAt: 4102444800})
		up := &gatewayUnifiedMockUpstream{kind: spec.kind, models: []provider.ModelInfo{{ID: spec.id, ContextWindow: 131072, MaxTokens: 8192}}}
		runtimes[spec.kind] = &server.Runtime{Kind: spec.kind, Pool: p, Upstream: up, StaticModels: up.models}
		ups[spec.kind] = up
	}
	inner := server.NewHandler(server.Config{
		Runtimes: runtimes, APIKey: "gw-key", UnifiedModels: true,
		MaxRotate: 2, SoftCooldown: time.Second, HardCooldown: time.Minute, ErrThreshold: 3, ErrCooldown: time.Second,
	})
	gw := New(Config{
		Inner: inner, APIKey: "gw-key",
		Router: Router{Default: "workbuddy", Map: map[string]string{"deepseek-v4.1-flash": "traecode/DeepSeek-V4.1-Flash"}, Channels: []string{"workbuddy", "traecode"}},
	})
	return inner, gw, ups
}

func TestGatewayUnifiedRequestIDAndFailureShapes(t *testing.T) {
	t.Run("responses_nonstream_400_has_request_id", func(t *testing.T) {
		inner, gw, ups := newGatewayUnifiedPair(t)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", inner)

		ups[provider.WorkBuddy].chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return nil, 400, []byte(`{"error":{"message":"raw secret error"}}`), nil
		}
		ups[provider.TraeCode].chatFn = ups[provider.WorkBuddy].chatFn
		body := `{"model":"deepseek-v4.1-flash","input":"hello"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-key")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 400 || rec.Header().Get("X-Request-ID") == "" {
			t.Fatalf("Responses 400 应带 HTTP X-Request-ID: code=%d hdr=%v", rec.Code, rec.Header())
		}
		rid := rec.Header().Get("X-Request-ID")
		if !strings.Contains(rec.Body.String(), rid) || strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("Responses 错误体应含同一 request_id 且脱敏: %s", rec.Body.String())
		}
	})

	t.Run("messages_nonstream_503_has_anthropic_request_id", func(t *testing.T) {
		inner, gw, ups := newGatewayUnifiedPair(t)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", inner)

		ups[provider.WorkBuddy].chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return nil, 503, []byte(`{"error":"secret internal 503"}`), nil
		}
		ups[provider.TraeCode].chatFn = ups[provider.WorkBuddy].chatFn
		body := `{"model":"deepseek-v4.1-flash","max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", "gw-key")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		rid := rec.Header().Get("X-Request-ID")
		if rec.Code != 503 || rid == "" || !strings.Contains(rec.Body.String(), rid) || strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("Messages 503 错误应脱敏并携带 request_id: code=%d hdr=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
		}
		var parsed struct {
			Type  string `json:"type"`
			Error struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || parsed.Type != "error" || parsed.Error.RequestID != rid {
			t.Fatalf("Anthropic 错误 JSON request_id 校验失败: err=%v parsed=%+v", err, parsed)
		}
	})

	t.Run("responses_committed_error_maps_to_response_failed_not_done", func(t *testing.T) {
		inner, gw, ups := newGatewayUnifiedPair(t)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", inner)

		for _, u := range ups {
			u.streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n"+`data: {"error":{"message":"secret stream err"}}`+"\n\ndata: [DONE]\n\n")
				return nil, nil
			}
		}
		body := `{"model":"deepseek-v4.1-flash","input":"hello","stream":true}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-key")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		out := rec.Body.String()
		if !strings.Contains(out, `"status":"failed"`) || !strings.Contains(out, `"type":"response.failed"`) || strings.Contains(out, `"type":"response.completed"`) || strings.Contains(out, "[DONE]") {
			t.Fatalf("已提交失败流必须映射 response.failed 且不补 completed/[DONE]:\n%s", out)
		}
		rid := rec.Header().Get("X-Request-ID")
		if rid == "" || !strings.Contains(out, rid) || strings.Contains(out, "secret") {
			t.Fatalf("Responses 失败流应携带脱敏 request_id: rid=%s body=%s", rid, out)
		}
	})

	t.Run("messages_committed_error_maps_to_error_event_not_message_stop", func(t *testing.T) {
		inner, gw, ups := newGatewayUnifiedPair(t)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", inner)
		for _, u := range ups {
			u.streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n"+`data: {"error":{"message":"secret stream err"}}`+"\n\ndata: [DONE]\n\n")
				return nil, nil
			}
		}
		body := `{"model":"deepseek-v4.1-flash","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hello"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", "gw-key")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		out := rec.Body.String()
		if !strings.Contains(out, `"type":"error"`) || strings.Contains(out, `"type":"message_stop"`) || strings.Contains(out, "secret") {
			t.Fatalf("Anthropic 失败流必须发 error 事件且不发 message_stop:\n%s", out)
		}
		rid := rec.Header().Get("X-Request-ID")
		if rid == "" || !strings.Contains(out, rid) {
			t.Fatalf("Anthropic 流内 error 事件应携带 request_id: %s", out)
		}
	})
}

func TestGatewayUnifiedUnknownBareModelNeverFallsBackToDefaultChannel(t *testing.T) {
	inner, gw, _ := newGatewayUnifiedPair(t)
	mux := http.NewServeMux()
	gw.Routes(mux)
	mux.Handle("/", inner)

	gw.SetCompat("workbuddy", 0, nil, []string{"workbuddy", "traecode"})
	body := `{"model":"definitely-unknown-bare-model-xyz","input":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code < 400 {
		t.Fatalf("统一模式下未命中目录的裸模型名不得通过 default_channel 投递: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayUnifiedSnapshotSurvivesMidRequestToggle(t *testing.T) {
	inner, gw, ups := newGatewayUnifiedPair(t)
	mux := http.NewServeMux()
	gw.Routes(mux)
	mux.Handle("/", inner)

	ups[provider.WorkBuddy].aggFn = func(r io.Reader, model string) (map[string]any, error) {
		// 模拟请求处理中途开关被切到 false，内层仍应按入口快照走统一调度。
		inner.SetUnifiedModels(false)
		if model != "deepseek-v4.1-flash" {
			t.Errorf("统一快照下响应模型名应为公开版本名，实际 %q", model)
		}
		return map[string]any{
			"id": "chatcmpl-snap", "object": "chat.completion", "model": model,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "snap"}}},
		}, nil
	}
	gw.SetCompat("workbuddy", 0, nil, []string{"workbuddy", "traecode"})
	body := `{"model":"deepseek-v4.1-flash","input":"hi"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"model":"deepseek-v4.1-flash"`) {
		t.Fatalf("中途关闭开关不应破坏在途请求的统一快照与模型名回填: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
