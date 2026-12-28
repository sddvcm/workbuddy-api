package server

// 统一模型请求调度：仅在每次请求开始的 unified 快照为 true 时进入。
// 旧模式路径（chatCompletions 其余部分）完全保持原有行为不变。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/ledger"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/routing"
	"workbuddy-api/internal/session"
	statsEngine "workbuddy-api/internal/stats"
)

const defaultUnifiedUpstreamTimeout = 120 * time.Second

// unifiedCandidate 同一渠道+上游模型的一条可调度候选。
type unifiedCandidate struct {
	kind  provider.Kind
	rt    *Runtime
	model string // 上游原始 Model ID（保留原始大小写）
	info  provider.ModelInfo
	rate  float64
	price bool
}

func newUnifiedRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "req-" + hex.EncodeToString(b[:])
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
	return "req-" + hex.EncodeToString(sum[:12])
}

func callerScope(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if raw == "" {
		return "anon"
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func hasChannelPrefix(model string) bool {
	i := strings.IndexByte(model, '/')
	if i <= 0 {
		return false
	}
	_, ok := knownProviderKind(strings.ToLower(strings.TrimSpace(model[:i])))
	return ok
}

// unifiedRequirements 从 Chat 请求体提取本次请求所需的能力与参数约束。
type unifiedRequirements struct {
	tools    bool
	images   bool
	effort   string
	needReas bool
	maxOut   int64 // max_tokens / max_completion_tokens（>0 生效）
	ctxLen   int64 // 客户端显式 context_length / context_window 提示（>0 生效）
}

func positiveInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int64(n), true
		}
	case int64:
		if n > 0 {
			return n, true
		}
	case int:
		if n > 0 {
			return int64(n), true
		}
	}
	return 0, false
}

func extractUnifiedRequirements(body []byte) unifiedRequirements {
	var req unifiedRequirements
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil {
		return req
	}
	if tools, ok := obj["tools"].([]any); ok && len(tools) > 0 {
		req.tools = true
	}
	if tc, ok := obj["tool_choice"]; ok {
		switch v := tc.(type) {
		case string:
			if v != "" && v != "none" {
				req.tools = true
			}
		case map[string]any:
			if len(v) > 0 {
				req.tools = true
			}
		}
	}
	if eff, ok := obj["reasoning_effort"].(string); ok {
		eff = canonicalEffort(eff)
		if eff != "" {
			req.effort = eff
			if eff != "none" && eff != "off" {
				req.needReas = true
			}
		}
	}
	if th, ok := obj["thinking"]; ok && th != nil {
		if tm, ok := th.(map[string]any); ok {
			typ, _ := tm["type"].(string)
			if !strings.EqualFold(typ, "disabled") && typ != "" {
				req.needReas = true
			}
		} else if thBool, ok := th.(bool); ok && thBool {
			req.needReas = true
		}
	}
	// max_completion_tokens 优先级高于 max_tokens（与 OpenAI 语义一致：显式新字段覆盖旧字段）。
	if n, ok := positiveInt64(obj["max_completion_tokens"]); ok {
		req.maxOut = n
	} else if n, ok := positiveInt64(obj["max_tokens"]); ok {
		req.maxOut = n
	}
	for _, k := range []string{"context_length", "context_window"} {
		if n, ok := positiveInt64(obj[k]); ok {
			if n > req.ctxLen {
				req.ctxLen = n
			}
		}
	}
	if msgs, ok := obj["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if parts, ok := mm["content"].([]any); ok {
				for _, p := range parts {
					pm, ok := p.(map[string]any)
					if !ok {
						continue
					}
					switch strings.ToLower(strField(pm, "type")) {
					case "image_url", "image", "input_image":
						req.images = true
					}
				}
			}
		}
	}
	return req
}

func strField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// infoHasEffort 判断模型是否明确支持请求的推理档位（或泛推理开关）。
func infoHasEffort(mi provider.ModelInfo, effort string) bool {
	if len(mi.ReasoningEfforts) > 0 {
		if effort == "" {
			return true
		}
		for _, e := range mi.ReasoningEfforts {
			if strings.EqualFold(strings.TrimSpace(e), effort) {
				return true
			}
		}
		return false // 明确声明了档位表，但不含所请求档位
	}
	if effort == "" {
		return mi.SupportsReasoning
	}
	// 未声明档位列表：支持推理且请求的是常规档（low/medium/high），可视为未明确排除；
	// minimal/max/ultra/xhigh 等非通用档位不能靠猜。
	switch effort {
	case "low", "medium", "high", "auto":
		return mi.SupportsReasoning
	}
	return false
}

// explicitCapabilityMatch 逐项判定已知能力字段是否满足请求。
// 对于能力元数据为「未知」的项（SupportsTools=false 但无显式不支持标记），
// 调用方通过 itemCapabilityVerdict 区分「明确不满足」与「未知可尝试」。
func explicitCapabilityMatch(mi provider.ModelInfo, req unifiedRequirements) bool {
	return itemCapabilityVerdict(mi, req) == capFitYes
}

type capFit int

const (
	capFitUnknown capFit = iota // 元数据未声明该能力，不视为明确不支持
	capFitYes                   // 元数据明确满足
	capFitNo                    // 元数据明确不满足
)

func mergeCapFit(a, b capFit) capFit {
	if a == capFitNo || b == capFitNo {
		return capFitNo
	}
	if a == capFitYes && b == capFitYes {
		return capFitYes
	}
	if a == capFitYes || b == capFitYes {
		// 部分明确满足、部分未知：不算全量明确匹配。
		return capFitUnknown
	}
	return capFitUnknown
}

func itemCapabilityVerdict(mi provider.ModelInfo, req unifiedRequirements) capFit {
	verdict := capFitYes
	if req.tools {
		// SupportsTools/SupportsImages 等 bool 只在 true 时表示「已确认支持」，
		// false 仅表示未声明/未知；ContextFromAPI 只说明上下文长度来源，
		// 不能据此把缺失的能力字段当成「明确不支持」。
		if mi.SupportsTools {
			verdict = mergeCapFit(verdict, capFitYes)
		} else {
			verdict = mergeCapFit(verdict, capFitUnknown)
		}
	}
	if req.images {
		if mi.SupportsImages {
			verdict = mergeCapFit(verdict, capFitYes)
		} else {
			verdict = mergeCapFit(verdict, capFitUnknown)
		}
	}
	if req.effort != "" || req.needReas {
		fit := effortCapabilityVerdict(mi, req.effort, req.needReas)
		if fit == capFitNo {
			return capFitNo
		}
		verdict = mergeCapFit(verdict, fit)
	}
	// 输出上限与上下文档位：已知超限一律排除（不受 ContextFromAPI 标记影响）。
	if req.maxOut > 0 && mi.MaxTokens > 0 && req.maxOut > mi.MaxTokens {
		return capFitNo
	}
	if req.ctxLen > 0 && mi.ContextWindow > 0 && req.ctxLen > mi.ContextWindow {
		return capFitNo
	}
	return verdict
}

func (h *Handler) unifiedCandidatesFor(clientModel string, req unifiedRequirements) (string, []unifiedCandidate) {
	pub := PublicModelID("", clientModel)
	if pub == "" {
		return "", nil
	}
	var group *unifiedModelGroup
	for _, g := range h.unifiedCatalogCached() {
		if g.publicID == pub {
			group = g
			break
		}
	}
	if group == nil {
		return pub, nil
	}
	var all []unifiedCandidate
	seen := map[string]bool{}
	anyDeclaresEffort := false
	for _, it := range group.items {
		if len(it.info.ReasoningEfforts) > 0 {
			anyDeclaresEffort = true
			break
		}
	}
	for _, it := range group.items {
		key := string(it.kind) + "\x00" + it.info.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		if it.rt == nil || it.rt.Pool == nil || it.rt.Upstream == nil || it.info.ID == "" {
			continue
		}
		rate, priced := 0.0, false
		if h.cfg.ModelRate != nil {
			rate, priced = h.cfg.ModelRate(it.kind, it.info.ID)
		}
		all = append(all, unifiedCandidate{
			kind: it.kind, rt: it.rt, model: it.info.ID,
			info: it.info, rate: rate, price: priced,
		})
	}
	// 逐项能力筛选：
	// 1. 先从候选池中硬剔除「明确不满足」的项（超限 MaxTokens/ContextWindow、明确声明但不含的档位）。
	// 2. 剩余候选中，若有显式全满足（capFitYes）则只用 capFitYes；否则保留元数据未知的候选（保护 DSH 工具路径）。
	// 3. 若全部候选被「明确不满足」剔除（如无档位表但显式 ContextFromAPI 声明不支持某档位），返回空而不是全量回退。
	_, reqPositiveEffort := orderedEffortRank[req.effort]
	var notRejected, matched []unifiedCandidate
	for _, c := range all {
		// 版本内已有模型声明档表时，显式正向档位请求不落未声明档表的渠道（绝不猜档）。
		if reqPositiveEffort && len(c.info.ReasoningEfforts) == 0 && anyDeclaresEffort {
			continue
		}
		switch itemCapabilityVerdict(c.info, req) {
		case capFitNo:
			continue
		case capFitYes:
			notRejected = append(notRejected, c)
			matched = append(matched, c)
		default:
			notRejected = append(notRejected, c)
		}
	}
	if len(matched) > 0 {
		return pub, matched
	}
	return pub, notRejected
}

func unifiedSessionKey(r *http.Request, body []byte, sessEnabled bool) string {
	if !sessEnabled {
		return ""
	}
	sk := session.ExtractKey(body)
	if sk == "" {
		return ""
	}
	return callerScope(r) + "|" + sk
}

func (h *Handler) chatCompletionsUnified(w http.ResponseWriter, r *http.Request, body []byte, clientModel string, stream bool) {
	start := time.Now()
	reqID := newUnifiedRequestID()
	w.Header().Set("X-Request-ID", reqID)

	// 全请求共用截止时间：从外层请求入口开始计一次，覆盖所有重试/刷新/流式读取；不叠加每轮时限。
	timeout := h.cfg.UpstreamTimeout
	if timeout <= 0 {
		timeout = defaultUnifiedUpstreamTimeout
	}
	ctx := r.Context()
	var cancel context.CancelFunc
	if r.Context().Err() != nil {
		// 客户端进入 handler 前已取消，绝不向上游发起任何请求。
		return
	}
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	r = r.WithContext(ctx)

	mode := "非流"
	if stream {
		mode = "流"
	}
	var statRow statsEngine.ReqRow
	statRow.RequestID = reqID
	statRow.Model = clientModel
	statRow.Mode = mode

	requirements := extractUnifiedRequirements(body)
	attempts := make([]statsEngine.RouteAttempt, 0, h.cfg.MaxRotate)
	overallSuccess := false
	sw := &statWriter{ResponseWriter: w, start: start}
	w = sw

	requestedEffort, _ := knownRouteEffort(requirements.effort)
	recordAttempt := func(a statsEngine.RouteAttempt, eff string) {
		a.RequestedEffort = requestedEffort
		a.EffectiveEffort = eff
		attempts = append(attempts, a)
	}

	// statStatus 在 defer 收口前确定；避免旧逻辑把失败流 statRow.Status=0 重置成 200。
	defer func() {
		now := time.Now()
		statRow.Time = now.Format("01-02 15:04:05")
		statRow.TTFBMs = sw.ttfbMs
		statRow.TotalSec = now.Sub(start).Seconds()
		if statRow.Status == 0 {
			if overallSuccess {
				statRow.Status = http.StatusOK
			} else if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
				statRow.Status = statusClientClosedRequest
			} else {
				statRow.Status = http.StatusBadGateway
			}
		}
		if !overallSuccess && statRow.Status < 400 {
			statRow.Status = http.StatusBadGateway
		}
		if h.stats != nil {
			h.stats.AddRequestRow(statRow)
			h.stats.RecordRoute(reqID, clientModel, attempts, overallSuccess)
		}
	}()

	// 1) 显式 channel/model（含倍率后缀）：只走指定渠道，绝不跨供应商故障切换。
	// 2) 统一版本名：只在公开目录同版本候选间路由，绝不因默认渠道改投其他版本。
	pinned := hasChannelPrefix(clientModel)
	var (
		publicModelKey string
		candidates     []unifiedCandidate
		respModelName  string
	)
	if pinned {
		rt, model, err := h.runtimeForModel(clientModel)
		if err != nil {
			statRow.Status = http.StatusBadRequest
			writeUnifiedError(w, http.StatusBadRequest, "invalid_model", "requested model channel is not available", reqID)
			return
		}
		rate, priced := 0.0, false
		if h.cfg.ModelRate != nil {
			rate, priced = h.cfg.ModelRate(rt.Kind, model)
		}
		publicModelKey = rt.Kind.String() + "/" + PublicModelID(rt.Kind, model)
		candidates = []unifiedCandidate{{kind: rt.Kind, rt: rt, model: model, info: provider.ModelInfo{ID: model}, rate: rate, price: priced}}
		respModelName = PublicModelID("", model)
	} else {
		var pub string
		pub, candidates = h.unifiedCandidatesFor(clientModel, requirements)
		if len(candidates) == 0 {
			statRow.Status = http.StatusBadRequest
			writeUnifiedError(w, http.StatusBadRequest, "invalid_request", "no candidate channel satisfies the requested model parameters", reqID)
			return
		}
		publicModelKey = pub
		respModelName = pub
	}

	sessKey := unifiedSessionKey(r, body, h.cfg.SessionEnabled)
	maxRotate := h.cfg.MaxRotate
	if maxRotate <= 0 {
		maxRotate = 3
	}
	router := h.unifiedBalanceRouter()
	excluded := make(map[*pool.Pool]map[string]bool)
	excludedKinds := make(map[provider.Kind]bool)

	var lastStatus int
	var lastKind string
	var lastRetryAfter time.Duration

	writeUpstreamFailure := func(status int, code, msg string) {
		if status < 400 {
			status = http.StatusBadGateway
		}
		if sw.written {
			// 已写过响应头（例如已提交 200 或先前已写错误）：只同步内部统计，不重复写。
			if statRow.Status == 0 || status >= 400 {
				statRow.Status = status
			}
			return
		}
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			// 客户端主动断开且尚未向客户端写出响应：仅更新内部统计，不尝试写错误体。
			statRow.Status = statusClientClosedRequest
			return
		}
		statRow.Status = status
		if lastRetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((lastRetryAfter+time.Second-1)/time.Second)))
		}
		writeUnifiedError(w, status, code, msg, reqID)
	}

	recordCancel := func(pick routing.Pick, acct *auth.Auth, lat time.Duration) {
		router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
		kindStr := "canceled"
		st := statusClientClosedRequest
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			kindStr, st = "timeout", http.StatusGatewayTimeout
			// 总超时尚未向客户端提交响应时明确写一次 504（带 reqID）；已提交绝不重写。
			if !sw.written {
				writeUpstreamFailure(http.StatusGatewayTimeout, "upstream_timeout",
					"upstream request deadline exceeded (request_id: "+reqID+")")
			} else {
				statRow.Status = http.StatusGatewayTimeout
			}
		} else {
			statRow.Status = statusClientClosedRequest
		}
		recordAttempt(statsEngine.RouteAttempt{
			Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
			Kind: kindStr, Status: st, DurationMS: lat.Milliseconds(),
		}, "")
	}

	callChatStream := func(rt *Runtime, acct *auth.Auth, upstreamBody []byte) (io.ReadCloser, int, []byte, error) {
		if ctx.Err() != nil {
			return nil, 0, nil, ctx.Err()
		}
		if cs, ok := rt.Upstream.(provider.ContextChatStreamer); ok {
			return cs.ChatStreamContext(ctx, acct, upstreamBody)
		}
		// 兼容只实现 ChatStream 的旧 mock/上游：同步调用，不额外派生无法保证退出的
		// goroutine（旧实现取消时除了阻塞的发送方，还会永久多挂一个 <-ch 回收 goroutine）。
		return rt.Upstream.ChatStream(acct, upstreamBody)
	}

	// 每轮循环最多调用一次 ChatStream，且排除已试 UID，保证候选有限必然收敛。
	for iter := 0; iter < maxRotate; iter++ {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				writeUpstreamFailure(http.StatusGatewayTimeout, "upstream_timeout", "upstream request deadline exceeded")
			} else {
				statRow.Status = statusClientClosedRequest
			}
			return
		}

		filtered := make([]routing.Candidate, 0, len(candidates))
		for _, c := range candidates {
			if !pinned && excludedKinds[c.kind] {
				continue
			}
			filtered = append(filtered, routing.Candidate{
				Kind: c.kind, Model: c.model, Pool: c.rt.Pool,
				Rate: c.rate, Priced: c.price,
			})
		}
		if len(filtered) == 0 {
			break
		}

		pick, ok := router.Begin(publicModelKey, sessKey, filtered, excluded)
		if !ok {
			break
		}
		rt := h.cfg.Runtimes[pick.Kind]
		if rt == nil || rt.Upstream == nil || rt.Pool == nil {
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: time.Millisecond})
			markExcluded(excluded, pick.Pool, pick.UID)
			continue
		}
		acct := pick.Pool.AuthByUID(pick.UID)
		if acct == nil {
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false})
			markExcluded(excluded, pick.Pool, pick.UID)
			continue
		}

		attemptStart := time.Now()
		// 每次尝试都从原始请求 body 与目标渠道+原始模型档表重新计算档位，不基于上次改写结果。
		mi, miKnown := h.unifiedEffortModelInfo(rt, pick.Kind, pick.Model, pinned, candidates)
		targetEffort, rewriteEffort := "", false
		if miKnown {
			targetEffort, rewriteEffort = resolveUpstreamEffort(mi, requirements.effort)
		}
		// 只有明确匹配或明确换档才确认有效档位；找到模型但无可用档表时请求原值透传，
		// 上游真实生效档位未知，EffectiveEffort 留空（页面显示“未确认”）。
		effectiveForAttempt := ""
		if rewriteEffort {
			effectiveForAttempt, _ = knownRouteEffort(targetEffort)
		} else if miKnown && len(mi.ReasoningEfforts) > 0 {
			if rawEff, ok := knownRouteEffort(requirements.effort); ok {
				if effortSetContains(mi.ReasoningEfforts, rawEff) {
					effectiveForAttempt = rawEff
				}
			}
		}

		// token 过期先刷新（401 自愈与落盘）；单账号渠道不施加任何账号级惩罚。
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if ctx.Err() != nil {
				recordCancel(pick, acct, time.Since(attemptStart))
				return
			}
			if rerr := rt.Upstream.RefreshToken(acct); rerr != nil {
				lat := time.Since(attemptStart)
				if ctx.Err() != nil {
					recordCancel(pick, acct, lat)
					return
				}
				if !rt.SingleAccount {
					var ue *provider.Error
					if errors.As(rerr, &ue) && ue.Kind == provider.ErrSessionDead {
						rt.Pool.Disable(acct.UID, "refresh session dead")
					} else {
						rt.Pool.Cooldown(acct.UID, pool.CoolErr, h.cfg.ErrCooldown, "refresh failed")
					}
				}
				router.Finish(pick, routing.Outcome{Success: false, Penalize: !rt.SingleAccount, Latency: lat})
				markExcluded(excluded, pick.Pool, pick.UID)
				// 刷新认证失败时尚未向上游发送请求，不记录有效档位。
				recordAttempt(statsEngine.RouteAttempt{
					Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
					Kind: "auth_error", Status: http.StatusUnauthorized, DurationMS: lat.Milliseconds(),
				}, "")
				lastStatus, lastKind = http.StatusUnauthorized, "auth_error"
				continue
			}
			if serr := acct.SaveAtomic(); serr != nil {
				log.Printf("unified route token save failed platform=%s err=%v", rt.Kind, serr)
			}
		}
		if ctx.Err() != nil {
			recordCancel(pick, acct, time.Since(attemptStart))
			return
		}

		upstreamBody, err := rewriteModelWithEffort(body, pick.Model, targetEffort)
		if err != nil {
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: time.Since(attemptStart)})
			statRow.Status = http.StatusBadRequest
			writeUnifiedError(w, http.StatusBadRequest, "invalid_request", "request body could not be prepared", reqID)
			return
		}

		rt.Pool.NotifyUsed(acct.UID)
		rc, status, respBody, terr := callChatStream(rt, acct, upstreamBody)
		lat := time.Since(attemptStart)

		// 客户端取消（非全请求超时）：绝不换候选重放，记录非成功。
		if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
			if rc != nil {
				_ = rc.Close()
			}
			recordCancel(pick, acct, lat)
			return
		}

		// --- 传输层/超时错误：只有连接建立前明确安全失败才可换候选 ---
		if terr != nil {
			if rc != nil {
				_ = rc.Close()
			}
			tf := classifyUnifiedTransportError(ctx, terr, respBody)
			if tf.canceled || (ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled)) {
				recordCancel(pick, acct, lat)
				return
			}
			if tf.kindStr == "connect_error" {
				// 连接建立前失败，请求未送达上游。
				effectiveForAttempt = ""
			}
			if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
				recordAttempt(statsEngine.RouteAttempt{
					Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
					Kind: "timeout", Status: http.StatusGatewayTimeout, DurationMS: lat.Milliseconds(),
				}, effectiveForAttempt)
				writeUpstreamFailure(http.StatusGatewayTimeout, "upstream_timeout", "upstream request deadline exceeded")
				return
			}
			penalize := !rt.SingleAccount && tf.penalize
			router.Finish(pick, routing.Outcome{Success: false, Penalize: penalize, Latency: lat})
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: tf.kindStr, Status: tf.status, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			statRow.Status = tf.status
			lastStatus, lastKind = tf.status, tf.kindStr
			if !tf.canRetry {
				// 发送后超时或断连执行状态不明：禁止盲目重放，也不罚真实账号。
				st := tf.status
				if st < 400 {
					st = http.StatusBadGateway
				}
				code, msg := unifiedSafeErrorText(st, provider.ErrServer, reqID)
				if st == http.StatusGatewayTimeout {
					code, msg = "upstream_timeout", "upstream request timed out (request_id: "+reqID+")"
				}
				writeUpstreamFailure(st, code, msg)
				return
			}
			// 连接建立前失败（如 connection refused / DNS）：安全换候选。
			markExcluded(excluded, pick.Pool, pick.UID)
			excludedKinds[pick.Kind] = true
			continue
		}
		if ctx.Err() != nil {
			if rc != nil {
				_ = rc.Close()
			}
			recordCancel(pick, acct, lat)
			return
		}
		if rc == nil && status < 400 {
			status = http.StatusBadGateway
			respBody = []byte(`{"error":"empty upstream body"}`)
		}

		// --- 上游 HTTP 错误 ---
		if status >= 400 {
			if rc != nil {
				_ = rc.Close()
			}
			errKind := rt.Upstream.Classify(status, string(respBody))
			penalize := h.applyUnifiedPoolPenalty(rt, acct.UID, pick.Model, errKind, status, string(respBody))
			retryAfter := h.unifiedRetryAfter(status, errKind, respBody)
			retry, veto := unifiedShouldRetry(ctx, status, errKind, respBody)
			router.Finish(pick, routing.Outcome{
				Success: false, Penalize: penalize, Latency: lat, RetryAfter: retryAfter,
			})
			markExcluded(excluded, pick.Pool, pick.UID)
			kindStr := unifiedErrKindString(status, errKind)
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: kindStr, Status: status, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			lastStatus, lastKind, lastRetryAfter = status, kindStr, retryAfter
			statRow.Status = status

			if !retry || veto {
				if ctx.Err() != nil {
					recordCancel(pick, acct, time.Since(attemptStart))
					return
				}
				code, msg := unifiedSafeErrorText(status, errKind, reqID)
				writeUpstreamFailure(status, code, msg)
				return
			}
			if status >= 500 || errKind == provider.ErrServer {
				excludedKinds[pick.Kind] = true
			}
			continue
		}

		// --- 上游 200：进入非流聚合或流式转发 ---
		if !stream {
			resp, aerr := rt.Upstream.Aggregate(rc, respModelName)
			_ = rc.Close()
			lat = time.Since(attemptStart)
			if ctx.Err() != nil {
				recordCancel(pick, acct, lat)
				return
			}
			if aerr != nil || resp == nil {
				router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
				recordAttempt(statsEngine.RouteAttempt{
					Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
					Kind: "upstream_parse", Status: http.StatusBadGateway, DurationMS: lat.Milliseconds(),
				}, effectiveForAttempt)
				writeUpstreamFailure(http.StatusBadGateway, "upstream_parse", "upstream response could not be completed (request_id: "+reqID+")")
				return
			}
			if ev, hasErr := resp["error"]; hasErr && ev != nil {
				router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
				recordAttempt(statsEngine.RouteAttempt{
					Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
					Kind: "upstream_error", Status: http.StatusBadGateway, DurationMS: lat.Milliseconds(),
				}, effectiveForAttempt)
				writeUpstreamFailure(http.StatusBadGateway, "upstream_error", "upstream request failed (request_id: "+reqID+")")
				return
			}
			// 统一响应脱敏：model 改写 + 去除 provider/owned_by/gateway_hint 等元信息，保留工具参数与正文。
			clean := sanitizeUnifiedJSON(resp, respModelName, reqID)
			router.Finish(pick, routing.Outcome{
				Success: true, Penalize: false, Latency: lat, Credit: usageCredit(respUsage(clean)),
			})
			rt.Pool.NoteSuccess(acct.UID)
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: "ok", Status: http.StatusOK, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			overallSuccess = true
			u := respUsage(clean)
			pt, ct, src := usageTokens(u)
			if h.ledger != nil {
				h.ledger.AppendUsage(ledger.UsageEntry{Ch: rt.Kind.String(), UID: acct.UID,
					Model: pick.Model, PT: pt, CT: ct, Src: src})
			}
			writeJSON(sw, http.StatusOK, clean)
			statRow.Status = http.StatusOK
			statRow.Credit = usageCredit(u)
			statRow.Tok = ct
			if h.stats != nil {
				gen := time.Since(start).Seconds() - float64(sw.ttfbMs)/1000
				h.stats.AddUsage(rt.Kind.String()+"/"+pick.Model, pt, ct, usageCredit(u), sw.ttfbMs, gen, time.Now())
			}
			return
		}

		// 流式：缓冲层只在未向 dst 写出任何响应且分类明确可重试时允许换候选；
		// 一旦已向客户端提交 200 内容，绝不重放/拼接/补 [DONE]，只发一个脱敏错误帧并记失败。
		bw := newUnifiedStreamBuffer(w, respModelName, reqID)
		usage, serr := rt.Upstream.Stream(bw, rc, respModelName)
		_ = rc.Close()

		if ctx.Err() != nil {
			lat := time.Since(attemptStart)
			if errors.Is(ctx.Err(), context.Canceled) {
				if bw.committed {
					// 已提交 200：收口一个 error 帧且不补 [DONE]；未提交则不向已断开的客户端写任何响应。
					_ = bw.Finish(errors.New("stream interrupted by client cancellation"))
					router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
					recordAttempt(statsEngine.RouteAttempt{
						Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
						Kind: "canceled", Status: http.StatusOK, DurationMS: lat.Milliseconds(),
					}, effectiveForAttempt)
					statRow.Status = statusClientClosedRequest
					return
				}
				bw.finished = true
				bw.pending, bw.rawTail = nil, ""
				recordCancel(pick, acct, lat)
				return
			}
			// 全请求超时：已提交只发 error 帧；未提交明确写 504（而非空流兜底 502）。
			if bw.committed {
				_ = bw.Finish(errors.New("upstream deadline exceeded"))
				router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
				recordAttempt(statsEngine.RouteAttempt{
					Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
					Kind: "timeout", Status: http.StatusOK, DurationMS: lat.Milliseconds(),
				}, effectiveForAttempt)
				statRow.Status = http.StatusGatewayTimeout
				return
			}
			bw.finished = true
			bw.pending, bw.rawTail = nil, ""
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat})
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: "timeout", Status: http.StatusGatewayTimeout, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			writeUpstreamFailure(http.StatusGatewayTimeout, "upstream_timeout", "upstream request deadline exceeded")
			return
		}

		act := bw.Finish(serr)
		lat = time.Since(attemptStart)

		if serr == nil && act == nil {
			router.Finish(pick, routing.Outcome{
				Success: true, Penalize: false, Latency: bw.firstContentLatency(attemptStart),
				Credit: usageCredit(usage),
			})
			rt.Pool.NoteSuccess(acct.UID)
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: "ok", Status: http.StatusOK, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			overallSuccess = true
			statRow.Status = http.StatusOK
			pt, ct, _ := usageTokens(usage)
			if h.ledger != nil {
				h.ledger.AppendUsage(ledger.UsageEntry{Ch: rt.Kind.String(), UID: acct.UID,
					Model: pick.Model, PT: pt, CT: ct, Src: srcOfUsage(usage)})
			}
			if h.stats != nil {
				h.stats.AddUsage(rt.Kind.String()+"/"+pick.Model, pt, ct, usageCredit(usage),
					sw.ttfbMs, time.Since(start).Seconds()-float64(sw.ttfbMs)/1000, time.Now())
			}
			statRow.Credit = usageCredit(usage)
			statRow.Tok = ct
			return
		}

		// 流失败收口。
		if bw.committed {
			// 原流已提交 200 且 Finish 已发脱敏 error 帧：绝不重试、绝不重写响应头、绝不补 [DONE]。
			// 客户端实际收到 HTTP 200 + error 事件；StatRow / RouteAttempt 记录逻辑失败码（不掩盖成成功）。
			failStatus := http.StatusBadGateway
			kindLog := "stream_error"
			if act != nil {
				if act.status >= 400 {
					failStatus = act.status
				}
				if act.kindStr != "" && kindLog == "stream_error" {
					kindLog = act.kindStr
				}
			}
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat, Credit: usageCredit(usage)})
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: kindLog, Status: failStatus, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			statRow.Status = failStatus
			return
		}

		st := http.StatusBadGateway
		kindLog := "stream_error"
		if act != nil {
			if act.status >= 400 {
				st = act.status
			}
			if act.kindStr != "" {
				kindLog = act.kindStr
			}
		}

		// Finish 内部已直接写过非 2xx（不可重试失败分支）：不得重复写响应。
		if sw.written {
			if bw.httpStatus >= 400 {
				st = bw.httpStatus
			}
			router.Finish(pick, routing.Outcome{Success: false, Penalize: false, Latency: lat, Credit: usageCredit(usage)})
			recordAttempt(statsEngine.RouteAttempt{
				Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
				Kind: kindLog, Status: st, DurationMS: lat.Milliseconds(),
			}, effectiveForAttempt)
			statRow.Status = st
			return
		}

		// 走到这里说明未提交、且 Finish 未向客户端写出任何字节（act.canRetry 分支）。
		// 若此刻 ctx 已超时/取消，交 recordCancel 收口（超时未写时明确写一次 504）。
		if ctx.Err() != nil {
			recordCancel(pick, acct, lat)
			return
		}

		// 流前错误帧（HTTP 200 + error）只降权路由健康并排除本请求内账号，不直接
		// CooldownModel 冷却真实池模型——否则单号渠道一次流前限流就会让后续请求全池 503。
		penalize := !rt.SingleAccount && act != nil && act.penalize
		router.Finish(pick, routing.Outcome{Success: false, Penalize: penalize, Latency: lat})
		recordAttempt(statsEngine.RouteAttempt{
			Channel: string(pick.Kind), Account: acct.UID, Model: pick.Model,
			Kind: kindLog, Status: st, DurationMS: lat.Milliseconds(),
		}, effectiveForAttempt)
		lastStatus, lastKind = st, kindLog
		if ra := h.unifiedRetryAfter(st, kindForCode(actCode(act)), bw.errRaw); ra > 0 {
			lastRetryAfter = ra
		}

		// 仍可安全重试且预算未耗尽：换候选继续。
		if act != nil && act.canRetry && !act.veto && iter+1 < maxRotate {
			markExcluded(excluded, pick.Pool, pick.UID)
			continue
		}

		// 最终失败（已达 maxRotate 或上游 veto）：务必写成脱敏非 2xx 并携带 request_id，
		// 绝不返回 HTTP 200 空成功（Finish 的 canRetry 分支本身不写 dst）。
		code, msg := unifiedStreamFinalErrorText(st, actCode(act), reqID)
		writeUpstreamFailure(st, code, msg)
		statRow.Status = st
		return
	}

	// 同版本候选全部不可用 / 超出尝试预算：返回脱敏错误与请求编号。
	status, code, msg := http.StatusServiceUnavailable, "no_healthy_account", "all candidate channels for this model are currently unavailable"
	if lastStatus > 0 {
		switch lastKind {
		case "rate_limit":
			status, code, msg = http.StatusTooManyRequests, "rate_limit_exceeded", "all candidate channels for this model are rate limited"
		case "credit_error":
			status, code, msg = http.StatusServiceUnavailable, "insufficient_quota", "no candidate channel currently has sufficient available quota"
		case "auth_error":
			status, code, msg = http.StatusServiceUnavailable, "channel_unavailable", "candidate channel credentials are currently unavailable"
		case "timeout":
			status, code, msg = http.StatusGatewayTimeout, "upstream_timeout", "candidate channels timed out before producing a response"
		default:
			status, code, msg = http.StatusServiceUnavailable, "upstream_unavailable", "candidate channels failed before producing a response"
		}
	}
	msg += " (request_id: " + reqID + ")"
	writeUpstreamFailure(status, code, msg)
}

func actCode(act *unifiedStreamFailureAction) string {
	if act == nil {
		return ""
	}
	return act.code
}

func unifiedStreamFinalErrorText(status int, code, reqID string) (string, string) {
	if status < 400 {
		status = http.StatusBadGateway
	}
	kind := kindForCode(code)
	switch status {
	case http.StatusTooManyRequests:
		kind = provider.ErrSoftRate
	case http.StatusPaymentRequired:
		kind = provider.ErrHardCredit
	case http.StatusGatewayTimeout:
		return "upstream_timeout", "upstream request timed out (request_id: " + reqID + ")"
	}
	outCode, msg := unifiedSafeErrorText(status, kind, reqID)
	if outCode == "invalid_request_error" && code != "" {
		// 仅保留白名单内的错误码语义，其余回退标准码，绝不原样透传上游 code。
		switch code {
		case "context_length_exceeded", "content_filter", "invalid_request_error":
			outCode = code
		}
	}
	return outCode, msg
}

func respUsage(resp map[string]any) map[string]any {
	if u, ok := resp["usage"].(map[string]any); ok {
		return u
	}
	return nil
}

func markExcluded(m map[*pool.Pool]map[string]bool, p *pool.Pool, uid string) {
	if p == nil || uid == "" {
		return
	}
	if m[p] == nil {
		m[p] = make(map[string]bool)
	}
	m[p][uid] = true
}

// unifiedEffortModelInfo 查找本次尝试对应的模型元数据（仅用于档位映射，不触发网络刷新）。
// 显式 pinned 只查该渠道缓存/静态表中的原始模型；找不到模型时返回 false（保持透传）。
// 找到模型但 ReasoningEfforts 为空时仍返回 true，由调用方按“未声明档位、保持原值透传”处理。
func (h *Handler) unifiedEffortModelInfo(rt *Runtime, kind provider.Kind, model string, pinned bool, candidates []unifiedCandidate) (provider.ModelInfo, bool) {
	if !pinned {
		for _, c := range candidates {
			if c.kind == kind && c.model == model {
				return c.info, true
			}
		}
	}
	if rt == nil {
		return provider.ModelInfo{}, false
	}
	infos := h.cachedRuntimeModels(rt)
	for _, mi := range infos {
		if mi.ID == model {
			return mi, true
		}
	}
	for _, mi := range infos {
		if strings.EqualFold(mi.ID, model) {
			return mi, true
		}
	}
	return provider.ModelInfo{}, false
}

func srcOfUsage(u map[string]any) string {
	_, _, src := usageTokens(u)
	return src
}
