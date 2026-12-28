package workbuddyai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/provider"
)

var _ provider.ContextChatStreamer = (*Client)(nil)

// TestChatStreamContextStrictlySingleAttempt Context 接口严格单次执行：
// 503（含 retry_policy.retry=false）与发送后断线均不重发，原样交外层统一路由决策。
func TestChatStreamContextStrictlySingleAttempt(t *testing.T) {
	t.Run("503_plain_single_attempt", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("plain 503 without directive"))
		}))
		defer srv.Close()
		c := NewWithBase(srv.URL)
		rc, status, body, err := c.ChatStreamContext(context.Background(), testAuth(), []byte(`{"model":"hy3","messages":[]}`))
		if rc != nil {
			rc.Close()
			t.Fatal("503 不应返回响应流")
		}
		if err != nil || status != http.StatusServiceUnavailable || !strings.Contains(string(body), "plain 503") {
			t.Fatalf("status=%d body=%q err=%v", status, body, err)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("503 单次契约失败: 服务端收到 %d 次请求, want 1", got)
		}
	})

	t.Run("503_retry_false_single_attempt", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"no"},"retry_policy":{"retry":false}}`))
		}))
		defer srv.Close()
		c := NewWithBase(srv.URL)
		for i := 0; i < 2; i++ {
			before := hits.Load()
			rc, status, body, err := c.ChatStreamContext(context.Background(), testAuth(), []byte(`{"model":"hy3","messages":[]}`))
			if rc != nil {
				rc.Close()
			}
			if err != nil || status != http.StatusServiceUnavailable || !strings.Contains(string(body), `"retry":false`) {
				t.Fatalf("status=%d body=%s err=%v", status, body, err)
			}
			if delta := hits.Load() - before; delta != 1 {
				t.Fatalf("第 %d 次调用产生了 %d 次 HTTP 请求, want 1", i+1, delta)
			}
		}
	})

	t.Run("disconnect_after_send_not_retried", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			// 读完请求体后直接掐断连接（不发任何响应头），模拟发送后断线。
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("httptest ResponseWriter 不支持 Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack failed: %v", err)
				return
			}
			_ = conn.Close()
		}))
		defer srv.Close()
		c := NewWithBase(srv.URL)
		rc, _, _, err := c.ChatStreamContext(context.Background(), testAuth(), []byte(`{"model":"hy3","messages":[]}`))
		if rc != nil {
			rc.Close()
			t.Fatal("断线不应返回响应流")
		}
		if err == nil {
			t.Fatal("发送后断线应返回传输层错误供外层处理，got nil")
		}
		// 等待可能的延迟重连（旧实现会在 backoff 后重发），确认绝无重发。
		time.Sleep(50 * time.Millisecond)
		if got := hits.Load(); got != 1 {
			t.Fatalf("发送后断线被内部重发: hits=%d, want 1 (err=%v)", got, err)
		}
	})
}

// TestChatStreamContextCancellation Context 取消（预先取消与在途取消）立即中断且仅一次请求。
func TestChatStreamContextCancellation(t *testing.T) {
	t.Run("already_canceled_zero_requests", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := NewWithBase(srv.URL)
		rc, _, _, err := c.ChatStreamContext(ctx, testAuth(), []byte(`{"model":"hy3","messages":[]}`))
		if rc != nil {
			rc.Close()
			t.Fatal("已取消 ctx 不应返回响应流")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("已取消 ctx 不应发起请求，got %d", got)
		}
	})

	t.Run("cancel_during_inflight_no_retry", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		defer srv.Close()
		c := NewWithBase(srv.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		rc, _, _, err := c.ChatStreamContext(ctx, testAuth(), []byte(`{"model":"hy3","messages":[]}`))
		if rc != nil {
			rc.Close()
			t.Fatal("超时取消不应返回响应流")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want context.DeadlineExceeded", err)
		}
		time.Sleep(50 * time.Millisecond)
		if got := hits.Load(); got != 1 {
			t.Fatalf("在途取消后发生了重发: hits=%d, want 1", got)
		}
	})
}

// TestLegacyChatStreamStillRetriesAfterContextChange 对照验证：同一进程内
// ChatStreamContext 不重试时，旧 ChatStream 仍按 retryMaxAttempts 与 backoff 恢复。
func TestLegacyChatStreamStillRetriesAfterContextChange(t *testing.T) {
	var h1 atomic.Int32
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h1.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, "503")
	}))
	defer s1.Close()
	c1 := NewWithBase(s1.URL)
	_, st1, _, err1 := c1.ChatStreamContext(context.Background(), testAuth(), []byte(`{"model":"hy3","messages":[]}`))
	if err1 != nil || st1 != http.StatusServiceUnavailable || h1.Load() != 1 {
		t.Fatalf("Context 接口: status=%d hits=%d err=%v", st1, h1.Load(), err1)
	}

	var h2 atomic.Int32
	s2 := testServer(func(w http.ResponseWriter, r *http.Request, n int) {
		h2.Add(1)
		if n < retryMaxAttempts {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("503 transient"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	})
	defer s2.Close()
	c2 := NewWithBase(s2.URL)
	rc, st2, _, err2 := c2.ChatStream(testAuth(), []byte(`{"model":"hy3","messages":[]}`))
	if err2 != nil || st2 != http.StatusOK || rc == nil {
		t.Fatalf("旧 ChatStream 重试恢复失败: status=%d err=%v", st2, err2)
	}
	rc.Close()
	if h2.Load() != retryMaxAttempts {
		t.Fatalf("旧 ChatStream 实际尝试次数 = %d, want %d", h2.Load(), retryMaxAttempts)
	}
}
