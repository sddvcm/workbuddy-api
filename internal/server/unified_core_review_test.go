package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/ledger"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	statsEngine "workbuddy-api/internal/stats"
)

type ctxMockUpstream struct {
	*unifiedMockUpstream
	chatStreamContext func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error)
	ctxCalls          atomic.Int32
}

func (u *ctxMockUpstream) ChatStreamContext(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
	u.ctxCalls.Add(1)
	return u.chatStreamContext(ctx, a, body)
}

func okChunkFrame(text string) string {
	return fmt.Sprintf("data: {\"id\":\"c1\",\"model\":\"upstream-internal\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", text)
}

// ---------------------------------------------------------------------------
// 1. unifiedStreamBuffer / 流式收口
// ---------------------------------------------------------------------------

func TestUnifiedStreamBufferExplicitRetryKeepsDstClean(t *testing.T) {
	rec := httptest.NewRecorder()
	bw := newUnifiedStreamBuffer(rec, "pub-model", "req-buf-1")
	_, err := bw.Write([]byte("data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"secret rate detail\"}}\n\ndata: [DONE]\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	act := bw.Finish(nil)
	if act == nil || !act.canRetry || act.veto {
		t.Fatalf("显式限流错误应可重试: %+v", act)
	}
	if bw.committed || rec.Body.Len() != 0 {
		t.Fatalf("可重试流错误不得向 dst 写入任何字节: committed=%v body=%q", bw.committed, rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	bw2 := newUnifiedStreamBuffer(rec2, "pub-model", "req-buf-2")
	_, _ = bw2.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n"))
	act2 := bw2.Finish(&provider.Error{Kind: provider.ErrSoftRate, Status: 429, Msg: "secret"})
	if act2 == nil || !act2.canRetry || bw2.committed || rec2.Body.Len() != 0 {
		t.Fatalf("建流后未提交正文的显式限流错误应可安全重试: act=%+v committed=%v body=%q", act2, bw2.committed, rec2.Body.String())
	}

	rec3 := httptest.NewRecorder()
	bw3 := newUnifiedStreamBuffer(rec3, "pub-model", "req-buf-3")
	act3 := bw3.Finish(errors.New("connection broken with secret-token"))
	if act3 == nil || act3.canRetry {
		t.Fatalf("无分类裸流错误不得盲目重试: %+v", act3)
	}
	if bw3.committed || rec3.Code < 400 || !strings.Contains(rec3.Body.String(), "req-buf-3") || strings.Contains(rec3.Body.String(), "secret-token") {
		t.Fatalf("未提交的最终错误必须非2xx、带 request_id 且脱敏: code=%d body=%s", rec3.Code, rec3.Body.String())
	}

	rec4 := httptest.NewRecorder()
	bw4 := newUnifiedStreamBuffer(rec4, "pub-model", "req-buf-4")
	_, _ = bw4.Write([]byte("data: {\"error\":{\"message\":\"secret upstream err\"}}\n\ndata: [DONE]\n\n"))
	act4 := bw4.Finish(nil)
	if act4 == nil || act4.canRetry || rec4.Code < 400 || !strings.Contains(rec4.Body.String(), `"error"`) || !strings.Contains(rec4.Body.String(), "req-buf-4") {
		t.Fatalf("纯错误+DONE 必须返回非2xx脱敏错误: code=%d body=%s", rec4.Code, rec4.Body.String())
	}
	if strings.Contains(rec4.Body.String(), "secret") || strings.Contains(rec4.Body.String(), "[DONE]") {
		t.Fatalf("错误响应泄露上游错误详情或含 DONE: %s", rec4.Body.String())
	}

	rec5 := httptest.NewRecorder()
	bw5 := newUnifiedStreamBuffer(rec5, "pub-model", "req-buf-5")
	_, _ = bw5.Write([]byte("data: {\"error\":{\"code\":\"rate_limit_exceeded\"},\"retry_policy\":{\"retry\":false}}\n\ndata: [DONE]\n\n"))
	act5 := bw5.Finish(nil)
	if act5 == nil || act5.canRetry || rec5.Code < 400 {
		t.Fatalf("显式 retry=false 必须禁止重试: act=%+v code=%d", act5, rec5.Code)
	}
}

func TestUnifiedStreamBufferCommittedFailuresNeverDoneOrRetry(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		err     error
		wantTxt string
	}{
		{
			name:    "content_then_error_frame_and_done_nil_err",
			payload: "data: {\"model\":\"real-secret\",\"provider\":\"secret-prov\",\"owned_by\":\"wb\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\ndata: {\"error\":{\"message\":\"upstream secret\"}}\n\ndata: [DONE]\n\n",
			err:     nil,
			wantTxt: "hello",
		},
		{
			name:    "content_then_raw_err_without_error_frame",
			payload: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n",
			err:     errors.New("upstream reset secret"),
			wantTxt: "hello",
		},
		{
			name:    "content_then_half_frame_truncated",
			payload: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" + "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hel",
			err:     errors.New("unexpected EOF"),
			wantTxt: "hello",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			bw := newUnifiedStreamBuffer(rec, "pub-model", "req-cm")
			for i := 0; i < len(tc.payload); i += 2 {
				end := i + 2
				if end > len(tc.payload) {
					end = len(tc.payload)
				}
				if _, err := bw.Write([]byte(tc.payload[i:end])); err != nil {
					t.Fatalf("Write 失败: %v", err)
				}
			}
			act := bw.Finish(tc.err)
			if act != nil && act.canRetry {
				t.Fatal("已提交的流绝不重试")
			}
			if !bw.committed {
				t.Fatal("已输出正文应标记 committed")
			}
			out := rec.Body.String()
			if strings.Count(out, `"error"`) != 1 {
				t.Fatalf("已提交失败流应只含一个脱敏错误事件，实际 %d:\n%s", strings.Count(out, `"error"`), out)
			}
			if strings.Contains(out, "[DONE]") {
				t.Fatalf("已提交失败流不得补 [DONE]:\n%s", out)
			}
			if strings.Contains(out, "secret") || strings.Contains(out, "real-secret") || strings.Contains(out, "secret-prov") || strings.Contains(out, `"owned_by"`) {
				t.Fatalf("流响应泄露敏感元信息:\n%s", out)
			}
			if tc.wantTxt != "" && !strings.Contains(out, tc.wantTxt) {
				t.Fatalf("应保留已输出的 %q:\n%s", tc.wantTxt, out)
			}
		})
	}
}

func TestUnifiedStreamBufferEmptyAndNormalEOF(t *testing.T) {
	rec := httptest.NewRecorder()
	bw := newUnifiedStreamBuffer(rec, "pub", "req-ok")
	full := ": ping\r\n\r\ndata: {\"model\":\"internal\",\"owned_by\":\"workbuddy\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"A\"}}]}\r\n\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	for i := 0; i < len(full); i += 3 {
		end := i + 3
		if end > len(full) {
			end = len(full)
		}
		if _, err := bw.Write([]byte(full[i:end])); err != nil {
			t.Fatal(err)
		}
	}
	if act := bw.Finish(nil); act != nil {
		t.Fatalf("正常 EOF 应成功: %+v", act)
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") || strings.Contains(rec.Body.String(), "owned_by") {
		t.Fatalf("正常收尾异常: %s", rec.Body.String())
	}

	recEmpty := httptest.NewRecorder()
	bwEmpty := newUnifiedStreamBuffer(recEmpty, "pub", "req-empty")
	_, _ = bwEmpty.Write([]byte("data: [DONE]\n\n"))
	if act := bwEmpty.Finish(nil); act == nil || recEmpty.Code < 400 || !strings.Contains(recEmpty.Body.String(), "req-empty") {
		t.Fatalf("空流应按失败非2xx处理: code=%d body=%s", recEmpty.Code, recEmpty.Body.String())
	}

	// 仅 role 空增量帧 + [DONE]：仍属于空流，不能提交 200 伪装成功。
	recRole := httptest.NewRecorder()
	bwRole := newUnifiedStreamBuffer(recRole, "pub", "req-role-only")
	_, _ = bwRole.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\ndata: [DONE]\n\n"))
	if act := bwRole.Finish(nil); act == nil || recRole.Code < 400 || strings.Contains(recRole.Body.String(), "[DONE]") {
		t.Fatalf("纯 role 空流不得返回 200+[DONE]: code=%d body=%s", recRole.Code, recRole.Body.String())
	}

	// 预缓冲字节上限：连续大量非正文元信息帧不无限驻留内存（超过上限即提交并排空 pending）。
	recCap := httptest.NewRecorder()
	bwCap := newUnifiedStreamBuffer(recCap, "pub", "req-cap")
	bigUsage := strings.Repeat("x", 4096)
	frame := "data: {\"usage\":{\"detail\":\"" + bigUsage + "\"}}\n\n"
	for i := 0; i < 80; i++ {
		_, _ = bwCap.Write([]byte(frame))
	}
	if len(bwCap.pending) > 10 {
		t.Fatalf("未提交预缓冲不得无限增长，pending 帧数=%d", len(bwCap.pending))
	}
}

func TestUnifiedDispatchStreamFailuresRecordedAsFailed(t *testing.T) {
	t.Run("bare_stream_err_without_output_returns_non2xx", func(t *testing.T) {
		h, mocks, _ := newUnifiedTestHandler(t)
		h.SetUnifiedModels(true)
		for _, m := range mocks {
			m.streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				return nil, errors.New("synthetic bare transport EOF secret")
			}
		}
		rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "bare-err", true)
		if rec.Code < 400 || !strings.Contains(out, `"request_id"`) {
			t.Fatalf("未输出内容的最终流错误应非2xx并带 request_id: code=%d body=%s", rec.Code, out)
		}
		if strings.Contains(out, "synthetic bare") || strings.Contains(out, "secret") || strings.Contains(out, "[DONE]") {
			t.Fatalf("错误响应泄露上游信息: %s", out)
		}
		if got := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls); got != 1 {
			t.Fatalf("裸流读取错误状态不明，不应盲目重放，实际调用=%d", got)
		}
	})

	t.Run("uncommitted_error_frame_nil_err_returns_non2xx", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		h, mocks, _ := newUnifiedTestHandler(t)
		h.stats = st
		h.SetUnifiedModels(true)
		for _, m := range mocks {
			m.streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"secret\"}}\n\ndata: [DONE]\n\n")
				return nil, nil
			}
		}
		rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "err-frame-nil", true)
		if rec.Code != http.StatusTooManyRequests || strings.Contains(out, "[DONE]") || strings.Contains(out, "secret") {
			t.Fatalf("错误帧+nil err 应返回非2xx错误而非 DONE 成功: code=%d body=%s", rec.Code, out)
		}
		logs := st.Logs(10)
		if len(logs) != 1 || logs[0].Status != http.StatusTooManyRequests {
			t.Fatalf("StatRow 状态码应为错误码: %+v", logs)
		}
	})

	t.Run("committed_200_with_error_frame_nil_err_is_logical_failure", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		h, mocks, _ := newUnifiedTestHandler(t)
		h.stats = st
		h.SetUnifiedModels(true)
		for _, m := range mocks {
			m.streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
				_, _ = io.WriteString(w, okChunkFrame("partial")+"data: {\"error\":{\"message\":\"secret\"}}\n\n")
				return map[string]any{"prompt_tokens": float64(1), "completion_tokens": float64(1)}, nil
			}
		}
		rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "committed-err", true)
		if rec.Code != http.StatusOK || strings.Contains(out, "[DONE]") || strings.Count(out, `"error"`) != 1 || strings.Contains(out, "secret") {
			t.Fatalf("已提交 200 后应仅发一个脱敏 error 帧且不发 DONE: code=%d body=%s", rec.Code, out)
		}
		logs := st.Logs(10)
		last := logs[len(logs)-1]
		if last.Status < 400 {
			t.Fatalf("已提交 200 的失败流不得记为成功 200: %+v", last)
		}
		routes := st.QueryRoutes(statsEngine.RouteQuery{OnlyFailed: true, Limit: 10})
		if len(routes) == 0 {
			t.Fatal("路由日志应把流中断请求标记为失败")
		}
	})
}

func TestUnifiedDispatchExplicitPreContentRateLimitRetries(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.SetUnifiedModels(true)
	var tcErrCalls atomic.Int32
	mocks[provider.TraeCode].streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
		tcErrCalls.Add(1)
		_, _ = io.WriteString(w, "data: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\ndata: [DONE]\n\n")
		return nil, nil
	}
	mocks[provider.WorkBuddy].streamFn = func(w http.ResponseWriter, r io.Reader, model string) (map[string]any, error) {
		_, _ = io.WriteString(w, okChunkFrame("from-wb")+"data: [DONE]\n\n")
		return map[string]any{"prompt_tokens": float64(1), "completion_tokens": float64(1)}, nil
	}
	rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "explicit-pre-content-retry", true)
	if rec.Code != http.StatusOK || !strings.Contains(out, "from-wb") {
		t.Fatalf("明确可重试的流前限流应切换候选成功: code=%d body=%s", rec.Code, out)
	}
}

// ---------------------------------------------------------------------------
// 2. 全请求超时、ContextChatStreamer、取消与传输错误重放边界
// ---------------------------------------------------------------------------

func TestUnifiedClientShorterContextRespectedAndNoReplayOnTimeout(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.cfg.UpstreamTimeout = 250 * time.Millisecond
	h.SetUnifiedModels(true)
	mocks[provider.TraeCode].handler = func(uid string, body string) (int, string, []byte) {
		time.Sleep(150 * time.Millisecond)
		return 503, "", []byte(`{"error":{"message":"temporary"}}`)
	}
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		time.Sleep(200 * time.Millisecond)
		return 200, "", nil
	}
	body, _ := json.Marshal(map[string]any{
		"model": "deepseek-v4.1-flash", "stream": false,
		"messages": []map[string]string{{"role": "user", "content": "client-short-timeout"}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(rec, req)
	elapsed := time.Since(start)
	if elapsed > 180*time.Millisecond {
		t.Fatalf("客户端 80ms 超时未被尊重: elapsed=%v", elapsed)
	}
	totalCalls := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	if totalCalls != 1 {
		t.Fatalf("超时后禁止换候选重放，总调用应=1，实际=%d", totalCalls)
	}
}

func TestUnifiedUsesContextChatStreamerAndSingleSharedDeadline(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.cfg.UpstreamTimeout = 300 * time.Millisecond
	h.SetUnifiedModels(true)

	origWB := mocks[provider.WorkBuddy]
	origTC := mocks[provider.TraeCode]
	csWB := &ctxMockUpstream{unifiedMockUpstream: origWB}
	csTC := &ctxMockUpstream{unifiedMockUpstream: origTC}
	h.cfg.Runtimes[provider.WorkBuddy].Upstream = csWB
	h.cfg.Runtimes[provider.TraeCode].Upstream = csTC

	var sharedDeadline atomic.Int64
	csTC.chatStreamContext = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			return nil, 0, nil, errors.New("missing deadline")
		}
		sharedDeadline.Store(dl.UnixNano())
		select {
		case <-time.After(180 * time.Millisecond):
		case <-ctx.Done():
			return nil, 0, nil, ctx.Err()
		}
		return nil, 503, []byte(`{"error":"try next"}`), nil
	}
	csWB.chatStreamContext = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
		dl, ok := ctx.Deadline()
		if !ok || dl.UnixNano() != sharedDeadline.Load() {
			return nil, 0, nil, errors.New("deadline was extended across retries")
		}
		<-ctx.Done()
		return nil, 0, nil, ctx.Err()
	}

	rec, _ := callChatTest(t, h, "deepseek-v4.1-flash", "ctx-shared-deadline", false)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("共享总超时应返回 504，实际 %d", rec.Code)
	}
	if csTC.ctxCalls.Load() != 1 || csWB.ctxCalls.Load() != 1 {
		t.Fatalf("ContextChatStreamer 调用次数异常: TC=%d WB=%d", csTC.ctxCalls.Load(), csWB.ctxCalls.Load())
	}
}

func TestUnifiedCancellationBeforeAndDuringCallNeverReplays(t *testing.T) {
	t.Run("already_canceled_before_call", func(t *testing.T) {
		h, mocks, _ := newUnifiedTestHandler(t)
		h.SetUnifiedModels(true)
		body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer test-key")
		h.ServeHTTP(httptest.NewRecorder(), req)
		if n := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls); n != 0 {
			t.Fatalf("进入前已取消不应向上游发起请求，实际=%d", n)
		}
	})

	t.Run("cancel_during_stream_records_canceled_not_success", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		h, mocks, _ := newUnifiedTestHandler(t)
		h.stats = st
		h.SetUnifiedModels(true)
		cs := &ctxMockUpstream{unifiedMockUpstream: mocks[provider.WorkBuddy]}
		cs.chatStreamContext = func(ctx context.Context, a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			<-ctx.Done()
			return nil, 0, nil, ctx.Err()
		}
		h.cfg.Runtimes[provider.WorkBuddy].Upstream = cs
		mocks[provider.TraeCode].models = nil
		h.cfg.Runtimes[provider.TraeCode].StaticModels = nil
		h.cfg.Runtimes[provider.TraeCode].Pool = pool.New("")

		reqBody := []byte(`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"cancel-mid"}]}`)
		ctx, cancelFn := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(reqBody)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer test-key")
		rec := httptest.NewRecorder()
		doneCh := make(chan struct{})
		go func() {
			h.ServeHTTP(rec, req)
			close(doneCh)
		}()
		time.Sleep(50 * time.Millisecond)
		cancelFn()
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("取消后 handler 未及时返回")
		}
		if cs.ctxCalls.Load() != 1 {
			t.Fatalf("取消中途不得重放，实际调用=%d", cs.ctxCalls.Load())
		}
		logs := st.Logs(10)
		if len(logs) == 0 || logs[len(logs)-1].Status < 400 {
			t.Fatalf("取消记录不能是成功状态: %+v", logs)
		}
	})
}

func TestUnifiedTransportErrorRetryClassification(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	timeoutErr := &net.DNSError{IsTimeout: true}
	resetErr := errors.New("read tcp 127.0.0.1: EOF")
	if tf := classifyUnifiedTransportError(context.Background(), refused, nil); !tf.canRetry {
		t.Fatalf("ECONNREFUSED 属连接建立前明确失败，应可安全重试: %+v", tf)
	}
	if tf := classifyUnifiedTransportError(context.Background(), timeoutErr, nil); tf.canRetry {
		t.Fatalf("DNS/网络 timeout 执行状态不明，不得盲目重放: %+v", tf)
	}
	if tf := classifyUnifiedTransportError(context.Background(), resetErr, nil); tf.canRetry {
		t.Fatalf("连接 reset/EOF 不得盲目重放: %+v", tf)
	}
}

func TestUnifiedPreConnectErrorRetriesTimeoutDoesNot(t *testing.T) {
	t.Run("preconnect_refused_retries_and_does_not_penalize_pool", func(t *testing.T) {
		h, mocks, pools := newUnifiedTestHandler(t)
		h.SetUnifiedModels(true)
		mocks[provider.TraeCode].chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return nil, 0, nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		}
		mocks[provider.WorkBuddy].chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			return io.NopCloser(strings.NewReader("data")), 200, nil, nil
		}
		mocks[provider.WorkBuddy].aggFn = func(r io.Reader, model string) (map[string]any, error) {
			return map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"index": 0}}}, nil
		}
		rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "preconnect-retry", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("连接拒绝应安全切换候选: code=%d body=%s", rec.Code, out)
		}
		for _, p := range pools {
			for _, st := range p.List() {
				if st.ErrCount != 0 || st.Cooling {
					t.Fatalf("连接建立前失败不应惩罚账号池: %+v", st)
				}
			}
		}
	})

	t.Run("post_send_timeout_no_replay_no_account_penalty", func(t *testing.T) {
		h, mocks, pools := newUnifiedTestHandler(t)
		h.SetUnifiedModels(true)
		for _, m := range mocks {
			m.chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
				return nil, 0, nil, context.DeadlineExceeded
			}
		}
		rec, _ := callChatTest(t, h, "deepseek-v4.1-flash", "timeout-no-replay", false)
		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("上游超时预期 504，实际 %d", rec.Code)
		}
		if got := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls); got != 1 {
			t.Fatalf("发送后超时禁止盲目重放，实际调用=%d", got)
		}
		for _, p := range pools {
			for _, st := range p.List() {
				if st.ErrCount != 0 || st.Cooling {
					t.Fatalf("超时状态不明不得误罚真实账号: %+v", st)
				}
			}
		}
	})
}

func TestUnifiedSingleAccountAndRequestLevelErrorsNotPenalized(t *testing.T) {
	h, mocks, pools := newUnifiedTestHandler(t)
	h.SetUnifiedModels(true)
	rt := h.cfg.Runtimes[provider.WorkBuddy]
	rt.SingleAccount = true
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		return 429, "", []byte(`{"error":"rate limit"}`)
	}
	rec, _ := callChatTest(t, h, "workbuddy/deepseek-v4.1-flash", "single-account-429", false)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("单账号 429 应透传 429，实际 %d", rec.Code)
	}
	for _, st := range pools[provider.WorkBuddy].List() {
		if st.Cooling || st.Disabled || st.ErrCount != 0 {
			t.Fatalf("R16 单账号不得被惩罚: %+v", st)
		}
	}

	rt.SingleAccount = false
	mocks[provider.WorkBuddy].handler = func(uid string, body string) (int, string, []byte) {
		return 400, "", []byte(`{"error":"bad param"}`)
	}
	rec2, _ := callChatTest(t, h, "workbuddy/deepseek-v4.1-flash", "pinned-400", false)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("请求级 400 应返回 400，实际 %d", rec2.Code)
	}
	for _, st := range pools[provider.WorkBuddy].List() {
		if st.ErrCount != 0 {
			t.Fatalf("4xx 请求级错误不得累计账号 errCount: %+v", st)
		}
	}
}

// ---------------------------------------------------------------------------
// 3. 非流响应脱敏、能力筛选、目录热路径、ledger/StatRow
// ---------------------------------------------------------------------------

func TestUnifiedNonStreamSanitizeKeepsToolArgsAndBody(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.SetUnifiedModels(true)
	mocks[provider.WorkBuddy].aggFn = func(r io.Reader, model string) (map[string]any, error) {
		return map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "secret-upstream-id",
			"owned_by": "secret-provider", "provider": "workbuddy", "gateway_hint": "wb-gw",
			"upstream_id": "internal-code", "credit_rate": 0.11,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant", "content": "模型回复正文 workbuddy",
					"tool_calls": []any{map[string]any{
						"id": "call_1", "type": "function",
						"function": map[string]any{
							"name":      "inspect_provider",
							"arguments": `{"provider":"openai","model":"gpt-x","owned_by":"custom","nested":{"provider":"keep"}}`,
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": float64(12), "completion_tokens": float64(7)},
		}, nil
	}
	rec, out := callChatTest(t, h, "workbuddy/deepseek-v4.1-flash", "sanitize-nonstream", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("非流请求应成功: %d %s", rec.Code, out)
	}
	if strings.Contains(out, `"owned_by":"secret-provider"`) || strings.Contains(out, `"gateway_hint"`) || strings.Contains(out, `"credit_rate"`) || strings.Contains(out, `"upstream_id"`) || strings.Contains(out, `"provider":"workbuddy"`) {
		t.Fatalf("顶层供应商元信息未清理干净: %s", out)
	}
	if !strings.Contains(out, `模型回复正文 workbuddy`) || !strings.Contains(out, `\"provider\":\"openai\"`) || !strings.Contains(out, `\"model\":\"gpt-x\"`) {
		t.Fatalf("工具参数或模型正文被错误篡改: %s", out)
	}
}

func TestUnifiedRequirementsFilterExplicitLimitsAndEfforts(t *testing.T) {
	h, mocks, _ := newUnifiedTestHandler(t)
	h.SetUnifiedModels(true)

	mocks[provider.WorkBuddy].models = []provider.ModelInfo{
		{ID: "deepseek-v4.1-flash", ContextWindow: 128000, MaxTokens: 8192, SupportsReasoning: true, ReasoningEfforts: []string{"low", "high"}, ContextFromAPI: true},
	}
	h.cfg.Runtimes[provider.WorkBuddy].StaticModels = mocks[provider.WorkBuddy].models
	h.cfg.Runtimes[provider.WorkBuddy].models = nil
	h.cfg.Runtimes[provider.WorkBuddy].fetched = time.Now()
	mocks[provider.TraeCode].models = []provider.ModelInfo{
		{ID: "DeepSeek-V4.1-Flash", ContextWindow: 128000, MaxTokens: 8192, SupportsReasoning: true, ReasoningEfforts: []string{"low", "high"}, ContextFromAPI: true},
	}
	h.cfg.Runtimes[provider.TraeCode].StaticModels = mocks[provider.TraeCode].models
	h.cfg.Runtimes[provider.TraeCode].models = nil
	h.cfg.Runtimes[provider.TraeCode].fetched = time.Now()

	_, cands := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"reasoning_effort":"max"}`)))
	if len(cands) != 2 {
		t.Fatalf("声明了 low/high 的候选应可将 max 向上/向下邻近映射到 high，不应被筛除: %+v", cands)
	}
	_, candsUnknownEffort := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"reasoning_effort":"nonexistent-tier"}`)))
	if len(candsUnknownEffort) != 0 {
		t.Fatalf("未知档位在所有声明档表中均无精确匹配，必须 400/筛除而非猜测替换: %+v", candsUnknownEffort)
	}
	rec, _ := callChatTest(t, h, "deepseek-v4.1-flash", "hi", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("无档位请求仍应正常命中: %d", rec.Code)
	}

	beforeTotal := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls)
	overMax, _ := json.Marshal(map[string]any{
		"model": "deepseek-v4.1-flash", "max_tokens": 99999,
		"messages": []map[string]string{{"role": "user", "content": "x"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(overMax))
	req.Header.Set("Authorization", "Bearer test-key")
	overRec := httptest.NewRecorder()
	h.ServeHTTP(overRec, req)
	if overRec.Code != http.StatusBadRequest {
		t.Fatalf("超限 max_tokens 应直接 400，实际 %d", overRec.Code)
	}
	if after := len(mocks[provider.WorkBuddy].calls) + len(mocks[provider.TraeCode].calls); after != beforeTotal {
		t.Fatalf("超限请求不得发给任何上游: before=%d after=%d", beforeTotal, after)
	}

	// max_completion_tokens 识别：把 WB MaxTokens 保持 8192，TC 调成 12000，请求 10000 只能选 TC。
	mocks[provider.WorkBuddy].models[0].ReasoningEfforts = nil
	h.cfg.Runtimes[provider.WorkBuddy].StaticModels = mocks[provider.WorkBuddy].models
	h.cfg.Runtimes[provider.WorkBuddy].models = mocks[provider.WorkBuddy].models
	mocks[provider.TraeCode].models[0].MaxTokens = 12000
	h.cfg.Runtimes[provider.TraeCode].StaticModels = mocks[provider.TraeCode].models
	h.cfg.Runtimes[provider.TraeCode].models = mocks[provider.TraeCode].models
	_, candsOut := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"max_completion_tokens":10000}`)))
	if len(candsOut) != 1 || candsOut[0].kind != provider.TraeCode {
		t.Fatalf("max_completion_tokens 筛选失败: %+v", candsOut)
	}

	// 未知能力候选（ContextFromAPI=false 静态表）可满足 max_tokens 时保留给 DSH 工具路径，已知超限剔除。
	mocks[provider.WorkBuddy].models[0].MaxTokens = 20000
	mocks[provider.WorkBuddy].models[0].ContextFromAPI = false
	mocks[provider.WorkBuddy].models[0].SupportsTools = false
	h.cfg.Runtimes[provider.WorkBuddy].StaticModels = mocks[provider.WorkBuddy].models
	h.cfg.Runtimes[provider.WorkBuddy].models = mocks[provider.WorkBuddy].models
	_, dshCands := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"max_tokens":16000}`)))
	if len(dshCands) != 1 || dshCands[0].kind != provider.WorkBuddy {
		t.Fatalf("DSH 工具请求应保留能满足 max_tokens 的未知能力候选，并剔除已知超限候选: %+v", dshCands)
	}
}

func TestUnifiedLedgerUsesPickedModel(t *testing.T) {
	dir := t.TempDir()
	ld, err := ledger.New(filepath.Join(dir, "ledger"))
	if err != nil {
		t.Fatal(err)
	}
	defer ld.Close()
	h, mocks, _ := newUnifiedTestHandler(t)
	h.ledger = ld
	h.SetUnifiedModels(true)
	for _, m := range mocks {
		m.handler = func(uid string, body string) (int, string, []byte) {
			if strings.Contains(body, `"model":"DeepSeek-V4.1-Flash"`) {
				return 200, "", nil
			}
			return 404, "", []byte(`{"error":"wrong upstream model id"}`)
		}
	}
	for i := 0; i < 3; i++ {
		rec, out := callChatTest(t, h, "deepseek-v4.1-flash", "ledger-model-check", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("应使用 pick.Model 原大小写调用上游: code=%d body=%s", rec.Code, out)
		}
	}
	ld.Flush()
	foundPickModel := false
	entries, _ := os.ReadDir(filepath.Join(dir, "ledger"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "usage") && strings.HasSuffix(e.Name(), ".jsonl") {
			raw, _ := os.ReadFile(filepath.Join(dir, "ledger", e.Name()))
			if strings.Contains(string(raw), `"model":"DeepSeek-V4.1-Flash"`) {
				foundPickModel = true
			}
		}
	}
	if !foundPickModel {
		t.Fatalf("ledger 应记录真实 pick.Model（DeepSeek-V4.1-Flash），目录文件=%v", entries)
	}
}
