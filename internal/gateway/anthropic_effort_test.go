package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"workbuddy-api/internal/server"
)

func TestAnthropicToChatEffortModes(t *testing.T) {
	const baseMsgs = `"messages":[{"role":"user","content":"hi"}]`
	cases := []struct {
		name    string
		unified bool
		extra   string
		want    string // "" 表示不应有 reasoning_effort
	}{
		{"统一-显式output_config优先于medium兜底", true, `,"thinking":{"type":"enabled"},"output_config":{"effort":"max"}`, "max"},
		{"统一-显式顶层reasoning_effort", true, `,"thinking":{"type":"enabled"},"reasoning_effort":"high"`, "high"},
		{"统一-output_config优先于顶层", true, `,"thinking":{"type":"enabled"},"output_config":{"effort":"low"},"reasoning_effort":"high"`, "low"},
		{"统一-output_config空白回退顶层", true, `,"thinking":{"type":"enabled"},"output_config":{"effort":"  "},"reasoning_effort":"xhigh"`, "xhigh"},
		{"统一-无thinking但有显式档位", true, `,"output_config":{"effort":"minimal"}`, "minimal"},
		{"统一-thinking_disabled不开启", true, `,"thinking":{"type":"disabled"},"output_config":{"effort":"high"}`, ""},
		{"统一-thinking_disabled顶层档位也不开启", true, `,"thinking":{"type":"disabled"},"reasoning_effort":"low"`, ""},
		{"统一-无显式档位保留medium兜底", true, `,"thinking":{"type":"enabled"}`, "medium"},
		{"统一-无思考参数不开启", true, ``, ""},
		{"旧模式-enabled显式档位不改变原行为", false, `,"thinking":{"type":"enabled"},"output_config":{"effort":"high"}`, "medium"},
		{"旧模式-仅顶层档位保持原行为", false, `,"reasoning_effort":"high"`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var in map[string]any
			if err := json.Unmarshal([]byte(`{"model":"m",`+baseMsgs+tc.extra+`}`), &in); err != nil {
				t.Fatal(err)
			}
			out, err := anthropicToChatForMode(in, "workbuddy/m", 0, tc.unified)
			if err != nil {
				t.Fatalf("转换失败: %v", err)
			}
			got, has := out["reasoning_effort"]
			if tc.want == "" {
				if has {
					t.Fatalf("不应有 reasoning_effort，实际 %v", got)
				}
			} else if !has || got != tc.want {
				t.Fatalf("reasoning_effort = %v (has=%v), want %q", got, has, tc.want)
			}
		})
	}

	// 直接调用旧函数签名（unified=false）也必须保持原行为。
	in := map[string]any{
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
		"thinking":         map[string]any{"type": "enabled"},
		"output_config":    map[string]any{"effort": "max"},
		"reasoning_effort": "low",
	}
	legacy, err := anthropicToChat(in, "workbuddy/m", 0)
	if err != nil || legacy["reasoning_effort"] != "medium" {
		t.Fatalf("anthropicToChat 旧签名行为变了: %v, %v", legacy["reasoning_effort"], err)
	}
}

type effortUnifiedSource struct{ enabled bool }

func (s effortUnifiedSource) IsUnifiedModel(string) bool { return s.enabled }
func (s effortUnifiedSource) UnifiedModels() bool        { return s.enabled }

func TestAnthropicMessagesForwardsEffortBySnapshot(t *testing.T) {
	cases := []struct {
		name          string
		unified       bool
		extra         string
		wantEffort    string
		wantHasEffort bool
	}{
		{"统一-output_config透传到内层", true, `,"thinking":{"type":"enabled"},"output_config":{"effort":"max"}`, "max", true},
		{"统一-顶层透传到内层", true, `,"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"`, "xhigh", true},
		{"统一-disabled不透传", true, `,"thinking":{"type":"disabled"},"output_config":{"effort":"max"}`, "", false},
		{"旧模式-保留medium", false, `,"thinking":{"type":"enabled"},"output_config":{"effort":"max"}`, "medium", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			var gotSnapshot bool
			var gotHasSnapshot bool
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotSnapshot, gotHasSnapshot = server.UnifiedSnapshotFromContext(r.Context())
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &gotBody); err != nil {
					t.Errorf("内层收到非法 JSON: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			})
			g := New(Config{Inner: inner, APIKey: "secret", Router: Router{Default: "workbuddy", Channels: []string{"workbuddy"}}})
			g.SetUnifiedSource(effortUnifiedSource{enabled: tc.unified})

			req := httptest.NewRequest(http.MethodPost, "/v1/messages",
				strings.NewReader(`{"model":"workbuddy/m","max_tokens":128,"messages":[{"role":"user","content":"hi"}]`+tc.extra+`}`))
			req.Header.Set("x-api-key", "secret")
			rec := httptest.NewRecorder()
			g.handleAnthropicMessages(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if !gotHasSnapshot || gotSnapshot != tc.unified {
				t.Fatalf("内层 ctx unifiedSnapshot = %v (has=%v), want %v", gotSnapshot, gotHasSnapshot, tc.unified)
			}
			gotEffort, hasEffort := gotBody["reasoning_effort"].(string)
			if hasEffort != tc.wantHasEffort || (tc.wantHasEffort && gotEffort != tc.wantEffort) {
				t.Fatalf("内层 reasoning_effort = %q (has=%v), want %q (has=%v)",
					gotEffort, hasEffort, tc.wantEffort, tc.wantHasEffort)
			}
		})
	}
}
