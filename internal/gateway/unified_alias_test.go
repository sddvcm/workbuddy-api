package gateway

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/server"
)

type aliasTestUpstream struct {
	provider.Upstream
	mu    sync.Mutex
	model []string
}

func (u *aliasTestUpstream) FetchModels(*auth.Auth) ([]provider.ModelInfo, error) {
	return nil, nil
}

func (u *aliasTestUpstream) Classify(int, string) provider.ErrKind {
	return provider.ErrBadParams
}

func (u *aliasTestUpstream) ChatStream(_ *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	var req struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &req)
	u.mu.Lock()
	u.model = append(u.model, req.Model)
	u.mu.Unlock()
	return io.NopCloser(strings.NewReader(
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n" +
			`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n",
	)), http.StatusOK, nil, nil
}

func (u *aliasTestUpstream) Aggregate(_ io.Reader, model string) (map[string]any, error) {
	return map[string]any{
		"id": "chatcmpl-alias", "object": "chat.completion", "model": model,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "ok"},
		}},
	}, nil
}

func (u *aliasTestUpstream) Stream(w http.ResponseWriter, _ io.Reader, model string) (map[string]any, error) {
	_, _ = io.WriteString(w,
		`data: {"id":"c1","model":"`+model+`","choices":[{"index":0,"delta":{"content":"ok"}}]}`+"\n\n"+
			`data: {"id":"c1","model":"`+model+`","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
			"data: [DONE]\n\n")
	return map[string]any{"prompt_tokens": float64(1), "completion_tokens": float64(1)}, nil
}

func (u *aliasTestUpstream) lastModel() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.model) == 0 {
		return ""
	}
	return u.model[len(u.model)-1]
}

func newAliasTestGateway(t *testing.T, router Router) (*Gateway, map[provider.Kind]*aliasTestUpstream) {
	t.Helper()
	runtimes := map[provider.Kind]*server.Runtime{}
	ups := map[provider.Kind]*aliasTestUpstream{}
	for _, spec := range []struct {
		kind   provider.Kind
		models []string
	}{
		{provider.WorkBuddy, []string{"deepseek-v4-pro", "basic/model"}},
		{provider.TraeCode, []string{"deepseek-v4-pro"}},
	} {
		p := pool.New("")
		p.Add(&auth.Auth{
			Kind: spec.kind.String(), UID: "alias-" + spec.kind.String(),
			AccessToken: "tok", ExpiresAt: 4102444800,
		})
		up := &aliasTestUpstream{}
		infos := make([]provider.ModelInfo, 0, len(spec.models))
		for _, id := range spec.models {
			infos = append(infos, provider.ModelInfo{ID: id, ContextWindow: 131072, MaxTokens: 8192})
		}
		runtimes[spec.kind] = &server.Runtime{Kind: spec.kind, Pool: p, Upstream: up, StaticModels: infos}
		ups[spec.kind] = up
	}
	inner := server.NewHandler(server.Config{
		Runtimes: runtimes, APIKey: "alias-key", UnifiedModels: true,
		MaxRotate: 1, SoftCooldown: time.Second, HardCooldown: time.Minute, ErrThreshold: 3, ErrCooldown: time.Second,
	})
	gw := New(Config{Inner: inner, APIKey: "alias-key", Router: router})
	return gw, ups
}

func TestResolveUnifiedModelForSnapshotRules(t *testing.T) {
	_, gw, _ := newGatewayUnifiedPair(t)
	gw.SetCompat("workbuddy", 0, map[string]string{
		"qa-legacy":                 "workbuddy/deepseek-v4-pro",
		"deepseek-v4.1-flash":       "traecode/other-model",
		"alias-*":                   "workbuddy/deepseek-v4-pro",
		"alias-special-*":           "traecode/special",
		"alias-special-exact":       "workbuddy/pinned-exact",
		"workbuddy/deepseek-v4-pro": "traecode/must-not-override-prefix",
		"bad-target":                "nosuchchannel/secret-target",
	}, []string{"workbuddy", "traecode"})

	gw.withRouter(func(rt *Router) {
		beforeDefault := rt.Default
		beforeMap := maps.Clone(rt.Map)
		defer func() {
			if rt.Default != beforeDefault || !maps.Equal(rt.Map, beforeMap) {
				t.Fatal("resolveUnifiedModelForSnapshot 不得修改共享 Router")
			}
		}()

		cases := []struct {
			name  string
			model string
			want  string
		}{
			{"legacy_map_alias", "qa-legacy", "workbuddy/deepseek-v4-pro"},
			{"legacy_map_alias_with_suffix", "qa-legacy (0.11x)", "workbuddy/deepseek-v4-pro (0.11x)"},
			{"known_channel_pinned_over_map", "workbuddy/deepseek-v4-pro", "workbuddy/deepseek-v4-pro"},
			{"known_channel_with_suffix", "traecode/DeepSeek-V4.1-Flash (0.5x)", "traecode/DeepSeek-V4.1-Flash (0.50x)"},
			{"catalog_version_beats_exact_map", "deepseek-v4.1-flash", "deepseek-v4.1-flash"},
			{"catalog_version_case_insensitive", "DeepSeek-V4.1-Flash", "DeepSeek-V4.1-Flash"},
			{"exact_map_beats_wildcard", "alias-special-exact", "workbuddy/pinned-exact"},
			{"longest_wildcard_match", "alias-special-extra", "traecode/special"},
			{"general_wildcard_match", "alias-other", "workbuddy/deepseek-v4-pro"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				got, ok := gw.resolveUnifiedModelForSnapshot(rec, tc.model, false, true)
				if !ok || got != tc.want || rec.Body.Len() != 0 {
					t.Fatalf("resolve(%q) = (%q, %v), body=%s; want (%q, true)", tc.model, got, ok, rec.Body.String(), tc.want)
				}
			})
		}

		for _, model := range []string{
			"qa-unmapped-unknown",
			"deepseek-v4-pro (0.5x)", // 不在统一目录的裸版本带后缀也不误投
			"unknownchan/secret-model",
			"workbuddy/",
			"bad-target", // 映射到未知渠道
		} {
			for _, anthropicShape := range []bool{false, true} {
				rec := httptest.NewRecorder()
				got, ok := gw.resolveUnifiedModelForSnapshot(rec, model, anthropicShape, true)
				if ok || got != "" || rec.Code != http.StatusNotFound {
					t.Fatalf("unknown %q should be local 404, got (%q, %v, %d)", model, got, ok, rec.Code)
				}
				rid := rec.Header().Get("X-Request-ID")
				if rid == "" {
					t.Fatalf("404 missing X-Request-ID header: model=%q", model)
				}
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("404 body is not JSON: %v: %s", err, rec.Body.String())
				}
				errObj := body["error"].(map[string]any)
				if errObj["request_id"] != rid {
					t.Fatalf("error.request_id mismatch: header=%q body=%s", rid, rec.Body.String())
				}
				if anthropicShape && body["request_id"] != rid {
					t.Fatalf("top-level request_id mismatch: header=%q body=%s", rid, rec.Body.String())
				}
				for _, leak := range []string{model, "unknownchan", "bad-target", "nosuchchannel", "workbuddy", "traecode", "known channels", "channel"} {
					if strings.Contains(rec.Body.String(), leak) {
						t.Fatalf("404 leaks %q: %s", leak, rec.Body.String())
					}
				}
			}
		}
	})

	// 目录里真实存在带斜杠的公开版本 ID（如 basic/model，首段非 provider.Kind），
	// 统一目录优先于 model_map，且未命中前缀钉死分支。
	gw.unifiedSrc = stubUnifiedSource{ids: map[string]bool{"basic/model": true}}
	rec := httptest.NewRecorder()
	got, ok := gw.resolveUnifiedModelForSnapshot(rec, "basic/model", false, true)
	if !ok || got != "basic/model" {
		t.Fatalf("catalog ID with slash should win over model_map: got (%q, %v)", got, ok)
	}
	// 带已知渠道前缀的 workbuddy/basic/model 仍明确钉死渠道，不当裸目录 ID。
	rec = httptest.NewRecorder()
	got, ok = gw.resolveUnifiedModelForSnapshot(rec, "workbuddy/basic/model", false, true)
	if !ok || got != "workbuddy/basic/model" {
		t.Fatalf("known channel prefix should pin channel: got (%q, %v)", got, ok)
	}
}

type stubUnifiedSource struct {
	ids map[string]bool
}

func (s stubUnifiedSource) IsUnifiedModel(m string) bool { return s.ids[m] }

func (s stubUnifiedSource) IsUnifiedModelSnapshot(m string, enabled bool) bool {
	return enabled && s.ids[m]
}

func (s stubUnifiedSource) UnifiedModels() bool { return true }

func TestResolveUnifiedLegacyOffRestoresModelMapAndDefault(t *testing.T) {
	inner, gw, _ := newGatewayUnifiedPair(t)
	gw.SetCompat("traecode", 0, map[string]string{
		"qa-legacy":                 "workbuddy/deepseek-v4-pro",
		"deepseek-v4.1-flash":       "traecode/other-model",
		"workbuddy/deepseek-v4-pro": "workbuddy/deepseek-v4-pro",
	}, []string{"workbuddy", "traecode"})

	inner.SetUnifiedModels(false)
	cases := []struct{ model, want string }{
		{"deepseek-v4.1-flash", "traecode/other-model"},
		{"qa-legacy", "workbuddy/deepseek-v4-pro"},
		{"fallback-model", "traecode/fallback-model"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		got, ok := gw.resolveUnifiedModelForSnapshot(rec, tc.model, false, false)
		if !ok || got != tc.want {
			t.Fatalf("legacy off resolve(%q)=(%q,%v), want %q", tc.model, got, ok, tc.want)
		}
	}

	// 关闭开关时未知渠道仍走 resolveModelLegacy 原行为（400 + 原错误详情）。
	rec := httptest.NewRecorder()
	_, ok := gw.resolveUnifiedModelForSnapshot(rec, "unknownchan/model", false, false)
	if ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("legacy unknown channel should keep legacy 400, got ok=%v code=%d", ok, rec.Code)
	}

	// 重新开启后未知裸名立即恢复拒绝且不投默认渠道。
	inner.SetUnifiedModels(true)
	rec = httptest.NewRecorder()
	_, ok = gw.resolveUnifiedModelForSnapshot(rec, "fallback-model", false, true)
	if ok || rec.Code != http.StatusNotFound {
		t.Fatalf("re-enabled unified mode should reject unmapped bare model, got ok=%v code=%d", ok, rec.Code)
	}
}

func TestGatewayUnifiedAliasEndpointsStreamAndNonStream(t *testing.T) {
	router := Router{
		Default: "workbuddy",
		Map: map[string]string{
			"qa-legacy":                "workbuddy/deepseek-v4-pro",
			"qa-wild-*":                "traecode/DeepSeek-V4.1-Flash",
			"deepseek-v4.1-flash":      "traecode/DeepSeek-V4.1-Flash",
			"qa-colliding-legacy-only": "workbuddy/deepseek-v4-pro",
		},
		Channels: []string{"workbuddy", "traecode"},
	}

	for _, tc := range []struct {
		endpoint  string
		anthropic bool
	}{
		{"responses", false},
		{"messages", true},
	} {
		t.Run(tc.endpoint+"_alias_success", func(t *testing.T) {
			gw, ups := newAliasTestGateway(t, router)
			mux := http.NewServeMux()
			gw.Routes(mux)
			mux.Handle("/", gw.inner)

			for _, stream := range []bool{false, true} {
				var body string
				if tc.anthropic {
					body = `{"model":"qa-legacy","max_tokens":64,"stream":` + boolString(stream) + `,"messages":[{"role":"user","content":"hi"}]}`
				} else {
					body = `{"model":"qa-legacy","stream":` + boolString(stream) + `,"input":"hi"}`
				}
				rec := serveAliasRequest(mux, "/v1/"+tc.endpoint, tc.anthropic, body)
				if rec.Code != http.StatusOK {
					t.Fatalf("stream=%v legacy alias should succeed, got code=%d body=%s", stream, rec.Code, rec.Body.String())
				}
				// chatFn 记录内层收到的 model（上游实际调用形态）
				if got := ups[provider.WorkBuddy].lastModel(); got != "deepseek-v4-pro" {
					t.Fatalf("stream=%v workbuddy upstream got model %q, want deepseek-v4-pro", stream, got)
				}
				if ups[provider.TraeCode].lastModel() != "" {
					t.Fatalf("stream=%v request must not fall through to traecode", stream)
				}
			}
		})
	}

	t.Run("wildcard_map_still_works", func(t *testing.T) {
		gw, ups := newAliasTestGateway(t, router)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", gw.inner)
		rec := serveAliasRequest(mux, "/v1/responses", false, `{"model":"qa-wild-anything","input":"hi"}`)
		if rec.Code != http.StatusOK || ups[provider.TraeCode].lastModel() == "" {
			t.Fatalf("wildcard model_map failed: code=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("unified_catalog_name_beats_model_map_over_http", func(t *testing.T) {
		inner, gw, ups := newGatewayUnifiedPair(t)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", inner)
		gw.SetCompat("workbuddy", 0, map[string]string{
			"deepseek-v4.1-flash": "workbuddy/other-model",
		}, []string{"workbuddy", "traecode"})

		seen := make([]string, 0, 2)
		for _, u := range ups {
			u.aggFn = func(_ io.Reader, model string) (map[string]any, error) {
				seen = append(seen, model)
				return map[string]any{
					"id": "chatcmpl-cat", "object": "chat.completion", "model": model,
					"choices": []any{map[string]any{
						"index": 0, "finish_reason": "stop",
						"message": map[string]any{"role": "assistant", "content": "ok"},
					}},
				}, nil
			}
		}
		rec := serveAliasRequestWithKey(mux, "/v1/responses", false, `{"model":"deepseek-v4.1-flash","input":"hi"}`, "gw-key")
		if rec.Code != http.StatusOK {
			t.Fatalf("catalog version request failed: code=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(seen) == 0 {
			t.Fatal("no upstream called")
		}
		for _, m := range seen {
			if strings.ToLower(m) != "deepseek-v4.1-flash" {
				t.Fatalf("catalog version was hijacked by model_map, upstream got %q (all=%v)", m, seen)
			}
		}
	})

	t.Run("unknown_models_never_reach_default_and_are_sanitized", func(t *testing.T) {
		gw, ups := newAliasTestGateway(t, router)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", gw.inner)

		unknowns := []string{
			"completely-unknown-alias-xyz",
			"unknown-channel-secret/model-x",
			"workbuddy/",
		}
		for _, ep := range []struct {
			path      string
			anthropic bool
		}{{"/v1/responses", false}, {"/v1/messages", true}} {
			for _, model := range unknowns {
				for _, stream := range []bool{false, true} {
					var body string
					if ep.anthropic {
						body = `{"model":"` + model + `","max_tokens":64,"stream":` + boolString(stream) + `,"messages":[{"role":"user","content":"hi"}]}`
					} else {
						body = `{"model":"` + model + `","stream":` + boolString(stream) + `,"input":"hi"}`
					}
					rec := serveAliasRequestWithKey(mux, ep.path, ep.anthropic, body, "alias-key")
					rid := rec.Header().Get("X-Request-ID")
					if rec.Code != http.StatusNotFound || rid == "" {
						t.Fatalf("%s model=%q stream=%v: want 404 with X-Request-ID, got code=%d hdr=%v body=%s",
							ep.path, model, stream, rec.Code, rec.Header(), rec.Body.String())
					}
					if strings.Contains(rec.Body.String(), "text/event-stream") || strings.Contains(rec.Body.String(), "data:") {
						t.Fatalf("local rejection must be JSON not SSE: %s", rec.Body.String())
					}
					var parsed struct {
						RequestID string `json:"request_id"`
						Error     struct {
							RequestID string `json:"request_id"`
							Message   string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
						t.Fatalf("invalid JSON error body: %v", err)
					}
					if parsed.Error.RequestID != rid || (ep.anthropic && parsed.RequestID != rid) {
						t.Fatalf("request_id mismatch: header=%q body=%s", rid, rec.Body.String())
					}
					for _, leak := range []string{model, "unknown-channel-secret", "model-x", "completely-unknown-alias-xyz", "workbuddy", "traecode", "qa-legacy", "deepseek-v4-pro", "channels:"} {
						if strings.Contains(rec.Body.String(), leak) {
							t.Fatalf("error leaks %q: %s", leak, rec.Body.String())
						}
					}
				}
			}
		}
		if ups[provider.WorkBuddy].lastModel() != "" || ups[provider.TraeCode].lastModel() != "" {
			t.Fatalf("unknown model must never reach upstream: wb=%q tc=%q",
				ups[provider.WorkBuddy].lastModel(), ups[provider.TraeCode].lastModel())
		}
	})

	t.Run("toggle_off_restores_default_and_alias_over_http", func(t *testing.T) {
		gw, ups := newAliasTestGateway(t, router)
		mux := http.NewServeMux()
		gw.Routes(mux)
		mux.Handle("/", gw.inner)

		if src, ok := gw.unifiedSrc.(interface{ SetUnifiedModels(bool) }); ok {
			src.SetUnifiedModels(false)
		} else {
			t.Fatal("inner does not expose SetUnifiedModels")
		}
		rec := serveAliasRequestWithKey(mux, "/v1/responses", false, `{"model":"unmapped-fallback-model","input":"hi"}`, "alias-key")
		if rec.Code != http.StatusOK || ups[provider.WorkBuddy].lastModel() != "unmapped-fallback-model" {
			t.Fatalf("switch off should restore default_channel routing: code=%d body=%s", rec.Code, rec.Body.String())
		}

		if src, ok := gw.unifiedSrc.(interface{ SetUnifiedModels(bool) }); ok {
			src.SetUnifiedModels(true)
		}
		rec = serveAliasRequestWithKey(mux, "/v1/responses", false, `{"model":"unmapped-fallback-model","input":"hi"}`, "alias-key")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("switch on should reject unknown bare model again, got %d", rec.Code)
		}
	})
}

func serveAliasRequest(h http.Handler, path string, anthropic bool, body string) *httptest.ResponseRecorder {
	return serveAliasRequestWithKey(h, path, anthropic, body, "alias-key")
}

func serveAliasRequestWithKey(h http.Handler, path string, anthropic bool, body, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if anthropic {
		req.Header.Set("x-api-key", key)
	} else {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
