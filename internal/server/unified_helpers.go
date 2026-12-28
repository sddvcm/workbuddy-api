package server

// 统一路由的安全错误处理、重试判定与 SSE 净化工具。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

// statusClientClosedRequest 非标准但通用的客户端主动断开状态码（仅用于内部统计记录）。
const statusClientClosedRequest = 499

// writeUnifiedError 写统一模式下的安全 OpenAI 错误：携带 request_id，不含上游原文、账号或供应商。
func writeUnifiedError(w http.ResponseWriter, status int, code, msg string, reqID string) {
	if status < 400 {
		status = http.StatusBadGateway
	}
	if code == "" {
		code = "upstream_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":    msg,
			"type":       "api_error",
			"code":       code,
			"request_id": reqID,
		},
	})
}

// unifiedErrKindString 把上游错误分类映射为日志固定 Kind（不含错误原文）。
func unifiedErrKindString(status int, kind provider.ErrKind) string {
	switch kind {
	case provider.ErrSoftRate:
		return "rate_limit"
	case provider.ErrHardCredit:
		return "credit_error"
	case provider.ErrSessionDead, provider.ErrWafBlock, provider.ErrAccountFault:
		return "auth_error"
	case provider.ErrContentBlocked, provider.ErrPassthrough:
		return "content_blocked"
	case provider.ErrPromptTooLong, provider.ErrImageInvalid, provider.ErrBadParams, provider.ErrClient:
		return "client_error"
	case provider.ErrServer:
		return "server_error"
	case provider.ErrModelBlocked, provider.ErrNotFound:
		return "model_unavailable"
	}
	if status == http.StatusTooManyRequests {
		return "rate_limit"
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "auth_error"
	}
	if status >= 500 {
		return "server_error"
	}
	if status >= 400 {
		return "client_error"
	}
	return "upstream_error"
}

type doneSignaller interface{ Done() <-chan struct{} }

// unifiedShouldRetry 判定上游 HTTP 错误是否可安全重试，以及是否带明确禁重试指令。
// 返回 (canRetry, upstreamVeto)。显式禁重试优先于一切可重试分类。
func unifiedShouldRetry(r doneSignaller, status int, kind provider.ErrKind, body []byte) (bool, bool) {
	if r != nil {
		select {
		case <-r.Done():
			return false, true
		default:
		}
	}
	if hasExplicitNoRetryDirective(body) {
		return false, true
	}
	switch kind {
	case provider.ErrContentBlocked, provider.ErrPromptTooLong, provider.ErrImageInvalid,
		provider.ErrBadParams, provider.ErrPassthrough, provider.ErrModelBlocked:
		return false, false
	case provider.ErrSoftRate, provider.ErrHardCredit, provider.ErrSessionDead, provider.ErrAccountFault, provider.ErrServer:
		return true, false
	case provider.ErrClient, provider.ErrNotFound, provider.ErrWafBlock:
		if status == http.StatusRequestTimeout {
			return true, false
		}
		return false, false
	}
	if status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500 {
		return true, false
	}
	return false, false
}

// hasExplicitNoRetryDirective 检查上游错误体是否包含显式 retry:false / retry_policy.retry:false。
func hasExplicitNoRetryDirective(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	if b, ok := obj["retry"].(bool); ok && !b {
		return true
	}
	if rp, ok := obj["retry_policy"].(map[string]any); ok {
		if b, ok := rp["retry"].(bool); ok && !b {
			return true
		}
	}
	if e, ok := obj["error"].(map[string]any); ok {
		if b, ok := e["retry"].(bool); ok && !b {
			return true
		}
		if rp, ok := e["retry_policy"].(map[string]any); ok {
			if b, ok := rp["retry"].(bool); ok && !b {
				return true
			}
		}
	}
	return false
}

// unifiedTransportFailure 描述 ChatStream 传输层失败的处置方式。
type unifiedTransportFailure struct {
	kindStr  string
	status   int
	canRetry bool // 仅连接建立前明确未送达上游的请求可安全重放
	penalize bool // 是否计入真实账号 NoteError（超时/断连状态不明，不罚账号）
	canceled bool
}

// classifyUnifiedTransportError 区分「连接建立前明确安全失败」与「发送后执行状态不明」。
func classifyUnifiedTransportError(ctx context.Context, terr error, body []byte) unifiedTransportFailure {
	if hasExplicitNoRetryDirective(body) {
		// 显式禁重试优先于一切可重试分类（含连接建立前错误）。
		return unifiedTransportFailure{kindStr: "transport_error", status: http.StatusBadGateway, canRetry: false}
	}
	if ctx != nil && ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return unifiedTransportFailure{kindStr: "timeout", status: http.StatusGatewayTimeout, canRetry: false, penalize: false}
		}
		return unifiedTransportFailure{kindStr: "canceled", status: statusClientClosedRequest, canRetry: false, penalize: false, canceled: true}
	}
	if terr == nil {
		return unifiedTransportFailure{kindStr: "transport_error", status: http.StatusBadGateway}
	}
	if errors.Is(terr, context.Canceled) {
		return unifiedTransportFailure{kindStr: "canceled", status: statusClientClosedRequest, canRetry: false, penalize: false, canceled: true}
	}
	if errors.Is(terr, context.DeadlineExceeded) {
		// 超时无法证明上游未收到请求，禁止盲目重放。
		return unifiedTransportFailure{kindStr: "timeout", status: http.StatusGatewayTimeout, canRetry: false, penalize: false}
	}

	var ue *provider.Error
	if errors.As(terr, &ue) {
		retry, veto := unifiedShouldRetry(nil, ue.Status, ue.Kind, body)
		status := ue.Status
		if status < 400 {
			status = http.StatusBadGateway
		}
		return unifiedTransportFailure{
			kindStr: unifiedErrKindString(status, ue.Kind), status: status,
			canRetry: retry && !veto, penalize: false,
		}
	}

	var urlErr *url.Error
	if errors.As(terr, &urlErr) {
		if errors.Is(urlErr.Err, context.Canceled) {
			return unifiedTransportFailure{kindStr: "canceled", status: statusClientClosedRequest, canceled: true}
		}
		if errors.Is(urlErr.Err, context.DeadlineExceeded) || urlErr.Timeout() {
			return unifiedTransportFailure{kindStr: "timeout", status: http.StatusGatewayTimeout}
		}
		if isPreConnectError(urlErr.Err) {
			return unifiedTransportFailure{kindStr: "connect_error", status: http.StatusBadGateway, canRetry: true}
		}
		// 连接断开（EOF / reset）无法确认上游是否已执行，禁止盲目重放。
		return unifiedTransportFailure{kindStr: "transport_error", status: http.StatusBadGateway}
	}

	if isPreConnectError(terr) {
		return unifiedTransportFailure{kindStr: "connect_error", status: http.StatusBadGateway, canRetry: true}
	}
	// 渠道本地组包/参数错误（尚未发出 HTTP）属于请求级错误，不重试也不罚账号。
	lower := strings.ToLower(terr.Error())
	for _, marker := range []string{"parse ", "build ", "invalid json", "marshal ", "no access token"} {
		if strings.Contains(lower, marker) {
			return unifiedTransportFailure{kindStr: "client_error", status: http.StatusBadRequest}
		}
	}
	return unifiedTransportFailure{kindStr: "transport_error", status: http.StatusBadGateway}
}

func isPreConnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return !dnsErr.IsTimeout
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && strings.EqualFold(opErr.Op, "dial") && !opErr.Timeout() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host")
}

// unifiedStreamFailureAction 描述流式失败的处置：未提交时能否换候选，否则如何写错误。
type unifiedStreamFailureAction struct {
	canRetry     bool
	veto         bool
	status       int
	clientStatus int // 实际写给客户端的 HTTP 状态码（未提交非2xx时与 status 相同；已提交为 200）
	code         string
	kindStr      string
	penalize     bool
	rateLimit    bool
}

// classifyUnifiedStreamFailure 仅把分类明确可重试的流前错误判为可换候选。
func classifyUnifiedStreamFailure(ctx context.Context, streamErr error, errorPayload []byte, errorCode string) unifiedStreamFailureAction {
	if ctx != nil && ctx.Err() != nil {
		status := statusClientClosedRequest
		code := "client_canceled"
		kindStr := "canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status, code, kindStr = http.StatusGatewayTimeout, "upstream_timeout", "timeout"
		}
		return unifiedStreamFailureAction{status: status, code: code, kindStr: kindStr, veto: true}
	}
	if hasExplicitNoRetryDirective(errorPayload) {
		status := statusFromUnifiedCode(errorCode, http.StatusBadGateway)
		return unifiedStreamFailureAction{status: status, code: "upstream_error", kindStr: "stream_error", veto: true}
	}
	if streamErr != nil {
		var sec provider.StreamErrorClassifier
		if errors.As(streamErr, &sec) {
			kind := sec.Kind()
			st := 502
			if ke, ok := streamErr.(interface{ HTTPStatus() int }); ok {
				st = ke.HTTPStatus()
			}
			return classifyStreamKindAction(st, kind, nil)
		}
		var ue *provider.Error
		if errors.As(streamErr, &ue) {
			st := ue.Status
			if st < 400 {
				st = http.StatusBadGateway
			}
			return classifyStreamKindAction(st, ue.Kind, nil)
		}
		// 裸流错误（无分类）：已建立流后的读取失败执行状态不明，不换候选重放。
		return unifiedStreamFailureAction{status: http.StatusBadGateway, code: "upstream_error", kindStr: "stream_error"}
	}

	// 上游以 error 帧结束（Stream 返回 nil err）：按 error.code/message 中的固定分类字段判断。
	status, kind := classifyUnifiedErrorFrame(errorPayload, errorCode)
	return classifyStreamKindAction(status, kind, errorPayload)
}

func classifyStreamKindAction(status int, kind provider.ErrKind, body []byte) unifiedStreamFailureAction {
	if status < 400 {
		switch kind {
		case provider.ErrSoftRate:
			status = http.StatusTooManyRequests
		case provider.ErrHardCredit:
			status = http.StatusPaymentRequired
		case provider.ErrSessionDead:
			status = http.StatusUnauthorized
		case provider.ErrPromptTooLong, provider.ErrBadParams, provider.ErrClient, provider.ErrImageInvalid, provider.ErrContentBlocked:
			status = http.StatusBadRequest
		default:
			status = http.StatusBadGateway
		}
	}
	retry, veto := unifiedShouldRetry(nil, status, kind, body)
	code, _ := unifiedSafeErrorText(status, kind, "")
	return unifiedStreamFailureAction{
		canRetry: retry && !veto, veto: veto, status: status, code: code,
		kindStr: unifiedErrKindString(status, kind), penalize: kind != provider.ErrServer,
	}
}

func statusFromUnifiedCode(code string, fallback int) int {
	switch code {
	case "rate_limit_exceeded", "upstream_rate_limited":
		return http.StatusTooManyRequests
	case "context_length_exceeded", "invalid_request_error", "invalid_request":
		return http.StatusBadRequest
	case "insufficient_quota":
		return http.StatusPaymentRequired
	}
	if fallback < 400 {
		return http.StatusBadGateway
	}
	return fallback
}

func classifyUnifiedErrorFrame(raw []byte, code string) (int, provider.ErrKind) {
	lowerCode := strings.ToLower(code)
	if lowerCode == "rate_limit_exceeded" || lowerCode == "upstream_rate_limited" || lowerCode == "rate_limit_error" {
		return http.StatusTooManyRequests, provider.ErrSoftRate
	}
	if raw != nil {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if e, ok := obj["error"].(map[string]any); ok {
				c := strings.ToLower(strField(e, "code"))
				t := strings.ToLower(strField(e, "type"))
				switch c {
				case "rate_limit_exceeded", "upstream_rate_limited":
					return http.StatusTooManyRequests, provider.ErrSoftRate
				case "context_length_exceeded":
					return http.StatusBadRequest, provider.ErrPromptTooLong
				case "insufficient_quota":
					return http.StatusPaymentRequired, provider.ErrHardCredit
				case "content_filter":
					return http.StatusBadRequest, provider.ErrContentBlocked
				case "invalid_request_error", "invalid_request", "invalid_model":
					return http.StatusBadRequest, provider.ErrBadParams
				}
				if t == "rate_limit_error" {
					return http.StatusTooManyRequests, provider.ErrSoftRate
				}
				if t == "content_filter" {
					return http.StatusBadRequest, provider.ErrContentBlocked
				}
			}
		}
	}
	// 未知流内错误：归为 ErrClient 语义，不可自动重放（避免重放已执行的工具请求）。
	return http.StatusBadRequest, provider.ErrClient
}

// applyUnifiedPoolPenalty 按错误分类执行账号池惩罚，返回是否属于渠道/账号健康惩罚。
func (h *Handler) applyUnifiedPoolPenalty(rt *Runtime, acctUID, model string, kind provider.ErrKind, status int, body string) bool {
	if rt.SingleAccount {
		return false // R16/不变量22：单账号渠道不施加任何账号级惩罚，也不触发路由健康误罚
	}
	switch kind {
	case provider.ErrHardCredit:
		rt.Pool.Cooldown(acctUID, pool.CoolHard, h.cfg.HardCooldown, "insufficient quota")
		return true
	case provider.ErrSoftRate:
		_ = rt.Pool.CooldownModel(acctUID, model, h.softRateCooldown(body), "rate limit")
		return true
	case provider.ErrSessionDead:
		rt.Pool.Disable(acctUID, "session dead")
		return true
	case provider.ErrNotFound:
		rt.Pool.Cooldown(acctUID, pool.CoolSoft, h.cfg.SoftCooldown, "model not found")
		return false
	case provider.ErrWafBlock, provider.ErrAccountFault:
		rt.Pool.Cooldown(acctUID, pool.CoolSoft, h.cfg.SoftCooldown, kind.String())
		return true
	case provider.ErrModelBlocked:
		_ = rt.Pool.CooldownModel(acctUID, model, h.cfg.SoftCooldown, "model blocked")
		return false
	case provider.ErrContentBlocked, provider.ErrPromptTooLong, provider.ErrImageInvalid,
		provider.ErrBadParams, provider.ErrPassthrough:
		return false
	case provider.ErrServer:
		if rt.CountServerErrorAsAccountFault {
			rt.Pool.NoteError(acctUID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
		}
		return true
	default:
		if status >= 500 {
			rt.Pool.NoteError(acctUID, h.cfg.ErrThreshold, h.cfg.ErrCooldown)
			return true
		}
		// 4xx 请求级/参数类错误不得误罚真实账号。
		return false
	}
}

// unifiedRetryAfter 从限流错误解析合理的退避时长（上限 5 分钟）。
func (h *Handler) unifiedRetryAfter(status int, kind provider.ErrKind, body []byte) time.Duration {
	if status != http.StatusTooManyRequests && kind != provider.ErrSoftRate {
		return 0
	}
	d := h.softRateCooldown(string(body))
	if d <= 0 || d > 5*time.Minute {
		d = 30 * time.Second
	}
	return d
}

func unifiedSafeErrorText(status int, kind provider.ErrKind, reqID string) (string, string) {
	suffix := ""
	if reqID != "" {
		suffix = fmt.Sprintf(" (request_id: %s)", reqID)
	}
	switch kind {
	case provider.ErrContentBlocked:
		return "content_filter", "request content was rejected" + suffix
	case provider.ErrPromptTooLong:
		return "context_length_exceeded", "request exceeds model context length" + suffix
	case provider.ErrSoftRate:
		return "rate_limit_exceeded", "model rate limit reached" + suffix
	case provider.ErrHardCredit:
		return "insufficient_quota", "insufficient quota on candidate channels" + suffix
	case provider.ErrBadParams, provider.ErrClient, provider.ErrImageInvalid:
		return "invalid_request_error", "request parameters were rejected" + suffix
	case provider.ErrModelBlocked, provider.ErrNotFound:
		return "invalid_model", "model is not supported on the target provider" + suffix
	}
	if status == http.StatusGatewayTimeout {
		return "upstream_timeout", "upstream request timed out" + suffix
	}
	if status >= 400 && status < 500 {
		return "invalid_request_error", "request was rejected" + suffix
	}
	return "upstream_unavailable", "upstream service temporarily unavailable" + suffix
}

// sanitizeUnifiedJSON 清理响应对象顶层的供应商元信息，并把 model 统一改写为 clientModel。
// 不深入工具 parameters/schema/arguments 内部删字段，避免破坏名为 provider/model 的参数定义。
func sanitizeUnifiedJSON(obj map[string]any, clientModel, reqID string) map[string]any {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		switch k {
		case "model":
			if clientModel != "" {
				out[k] = clientModel
			} else {
				out[k] = v
			}
		case "owned_by", "upstream_id", "credit_rate", "gateway_hint", "provider":
			continue
		case "error":
			out[k] = sanitizeUnifiedErrorObj(v, reqID)
		case "choices":
			out[k] = sanitizeUnifiedChoices(v, clientModel, reqID)
		default:
			out[k] = v
		}
	}
	return out
}

func sanitizeUnifiedChoices(v any, clientModel, reqID string) any {
	list, ok := v.([]any)
	if !ok {
		return v
	}
	out := make([]any, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			out[i] = item
			continue
		}
		cp := make(map[string]any, len(m))
		for mk, mv := range m {
			switch mk {
			case "owned_by", "upstream_id", "credit_rate", "gateway_hint", "provider":
				continue
			case "model":
				if clientModel != "" {
					cp[mk] = clientModel
				} else {
					cp[mk] = mv
				}
			case "error":
				cp[mk] = sanitizeUnifiedErrorObj(mv, reqID)
			default:
				// delta/message/tool_calls/arguments 原样保留，不改工具参数与正文。
				cp[mk] = mv
			}
		}
		out[i] = cp
	}
	return out
}

func sanitizeUnifiedErrorObj(v any, reqID string) map[string]any {
	_, kind := classifyUnifiedErrorFrame(mustMarshalUnified(v), strFieldFromAny(v, "code"))
	if kind == provider.ErrSoftRate {
		return map[string]any{
			"message":    "upstream rate limit exceeded",
			"type":       "rate_limit_error",
			"code":       "upstream_rate_limited",
			"request_id": reqID,
		}
	}
	return map[string]any{
		"message":    "upstream stream interrupted",
		"type":       "upstream_error",
		"code":       "upstream_stream_error",
		"request_id": reqID,
	}
}

func mustMarshalUnified(v any) []byte {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func strFieldFromAny(v any, key string) string {
	if m, ok := v.(map[string]any); ok {
		return strField(m, key)
	}
	return ""
}

const (
	unifiedMaxPendingBytes = 256 << 10 // 未提交预缓冲上限（超出即提交已缓冲分片，避免无限缓冲）
	unifiedMaxFrameBytes   = 4 << 20   // 单个未闭合 SSE 帧尾部上限
)

// unifiedStreamBuffer 包装流式 ResponseWriter：
//   - 未向 dst 写出任何字节前不提交响应头；预缓冲内的小分片在首个正文帧时一起写出；
//   - 只有分类明确可重试且未提交的错误（Finish 时不写 dst）才能交给 dispatch 换候选；
//   - 非重试的最终失败在 Finish 统一写成非 2xx + request_id；
//   - 一旦 committed（已向 dst 写出内容），任何失败只补发一个脱敏 error 事件，绝不补 [DONE]、拼接或重放。
type unifiedStreamBuffer struct {
	dst         http.ResponseWriter
	clientModel string
	reqID       string

	committed   bool // 已向 dst 写出响应（200 流已建立）
	sawError    bool
	errSent     bool
	finished    bool
	wroteChoice bool
	errFrame    string
	errRaw      []byte
	errCode     string
	httpStatus  int
	errAction   *unifiedStreamFailureAction

	pending      []string
	pendingBytes int
	rawTail      string
	writeErr     error
	firstTime    time.Time
}

func newUnifiedStreamBuffer(dst http.ResponseWriter, clientModel, reqID string) *unifiedStreamBuffer {
	return &unifiedStreamBuffer{dst: dst, clientModel: clientModel, reqID: reqID}
}

func (b *unifiedStreamBuffer) Header() http.Header { return b.dst.Header() }

func (b *unifiedStreamBuffer) WriteHeader(code int) {
	// 只有真正向 dst 写出非错误内容时才提交 HTTP 200 头。
}

func (b *unifiedStreamBuffer) Flush() {
	if b.committed {
		if f, ok := b.dst.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func (b *unifiedStreamBuffer) firstContentLatency(fallbackStart time.Time) time.Duration {
	if !b.firstTime.IsZero() {
		return b.firstTime.Sub(fallbackStart)
	}
	return time.Since(fallbackStart)
}

func (b *unifiedStreamBuffer) writeFrameToDst(frame string) error {
	h := b.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	if _, err := b.dst.Write([]byte(frame + "\n\n")); err != nil {
		return err
	}
	if f, ok := b.dst.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

func (b *unifiedStreamBuffer) commitPending() error {
	if b.committed {
		return nil
	}
	b.committed = true
	b.httpStatus = http.StatusOK
	b.firstTime = time.Now()
	for _, frame := range b.pending {
		if err := b.writeFrameToDst(frame); err != nil {
			return err
		}
	}
	b.pending = nil
	b.pendingBytes = 0
	return nil
}

func (b *unifiedStreamBuffer) emitSanitizedError() error {
	if b.errSent || b.errFrame == "" {
		return nil
	}
	if err := b.writeFrameToDst(b.errFrame); err != nil {
		return err
	}
	b.errSent = true
	return nil
}

func (b *unifiedStreamBuffer) processPayload(payload string, partial bool, streamErr error) (string, error) {
	p := strings.TrimSpace(payload)
	if p == "" {
		return "", nil
	}
	if p == "[DONE]" {
		return "", nil
	}
	if b.sawError {
		// 已见错误帧后忽略后续分片与重复错误，保证最终只暴露一个失败事件。
		return "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(p), &obj); err != nil {
		if partial && streamErr != nil {
			return "", nil // 断流产生的半帧由 streamErr 统一收口
		}
		return "", fmt.Errorf("invalid upstream sse payload")
	}
	if ev, ok := obj["error"]; ok && ev != nil {
		b.sawError = true
		safe := map[string]any{"error": sanitizeUnifiedErrorObj(ev, b.reqID)}
		if raw, err := json.Marshal(safe); err == nil {
			b.errFrame = "data: " + string(raw)
		}
		errMap, _ := ev.(map[string]any)
		b.errCode = strField(errMap, "code")
		b.errRaw = []byte(p)
		return "", nil // 错误帧统一由 Finish 收口：未提交则写非2xx或重试，已提交则只补发一次脱敏 error 事件
	}

	clean := sanitizeUnifiedJSON(obj, b.clientModel, b.reqID)
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", err
	}
	frame := "data: " + string(raw)
	hasContent := false
	if ch, ok := obj["choices"].([]any); ok && len(ch) > 0 {
		for _, ci := range ch {
			cm, ok := ci.(map[string]any)
			if !ok {
				continue
			}
			if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
				hasContent = true
			}
			if dm, ok := cm["delta"].(map[string]any); ok {
				if s, _ := dm["content"].(string); s != "" {
					hasContent = true
				}
				if s, _ := dm["reasoning_content"].(string); s != "" {
					hasContent = true
				}
				if tc, ok := dm["tool_calls"].([]any); ok && len(tc) > 0 {
					hasContent = true
				}
			}
		}
	}
	if b.committed {
		if err := b.writeFrameToDst(frame); err != nil {
			return "", err
		}
		return "", nil
	}
	if hasContent {
		// 首个含实际正文/工具/结束原因的帧：连同预缓冲 role 分片一起提交。
		b.wroteChoice = true
		b.pending = append(b.pending, frame)
		b.pendingBytes += len(frame)
		return "", b.commitPending()
	}
	// 纯元信息帧（如仅 usage 的尾帧）：短暂持有到 Finish，避免空流误判已输出正文。
	b.pending = append(b.pending, frame)
	b.pendingBytes += len(frame)
	if b.pendingBytes > unifiedMaxPendingBytes {
		return "", b.commitPending()
	}
	return "", nil
}

func (b *unifiedStreamBuffer) consumeFrame(frame string, partial bool, streamErr error) error {
	trimmed := strings.TrimSpace(frame)
	if trimmed == "" {
		return nil
	}
	var payload strings.Builder
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, ":") {
			continue // SSE 注释/心跳
		}
		if strings.HasPrefix(line, "data:") {
			if payload.Len() > 0 {
				payload.WriteString("\n")
			}
			payload.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if payload.Len() == 0 {
		return nil
	}
	out, err := b.processPayload(payload.String(), partial, streamErr)
	if err != nil {
		return err
	}
	if out != "" && b.committed {
		return b.writeFrameToDst(out)
	}
	return nil
}

func (b *unifiedStreamBuffer) Write(p []byte) (int, error) {
	if b.finished {
		return len(p), nil
	}
	if len(b.rawTail)+len(p) > unifiedMaxFrameBytes {
		b.rawTail = ""
		return 0, fmt.Errorf("upstream sse frame exceeds limit")
	}
	data := b.rawTail + string(p)
	norm := strings.ReplaceAll(data, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	parts := strings.Split(norm, "\n\n")
	b.rawTail = parts[len(parts)-1]
	for _, frame := range parts[:len(parts)-1] {
		if err := b.consumeFrame(frame, false, nil); err != nil {
			if b.writeErr == nil {
				b.writeErr = err
			}
			if b.committed {
				// 已提交流中的坏帧不立即中断渠道写出，留给 Finish 统一发一个脱敏错误帧。
				return len(p), nil
			}
			return 0, err
		}
	}
	return len(p), nil
}

// Finish 在 Stream 返回后收口残余缓冲或流内失败收尾。
// 返回的 action 非 nil 且 canRetry=true 时，保证 dst 未被写入任何响应字节，调用方可安全重试。
func (b *unifiedStreamBuffer) Finish(streamErr error) *unifiedStreamFailureAction {
	if b.finished {
		if b.errAction != nil {
			return b.errAction
		}
		if b.sawError || streamErr != nil {
			return &unifiedStreamFailureAction{status: http.StatusBadGateway, code: "upstream_error", kindStr: "stream_error"}
		}
		return nil
	}
	b.finished = true

	var consumeErr error
	if tail := strings.TrimRight(b.rawTail, "\r"); tail != "" {
		// 已换行结尾的完整帧，或无换行但完整 JSON 的末帧尝试解析；残缺尾帧交由错误收口处理。
		if b.rawTail[len(b.rawTail)-1] == '\n' {
			consumeErr = b.consumeFrame(tail, true, streamErr)
		} else if !b.sawError && streamErr == nil && strings.HasPrefix(strings.TrimSpace(tail), "data:") {
			if err := b.consumeFrame(tail, false, nil); err != nil {
				consumeErr = err
			}
		}
	}
	b.rawTail = ""
	if b.writeErr != nil {
		consumeErr = b.writeErr
	}
	if consumeErr != nil && !b.committed {
		streamErr = consumeErr
	}
	if streamErr != nil || consumeErr != nil {
		b.sawError = true
	}

	// 1) 已提交 200 内容：绝不重放、绝不发 [DONE]，最多一个脱敏错误事件。
	if b.committed {
		if b.sawError {
			if b.errFrame == "" {
				safe := map[string]any{"error": sanitizeUnifiedErrorObj(nil, b.reqID)}
				if raw, err := json.Marshal(safe); err == nil {
					b.errFrame = "data: " + string(raw)
				}
			}
			_ = b.emitSanitizedError()
			finishErr := streamErr
			if finishErr == nil {
				finishErr = consumeErr
			}
			act := classifyUnifiedStreamFailure(context.Background(), finishErr, b.errRaw, b.errCode)
			act.canRetry = false // 已提交绝不重放
			act.clientStatus = http.StatusOK
			if act.status < 400 {
				act.status = http.StatusBadGateway
			}
			if act.kindStr == "" {
				act.kindStr = "stream_error"
			}
			if act.code == "" {
				act.code = "upstream_error"
			}
			b.errAction = &act
			return &act
		}
		_ = b.writeFrameToDst("data: [DONE]")
		if b.httpStatus == 0 {
			b.httpStatus = http.StatusOK
		}
		return nil
	}

	// 2) 未向客户端提交任何响应：只给分类明确可重试的错误返回重试决策，其余统一非 2xx。
	if b.sawError || streamErr != nil {
		act := classifyUnifiedStreamFailure(context.Background(), streamErr, b.errRaw, b.errCode)
		if act.canRetry && !act.veto {
			b.errAction = &act
			return &act
		}
		status := act.status
		if status < 400 {
			status = http.StatusBadGateway
		}
		code := act.code
		if code == "" {
			code = "upstream_error"
		}
		_, msg := unifiedSafeErrorText(status, kindForCode(code), b.reqID)
		b.httpStatus = status
		writeUnifiedError(b.dst, status, code, msg, b.reqID)
		act.status = status
		act.code = code
		act.canRetry = false
		b.errAction = &act
		return &act
	}

	// 3) 空流（无任何有效 choice、无错误帧、无错误返回）：明确按失败非 2xx 收口。
	if !b.wroteChoice {
		b.httpStatus = http.StatusBadGateway
		msg := fmt.Sprintf("upstream returned an empty stream (request_id: %s)", b.reqID)
		writeUnifiedError(b.dst, http.StatusBadGateway, "upstream_empty_stream", msg, b.reqID)
		act := unifiedStreamFailureAction{status: http.StatusBadGateway, code: "upstream_empty_stream", kindStr: "stream_error"}
		b.errAction = &act
		return &act
	}

	// 仅收到 role-only 等空增量帧后 EOF：同样属于未产生任何回答内容的空流，不能伪装成 200 成功。
	b.httpStatus = http.StatusBadGateway
	msg := fmt.Sprintf("upstream returned an empty stream (request_id: %s)", b.reqID)
	writeUnifiedError(b.dst, http.StatusBadGateway, "upstream_empty_stream", msg, b.reqID)
	act := unifiedStreamFailureAction{status: http.StatusBadGateway, code: "upstream_empty_stream", kindStr: "stream_error"}
	b.errAction = &act
	return &act
}

func kindForCode(code string) provider.ErrKind {
	switch code {
	case "rate_limit_exceeded":
		return provider.ErrSoftRate
	case "context_length_exceeded":
		return provider.ErrPromptTooLong
	case "insufficient_quota":
		return provider.ErrHardCredit
	case "content_filter":
		return provider.ErrContentBlocked
	case "invalid_request_error":
		return provider.ErrBadParams
	}
	return provider.ErrServer
}
