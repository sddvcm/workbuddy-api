package traework

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
)

func decodeV5RequestBody(t *testing.T, r *http.Request, rawBody []byte) map[string]any {
	t.Helper()
	pin := r.Header.Get("x-request-pin")
	at := r.Header.Get("x-requested-at")
	if pin == "" || at == "" {
		t.Fatalf("missing x-request-pin or x-requested-at")
	}
	plain, err := openV5(string(rawBody), pin, at)
	if err != nil {
		t.Fatalf("openV5 failed: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(plain, &m); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	return m
}

func TestSealV5RoundTrip(t *testing.T) {
	src := []byte(`{"hello":"world","n":123}`)
	body, pin, at, err := sealV5(src)
	if err != nil {
		t.Fatal(err)
	}
	got, err := openV5(body, pin, at)
	if err != nil || string(got) != string(src) {
		t.Fatalf("roundtrip mismatch: %s err=%v", string(got), err)
	}
	// AAD（时间戳）不匹配时必须解密失败
	if _, err := openV5(body, pin, "1"); err == nil {
		t.Fatal("openV5 should reject mismatched AAD")
	}
}

func TestMergeV5PiecesConcatenatedObjects(t *testing.T) {
	got := mergeV5Pieces([]string{`{"toolName":"get_weather"}`, `{"params":{"city":"Beijing"}}`})
	if got["toolName"] != "get_weather" {
		t.Fatalf("toolName wrong: %+v", got)
	}
	params, _ := got["params"].(map[string]any)
	if params["city"] != "Beijing" {
		t.Fatalf("params.city lost: %+v", got)
	}
}

func TestV5MultiRoundToolBridgeAndAggregate(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		raw, _ := io.ReadAll(r.Body)
		plain := decodeV5RequestBody(t, r, raw)
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		write := func(ev, data string) {
			fmt.Fprintf(w, "event:%s\ndata:%s\n\n", ev, data)
			if fl != nil {
				fl.Flush()
			}
		}
		switch n {
		case 1:
			// 首轮：只调内部 ToolSearch（不泄露给客户端）
			um := plain["input"].(map[string]any)["user_message"].(map[string]any)["messages"].([]any)
			if len(um) == 0 {
				t.Error("round1 missing user_message")
			}
			write("context_config", `{"context_id":"ctx-1"}`)
			write("history", `{"history":{"history_id":"h1"}}`)
			write("tool_call_delta", `{"tool_call_id":"ts-1","tool_name":"ToolSearch","arguments_delta":"{\"tool_names\":[\"get_weather\"]}"}`)
			write("token_usage", `{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}`)
			write("request_completion", `{"status":"completed","finish_reason":"tool_calls"}`)
		case 2:
			// 第二轮：桥接代码必须已把 tool_results 发给上游
			in := plain["input"].(map[string]any)
			if _, ok := in["tool_results"]; !ok {
				t.Errorf("round2 missing tool_results input: %+v", in)
			}
			if plain["context_id"] != "ctx-1" {
				t.Errorf("round2 context_id = %v", plain["context_id"])
			}
			write("context_config", `{"context_id":"ctx-1"}`)
			write("tool_call_delta", `{"tool_call_id":"defer-1","tool_name":"DeferExecuteTool","arguments_delta":"{\"toolName\":\"get_weather\"}"}`)
			write("tool_call_delta", `{"tool_call_id":"defer-1","arguments_delta":"{\"params\":{\"city\":\"Beijing\"}}"}`)
			write("token_usage", `{"prompt_tokens":120,"completion_tokens":8,"total_tokens":128}`)
			write("request_completion", `{"status":"completed","finish_reason":"tool_calls"}`)
		default:
			t.Errorf("unexpected extra round %d", n)
		}
	}))
	defer srv.Close()

	c := NewTraeCode()
	c.V5Base = srv.URL
	c.HTTP = srv.Client()
	c.StreamHTTP = srv.Client()

	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"system","content":"Be concise."},{"role":"user","content":"Check weather"}],"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`)
	rc, st, rb, err := c.ChatStreamContext(t.Context(), &auth.Auth{UID: "u1"}, body)
	if err != nil || rc == nil {
		t.Fatalf("ChatStream failed status=%d err=%v rb=%s", st, err, string(rb))
	}
	defer rc.Close()
	agg, err := c.Aggregate(rc, "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("Aggregate err: %v", err)
	}
	choices := agg["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	bm, _ := json.Marshal(msg)
	var normalized map[string]any
	_ = json.Unmarshal(bm, &normalized)
	msg = normalized
	tcs, _ := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 client tool_call, got %+v", msg)
	}
	fn := tcs[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "get_weather" || !strings.Contains(fn["arguments"].(string), "Beijing") {
		t.Fatalf("unexpected tool call: %+v", fn)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("expected 2 upstream rounds, got %d", calls)
	}
}

func TestV5TextStreamConversion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		plain := decodeV5RequestBody(t, r, raw)
		agent := plain["run_context"].(map[string]any)["agent"].(map[string]any)
		if agent["config_name"] != "deepseek-v4.1-flash" {
			t.Errorf("config_name = %v", agent["config_name"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event:reasoning_delta\ndata:{\"delta\":\"think \"}\n\n")
		fmt.Fprint(w, "event:output_text_delta\ndata:{\"delta\":\"OK\"}\n\n")
		fmt.Fprint(w, "event:token_usage\ndata:{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}\n\n")
		fmt.Fprint(w, "event:request_completion\ndata:{\"status\":\"completed\",\"finish_reason\":\"stop\"}\n\n")
	}))
	defer srv.Close()

	c := New()
	c.V5Base = srv.URL
	c.StreamHTTP = srv.Client()
	a := &auth.Auth{UID: "u1", DeviceID: "d1"}
	a.AccessToken = "jwt"
	start := time.Now()
	rc, st, rb, err := c.ChatStreamContext(t.Context(), a, []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || rc == nil {
		t.Fatalf("failed st=%d err=%v body=%s", st, err, string(rb))
	}
	defer rc.Close()
	agg, err := AggregateWithModel(rc, "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("Aggregate err: %v", err)
	}
	msg := agg["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "OK" || msg["reasoning_content"] != "think " {
		t.Fatalf("unexpected aggregated message: %+v", msg)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("unexpected slow stream")
	}
}
