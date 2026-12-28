package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"workbuddy-api/internal/provider"
)

func (g *Gateway) isUnifiedMode() bool {
	if g.unifiedSrc == nil {
		return false
	}
	if u, ok := g.unifiedSrc.(interface{ UnifiedModels() bool }); ok {
		return u.UnifiedModels()
	}
	return false
}

// snapshotUnifiedMode 在外层协议入口拍一次统一模式开关快照。
func (g *Gateway) snapshotUnifiedMode() bool {
	return g.isUnifiedMode()
}

// requestIDFromHeader 提取内层响应头中的请求编号（安全字段，非上游原文）。
func requestIDFromHeader(h http.Header) string {
	if h == nil {
		return ""
	}
	return strings.TrimSpace(h.Get("X-Request-ID"))
}

func (g *Gateway) writeUpstreamErrorMode(w http.ResponseWriter, status int, raw []byte, anthropicShape, unifiedSnapshot bool) {
	if unifiedSnapshot {
		reqID := requestIDFromHeader(w.Header())
		msg := "upstream request failed"
		code := "upstream_error"
		if status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout {
			msg, code = "upstream request timed out", "upstream_timeout"
		} else if status == http.StatusServiceUnavailable {
			msg, code = "model channels are currently unavailable", "channel_unavailable"
		} else if status == http.StatusTooManyRequests {
			msg, code = "rate limit exceeded", "rate_limit_exceeded"
		} else if status >= 500 {
			msg, code = "upstream service temporarily unavailable", "upstream_unavailable"
		} else if status == http.StatusBadRequest {
			msg, code = "request was rejected by upstream model", "invalid_request_error"
		}
		if reqID != "" {
			msg = msg + " (request_id: " + reqID + ")"
		}
		if anthropicShape {
			if status == http.StatusTooManyRequests {
				writeAnthropicErrorWithRequestID(w, status, "rate_limit_error", msg, reqID)
			} else {
				writeAnthropicErrorWithRequestID(w, status, "api_error", msg, reqID)
			}
		} else {
			writeOpenAIErrorWithRequestID(w, status, code, msg, reqID)
		}
		return
	}
	writeUpstreamError(w, status, raw, anthropicShape)
}

func (g *Gateway) writeUpstreamError(w http.ResponseWriter, status int, raw []byte, anthropicShape bool) {
	g.writeUpstreamErrorMode(w, status, raw, anthropicShape, g.isUnifiedMode())
}

func writeOpenAIErrorWithRequestID(w http.ResponseWriter, status int, code, msg, reqID string) {
	errObj := map[string]any{"message": msg, "type": "api_error", "code": code}
	if reqID != "" {
		errObj["request_id"] = reqID
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

func writeAnthropicErrorWithRequestID(w http.ResponseWriter, status int, typ, msg, reqID string) {
	errObj := map[string]any{"type": typ, "message": msg}
	if reqID != "" {
		errObj["request_id"] = reqID
	}
	resp := map[string]any{"type": "error", "error": errObj}
	if reqID != "" {
		resp["request_id"] = reqID
	}
	writeJSON(w, status, resp)
}

// resolveUnifiedModelForSnapshot 在给定开关快照下解析模型名。
// 统一模式开启时：已知 channel/model 仍明确钉死；真实统一目录版本优先于显式映射；
// 非版本名支持 model_map 精确与最长前缀通配；未命中映射的未知模型直接本地拒绝，
// 绝不走 default_channel 误投。本地拒绝不回显模型、渠道、映射内容或已知渠道列表。
func (g *Gateway) resolveUnifiedModelForSnapshot(w http.ResponseWriter, model string, anthropicShape, unifiedSnapshot bool) (string, bool) {
	if !unifiedSnapshot {
		return g.resolveModelLegacy(w, model, anthropicShape)
	}

	bare := strings.TrimSpace(model)
	if b, ok := provider.StripRateSuffix(bare); ok {
		bare = b
	}

	var resolved string
	var rerr error
	catalogHit := false
	g.withRouter(func(rt *Router) {
		// 局部浅拷贝：Default 置空后复用 Router 规则，不修改共享 Router。
		local := *rt
		local.Default = ""

		// 已知渠道/model 前缀明确钉死，优先于 model_map 与统一目录裸名。
		if i := strings.IndexByte(bare, '/'); i > 0 && local.isChannel(bare[:i]) {
			resolved, rerr = local.Resolve(model)
			return
		}
		// 目录真实统一版本优先于显式 model_map（含合法目录里 basic/model 这类带斜杠的 ID）。
		if bare != "" && g.isKnownUnifiedModel(bare, unifiedSnapshot) {
			resolved = bare
			catalogHit = true
			return
		}
		// 非版本名复用 Router 的 model_map 精确与最长前缀通配（Default 已置空，不会兜底误投）。
		resolved, rerr = local.Resolve(model)
	})

	if rerr == nil && (catalogHit || resolved != "") {
		return resolved, true
	}

	reqID := requestIDFromHeader(w.Header())
	if reqID == "" {
		reqID = newLocalRequestID()
	}
	w.Header().Set("X-Request-ID", reqID)
	msg := "requested model is not available"
	if anthropicShape {
		writeAnthropicErrorWithRequestID(w, http.StatusNotFound, "not_found_error", msg, reqID)
	} else {
		writeOpenAIErrorWithRequestID(w, http.StatusNotFound, "invalid_model", msg, reqID)
	}
	return "", false
}

func newLocalRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "req-" + hex.EncodeToString(b[:])
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10) + ":" + randSuffix()))
	return "req-" + hex.EncodeToString(sum[:12])
}

func (g *Gateway) isKnownUnifiedModel(bare string, unifiedSnapshot bool) bool {
	if g.unifiedSrc == nil {
		return false
	}
	if us, ok := g.unifiedSrc.(interface {
		IsUnifiedModelSnapshot(string, bool) bool
	}); ok {
		return us.IsUnifiedModelSnapshot(bare, unifiedSnapshot)
	}
	return g.unifiedSrc.IsUnifiedModel(bare)
}

func copyRequestIDHeader(w http.ResponseWriter, res *innerResult) {
	if w == nil || res == nil {
		return
	}
	if rid := res.Header.Get("X-Request-ID"); rid != "" {
		w.Header().Set("X-Request-ID", rid)
	}
}

// preserveSessionKeys 把显式会话/缓存标识（conversation_id / metadata / prompt_cache_key）
// 从原始请求体透传到 Chat 请求体，避免协议转换丢失会话粘性。
func preserveSessionKeys(in map[string]any, out chatRequest) {
	for _, k := range []string{"conversation_id", "conversationId", "prompt_cache_key"} {
		if v, ok := in[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				out[k] = s
			}
		}
	}
	if md, ok := in["metadata"].(map[string]any); ok && len(md) > 0 {
		// 仅透传会话标识字段，不透传可能包含 user_id 的非会话字段语义变更。
		clean := map[string]any{}
		for _, k := range []string{"conversation_id", "conversationId"} {
			if v, ok := md[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					clean[k] = s
				}
			}
		}
		if len(clean) > 0 {
			out["metadata"] = clean
		}
	}
}
