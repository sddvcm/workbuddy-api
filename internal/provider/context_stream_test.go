package provider_test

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

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/glm"
	"workbuddy-api/internal/loomy"
	"workbuddy-api/internal/monkeycode"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/qoder"
	"workbuddy-api/internal/qodercn"
	"workbuddy-api/internal/qodercom"
	"workbuddy-api/internal/qwenwork"
	"workbuddy-api/internal/raccoon"
	"workbuddy-api/internal/traework"
	"workbuddy-api/internal/upstream"
	"workbuddy-api/internal/workbuddyai"
)

// 编译期断言：新接口为可选扩展，原 Upstream 接口签名保持不变。
var (
	_ provider.Upstream            = (*upstream.Client)(nil)
	_ provider.ContextChatStreamer = (*upstream.Client)(nil)
	_ provider.ContextChatStreamer = (*traework.Client)(nil)
	_ provider.ContextChatStreamer = (*workbuddyai.Client)(nil)
	_ provider.ContextChatStreamer = (*qoder.Client)(nil)
	_ provider.ContextChatStreamer = (*qodercom.Client)(nil)
	_ provider.ContextChatStreamer = (*qodercn.Client)(nil)
	_ provider.ContextChatStreamer = (*qwenwork.Client)(nil)
	_ provider.ContextChatStreamer = (*monkeycode.Client)(nil)
	_ provider.ContextChatStreamer = (*loomy.Client)(nil)
	_ provider.ContextChatStreamer = (*raccoon.Client)(nil)
	_ provider.ContextChatStreamer = (*glm.Client)(nil)
)

type streamCase struct {
	name  string
	build func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte)
}

func streamCases() []streamCase {
	authWithToken := func(kind string) *auth.Auth {
		return &auth.Auth{
			Kind:         kind,
			AccessToken:  "test-access-token",
			RefreshToken: "test-refresh-token",
			UID:          "test-uid",
			MachineID:    "test-machine-id",
			MachineToken: "test-machine-token",
			MachineType:  "test-machine-type",
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		}
	}
	body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	return []streamCase{
		{
			name: "workbuddy",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := upstream.New()
				c.ChatBaseCN = base
				return c, authWithToken("workbuddy"), body
			},
		},
		{
			name: "traework",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := traework.New()
				c.AgentHost = base
				c.V5Base = base
				return c, authWithToken("traework"), body
			},
		},
		{
			name: "workbuddyai",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				return workbuddyai.NewWithBase(base), authWithToken("workbuddyai"), []byte(`{"model":"hy3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			},
		},
		{
			name: "qoder",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				return qoder.NewWithBase(base, base), authWithToken("qoder"), body
			},
		},
		{
			name: "qodercom",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				return qodercom.NewWithBase(base, base), authWithToken("qodercom"), body
			},
		},
		{
			name: "qodercn",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				return qodercn.NewWithBase(base, base), authWithToken("qodercn"), body
			},
		},
		{
			name: "qwenwork",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := qwenwork.New()
				c.Gateway = base
				return c, authWithToken("qwenwork"), body
			},
		},
		{
			name: "monkeycode",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := monkeycode.NewWithBase(base)
				a := authWithToken("monkeycode")
				a.AccessToken = "oma_test_key"
				a.SigningSecret = "omas_test_secret"
				return c, a, []byte(`{"model":"basic/deepseek-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			},
		},
		{
			name: "loomy",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := loomy.New()
				c.Base = base
				return c, authWithToken("loomy"), []byte(`{"model":"deepseek-v4-flash-0731","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			},
		},
		{
			name: "raccoon",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				c := raccoon.New()
				c.Base = base
				return c, authWithToken("raccoon"), []byte(`{"model":"raccoon-8c4485","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			},
		},
		{
			name: "glm",
			build: func(base string) (provider.ContextChatStreamer, *auth.Auth, []byte) {
				return glm.NewWithBase(base), authWithToken("glm"), []byte(`{"model":"glm/chatglm","messages":[{"role":"user","content":"hi"}],"stream":true}`)
			},
		},
	}
}

func TestChatStreamContextCancelsBeforeHeaders(t *testing.T) {
	for _, tc := range streamCases() {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// HTTP/1.1 服务端在写出响应头之前不会后台探测客户端断连，
				// 故本用例用显式 release 收尾，仅断言客户端侧立即中断。
				close(started)
				<-release
			}))
			defer func() {
				close(release)
				srv.Close()
			}()

			s, a, body := tc.build(srv.URL)
			ctx, cancel := context.WithCancel(context.Background())
			type result struct {
				rc  io.ReadCloser
				err error
			}
			resCh := make(chan result, 1)
			go func() {
				rc, _, _, err := s.ChatStreamContext(ctx, a, body)
				resCh <- result{rc: rc, err: err}
			}()

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatal("上游未收到请求")
			}
			cancel()

			select {
			case res := <-resCh:
				if res.rc != nil {
					res.rc.Close()
					t.Fatal("取消后不应返回非 nil 响应流")
				}
				if !errors.Is(res.err, context.Canceled) {
					t.Fatalf("取消后错误 = %v, want context.Canceled", res.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("取消 context 后 ChatStreamContext 未及时返回")
			}
		})
	}
}

func TestChatStreamContextDeadlineInterruptsInFlightStream(t *testing.T) {
	for _, tc := range streamCases() {
		t.Run(tc.name, func(t *testing.T) {
			serverDone := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.name == "traework" {
					_, _ = io.WriteString(w, "event:output_text_delta\ndata: {\"delta\":\"x\"}\n\n")
				} else {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				}
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
				close(serverDone)
			}))
			defer srv.Close()

			s, a, body := tc.build(srv.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			rc, status, _, err := s.ChatStreamContext(ctx, a, body)
			if err != nil {
				t.Fatalf("首帧前不应因总超时失败（首帧已立即发出）: %v", err)
			}
			if rc == nil || status != http.StatusOK {
				t.Fatalf("rc=%v status=%d, want 200", rc, status)
			}
			defer rc.Close()

			buf := make([]byte, 256)
			if _, err := rc.Read(buf); err != nil {
				t.Fatalf("读取首帧失败: %v", err)
			}
			for i := 0; i < 10; i++ {
				_, err = rc.Read(buf)
				if err != nil {
					break
				}
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("总超时后流中 Read 错误 = %v, want context.DeadlineExceeded", err)
			}
			select {
			case <-serverDone:
			case <-time.After(2 * time.Second):
				t.Fatal("服务端未观察到连接断开")
			}
		})
	}
}

func TestWorkBuddyAIContextSingleAttemptAndCancel(t *testing.T) {
	t.Run("503_no_retry_and_legacy_recovers", func(t *testing.T) {
		var ctxCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctxCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"no"},"retry_policy":{"retry":false}}`))
		}))
		defer srv.Close()

		c := workbuddyai.NewWithBase(srv.URL)
		a := testAuthForAI()
		body := []byte(`{"model":"hy3","messages":[],"stream":true}`)

		// Context 接口：503 + retry_policy.retry=false 只调用一次，原样返回状态与 body。
		rc, status, respBody, err := c.ChatStreamContext(context.Background(), a, body)
		if rc != nil {
			rc.Close()
			t.Fatal("503 不应返回响应流")
		}
		if err != nil || status != http.StatusServiceUnavailable {
			t.Fatalf("ChatStreamContext 503: status=%d err=%v", status, err)
		}
		if !strings.Contains(string(respBody), `"retry":false`) {
			t.Fatalf("respBody 未原样透传: %s", respBody)
		}
		if got := ctxCalls.Load(); got != 1 {
			t.Fatalf("ChatStreamContext 必须严格单次调用，实际 %d 次", got)
		}
	})

	t.Run("legacy_recovers_after_503", func(t *testing.T) {
		var oldCalls atomic.Int32
		oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := oldCalls.Add(1)
			if n < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("legacy transient 503"))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
		}))
		defer oldSrv.Close()
		oldC := workbuddyai.NewWithBase(oldSrv.URL)
		orc, ostatus, _, oerr := oldC.ChatStream(testAuthForAI(), []byte(`{"model":"hy3","messages":[],"stream":true}`))
		if oerr != nil || ostatus != http.StatusOK || orc == nil {
			t.Fatalf("旧 ChatStream 应重试恢复: status=%d err=%v", ostatus, oerr)
		}
		_, _ = io.ReadAll(orc)
		orc.Close()
		if got := oldCalls.Load(); got != 3 {
			t.Fatalf("旧 ChatStream 内部重试次数 = %d, want 3", got)
		}
	})

	t.Run("cancel_immediate_returns_once", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			close(started)
			<-release
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		c := workbuddyai.NewWithBase(srv.URL)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		start := time.Now()
		rc, _, _, err := c.ChatStreamContext(ctx, testAuthForAI(), []byte(`{"model":"hy3","messages":[],"stream":true}`))
		if rc != nil {
			rc.Close()
			t.Fatal("取消后不应返回响应流")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消错误 = %v, want context.Canceled", err)
		}
		if time.Since(start) > 700*time.Millisecond {
			t.Fatalf("ctx 取消未及时中断请求，耗时 %v", time.Since(start))
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("取消场景仅应发起 1 次请求，实际 %d 次", got)
		}
	})
}

func testAuthForAI() *auth.Auth {
	return &auth.Auth{Kind: "workbuddyai", AccessToken: "test-token", UID: "u1", Domain: "www.workbuddy.ai"}
}

// TestLegacyChatStreamUnchanged 旧入口仍可正常调用，不强制 ctx 参数。
func TestLegacyChatStreamUnchanged(t *testing.T) {
	for _, tc := range streamCases() {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()

			s, a, body := tc.build(srv.URL)
			legacy, ok := s.(provider.Upstream)
			if !ok {
				t.Fatal("客户端必须继续实现 provider.Upstream")
			}
			rc, status, _, err := legacy.ChatStream(a, body)
			if err != nil || status != http.StatusOK || rc == nil {
				t.Fatalf("旧 ChatStream: rc=%v status=%d err=%v", rc, status, err)
			}
			_, _ = io.ReadAll(rc)
			rc.Close()
		})
	}
}
