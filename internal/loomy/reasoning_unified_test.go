package loomy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"workbuddy-api/internal/auth"
)

func TestFetchModelsMapsReasoningEfforts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != EpModels {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"data":[
			{"id":"loomy-effort-a","name":"Effort A","context_length":128000,"max_output_tokens":8192,
			 "reasoning_efforts":["low","medium","high","max"],"default_reasoning_effort":"medium",
			 "capabilities":{"reasoning":true}},
			{"id":"loomy-effort-b","name":"Effort B",
			 "reasoning_efforts":["none","high"],"default_reasoning_effort":"none"},
			{"id":"loomy-undeclared","name":"Undeclared","capabilities":{"reasoning":true}},
			{"id":"loomy-empty","name":"Empty","reasoning_efforts":[],"default_reasoning_effort":""}
		]}`)
	}))
	defer srv.Close()

	c := New()
	c.Base = srv.URL
	models, err := c.FetchModels(&auth.Auth{AccessToken: "dummy"})
	if err != nil {
		t.Fatalf("FetchModels: %v", err)
	}
	if len(models) != 4 {
		t.Fatalf("models len = %d, want 4", len(models))
	}
	if got := models[0]; !slices.Equal(got.ReasoningEfforts, []string{"low", "medium", "high", "max"}) ||
		got.DefaultReasoningEffort != "medium" {
		t.Fatalf("model[0] 档位映射错误: %+v", got)
	}
	if got := models[1]; !slices.Equal(got.ReasoningEfforts, []string{"none", "high"}) ||
		got.DefaultReasoningEffort != "none" {
		t.Fatalf("model[1] 档位映射错误: %+v", got)
	}
	for _, i := range []int{2, 3} {
		if got := models[i]; len(got.ReasoningEfforts) != 0 || got.DefaultReasoningEffort != "" {
			t.Fatalf("未声明档位的模型不得伪造能力: %+v", got)
		}
	}
}

func TestLoomyChatStreamUnifiedVsLegacyEffort(t *testing.T) {
	var mu sync.Mutex
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case EpModels:
			_, _ = io.WriteString(w, `{"data":[
				{"id":"loomy-dyn-only","name":"Dyn Only",
				 "reasoning_efforts":["low","max"],"default_reasoning_effort":"low",
				 "capabilities":{"reasoning":true}}
			]}`)
		case EpChat:
			raw, _ := io.ReadAll(r.Body)
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Errorf("请求体非 JSON: %v", err)
			}
			mu.Lock()
			sent = append(sent, obj)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New()
	c.Base = srv.URL
	c.StreamHTTP = srv.Client()
	c.HTTP = srv.Client()
	a := &auth.Auth{AccessToken: "dummy"}
	if _, err := c.FetchModels(a); err != nil {
		t.Fatalf("FetchModels: %v", err)
	}

	chat := func(unified bool, body string) map[string]any {
		t.Helper()
		mu.Lock()
		before := len(sent)
		mu.Unlock()

		var rc io.ReadCloser
		var status int
		var err error
		if unified {
			rc, status, _, err = c.ChatStreamContext(context.Background(), a, []byte(body))
		} else {
			rc, status, _, err = c.ChatStream(a, []byte(body))
		}
		if err != nil || status != http.StatusOK {
			t.Fatalf("chat status=%d err=%v", status, err)
		}
		if rc != nil {
			_ = rc.Close()
		}

		mu.Lock()
		defer mu.Unlock()
		if len(sent) != before+1 {
			t.Fatalf("期望 1 次上游请求，实际新增 %d 次", len(sent)-before)
		}
		return sent[len(sent)-1]
	}

	// 统一入口：server 已按动态目录选出的 max / xhigh 不被静态 ladder 二次降级。
	for _, effort := range []string{"max", "xhigh", "minimal"} {
		m := chat(true, `{"model":"loomy-dyn-only","reasoning_effort":"`+effort+`","messages":[]}`)
		if m["reasoning_effort"] != effort || m["enable_thinking"] != true {
			t.Fatalf("ChatStreamContext effort=%q 被改写: %v", effort, m)
		}
		if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != true {
			t.Fatalf("ChatStreamContext enable_thinking kwargs 缺失: %v", m["chat_template_kwargs"])
		}
	}

	// 开关语义：none 关闭思考；未表达档位不补三件套；已有 kwargs 不覆盖。
	m := chat(true, `{"model":"loomy-dyn-only","reasoning_effort":"none","messages":[]}`)
	if m["reasoning_effort"] != "none" || m["enable_thinking"] != false {
		t.Fatalf("none 应关闭思考: %v", m)
	}
	if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != false {
		t.Fatalf("none 的 chat_template_kwargs 不对: %v", m["chat_template_kwargs"])
	}
	for _, effort := range []string{"off", "OFF", "Off", " oFf "} {
		m := chat(true, `{"model":"loomy-dyn-only","reasoning_effort":"`+effort+`","messages":[]}`)
		if m["reasoning_effort"] != "none" || m["enable_thinking"] != false {
			t.Fatalf("统一入口 %q 应规范为 none 并关闭思考: %v", effort, m)
		}
		if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != false {
			t.Fatalf("统一入口 %q 的 chat_template_kwargs 未关闭思考: %v", effort, m["chat_template_kwargs"])
		}
	}
	m = chat(true, `{"model":"loomy-dyn-only","messages":[]}`)
	if _, ok := m["reasoning_effort"]; ok {
		t.Fatalf("未表达档位不应补 reasoning_effort: %v", m)
	}
	if _, ok := m["enable_thinking"]; ok {
		t.Fatalf("未表达档位不应补 enable_thinking: %v", m)
	}
	m = chat(true, `{"model":"loomy-dyn-only","reasoning_effort":"max","chat_template_kwargs":{"custom":1},"messages":[]}`)
	if ctk, _ := m["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["custom"] != float64(1) {
		t.Fatalf("已有 chat_template_kwargs 不应被覆盖: %v", m["chat_template_kwargs"])
	}

	// 旧入口 ChatStream：即使拉过动态目录，仍保持原静态 clamp 行为。
	m = chat(false, `{"model":"loomy-dyn-only","reasoning_effort":"max","messages":[]}`)
	if m["reasoning_effort"] != "xhigh" || m["enable_thinking"] != true {
		t.Fatalf("旧入口 max 应 clamp 到 xhigh: %v", m)
	}
	m = chat(false, `{"model":"spark-x","reasoning_effort":"minimal","messages":[]}`)
	if m["reasoning_effort"] != "none" || m["enable_thinking"] != false {
		t.Fatalf("旧入口 minimal 应 clamp 到 none: %v", m)
	}
}
