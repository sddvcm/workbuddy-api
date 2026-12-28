package server

// 统一模型目录：把各渠道的同版本模型归并成不带供应商与倍率的稳定公开 ID。
//
// 设计要点：
//   - PublicModelID 只做「去倍率后缀 → 去渠道前缀 → 小写稳定规范化」，不改版本、
//     日期或能力段（如 deepseek-v4-flash 与 deepseek-v4.1-flash 严格分开）；
//   - 公开目录 ID 使用小写稳定形式（避免渠道遍历顺序导致大小写漂移），
//     转发给具体上游时仍使用该渠道目录里的原始 Model ID（保留原始大小写）；
//   - SetUnifiedModels 热切换只影响后续新请求；每个请求开始读取一次快照，
//     在途请求不受开关切换影响。

import (
	"sort"
	"strings"
	"sync"

	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/routing"
)

// raccoonExactPublicAliases 小浣熊内部型号 → 已验证等价的标准公开版本 ID。
// 仅适用于 raccoon 渠道，逐字精确匹配，不做前缀/后缀截断，避免跨版本误并。
var raccoonExactPublicAliases = map[string]string{
	"sn-deepseek-v4-1-flash": "deepseek-v4.1-flash",
	"sn-kimi-k3":             "kimi-k3",
	"sn-glm-5-3":             "glm-5-3",
	"sn-glm-5-3-flash":       "glm-5-3-flash",
}

type unifiedDeps struct {
	once   sync.Once
	router *routing.Router
}

func (h *Handler) unifiedBalanceRouter() *routing.Router {
	h.unifiedDeps.once.Do(func() {
		ttl := h.cfg.SessionTTL
		if ttl <= 0 {
			ttl = 30 * 60 * 1e9 // 30m，与 session_sticky_ttl 默认一致
		}
		h.unifiedDeps.router = routing.New(ttl)
	})
	return h.unifiedDeps.router
}

// SetUnifiedModels 开启或关闭统一模型目录与统一路由（立即对后续请求生效）。
func (h *Handler) SetUnifiedModels(enabled bool) {
	if h == nil {
		return
	}
	h.unifiedModels.Store(enabled)
}

// UnifiedModels 返回当前统一模型目录开关状态。
func (h *Handler) UnifiedModels() bool {
	if h == nil {
		return false
	}
	return h.unifiedModels.Load()
}

// PublicModelID 把 `channel/model (0.11x)` 或裸模型名归一化为稳定的公开版本名。
//
//   - 剥离倍率后缀（如 ` (0.11x)`）；
//   - 剥离与 kind 匹配的渠道前缀（kind 为空时也剥已知 provider.Kind 前缀）；
//   - 返回小写规范化名称，保证不同渠道大小写差异（`DeepSeek-V4.1-Flash` vs
//     `deepseek-v4.1-flash`）合并到同一公开 ID，且不随渠道遍历顺序漂移。
func PublicModelID(kind provider.Kind, model string) string {
	s := strings.TrimSpace(model)
	if s == "" {
		return ""
	}
	if bare, ok := provider.StripRateSuffix(s); ok {
		s = bare
	}
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '/'); i > 0 {
		prefix := strings.ToLower(strings.TrimSpace(s[:i]))
		isChannel := kind != "" && strings.EqualFold(s[:i], kind.String())
		if !isChannel {
			if _, ok := knownProviderKind(prefix); ok {
				isChannel = true
			}
		}
		if isChannel {
			s = strings.TrimSpace(s[i+1:])
		}
	}
	if kind == provider.Raccoon {
		if alias, ok := raccoonExactPublicAliases[strings.ToLower(s)]; ok {
			return alias
		}
	}
	return strings.ToLower(s)
}

// IsUnifiedModel 报告给定客户端模型名（剥倍率后）是否为当前统一目录中的版本名。
// 供外层 gateway 判断是否需要绕过 model_map/默认渠道、交给内层统一调度。
func (h *Handler) IsUnifiedModel(model string) bool {
	return h.IsUnifiedModelSnapshot(model, h.UnifiedModels())
}

// IsUnifiedModelSnapshot 按调用方给定的统一模式开关快照判断模型名，不读取实时开关。
func (h *Handler) IsUnifiedModelSnapshot(model string, enabled bool) bool {
	if h == nil || !enabled {
		return false
	}
	bare := strings.TrimSpace(model)
	if b, ok := provider.StripRateSuffix(bare); ok {
		bare = b
	}
	// 带已知渠道前缀的模型属于显式指定渠道，不进入统一版本匹配。
	if i := strings.IndexByte(bare, '/'); i > 0 {
		if _, ok := knownProviderKind(strings.ToLower(strings.TrimSpace(bare[:i]))); ok {
			return false
		}
	}
	pub := PublicModelID("", bare)
	if pub == "" {
		return false
	}
	for _, g := range h.unifiedCatalog(true) {
		if g.publicID == pub {
			return true
		}
	}
	return false
}

func knownProviderKind(name string) (provider.Kind, bool) {
	switch provider.Kind(strings.ToLower(name)) {
	case provider.WorkBuddy, provider.WorkBuddyAI, provider.TraeWork, provider.TraeCode,
		provider.Qoder, provider.QoderCN, provider.QoderCOM, provider.QwenWork,
		provider.MonkeyCode, provider.Raccoon, provider.Loomy, provider.GLM:
		return provider.Kind(strings.ToLower(name)), true
	}
	return "", false
}

// unifiedModelGroup 归并后的一组同版本模型候选。
type unifiedModelGroup struct {
	publicID string
	items    []unifiedModelItem
}

type unifiedModelItem struct {
	kind provider.Kind
	rt   *Runtime
	info provider.ModelInfo
}

// unifiedCatalogCached 供聊天候选匹配热路径调用：只读现存缓存/静态表，不触发 TTL 同步刷新。
func (h *Handler) unifiedCatalogCached() []*unifiedModelGroup {
	return h.buildUnifiedCatalog(false)
}

// unifiedCatalog 汇总当前可路由渠道的模型并归并成版本目录（按公开 ID 排序）。
// 供聊天候选匹配与 IsUnifiedModel 使用：只读现存缓存/静态表，不做 TTL 到期同步刷新。
func (h *Handler) unifiedCatalog(useCacheOnly bool) []*unifiedModelGroup {
	return h.buildUnifiedCatalog(false)
}

// buildUnifiedCatalog 归并各渠道当前模型。
// refresh=true（仅 GET /v1/models）：按 fetchRuntimeModels 的 TTL 与失败冷却同步刷新，
// 只采用动态有效清单；临时失败退回上次成功的 rt.models，再退回 StaticModels，绝不求并集。
// refresh=false（聊天热路径）：只读现存缓存/静态表，缓存与静态均空时才尝试一次动态加载。
func (h *Handler) buildUnifiedCatalog(refresh bool) []*unifiedModelGroup {
	byKey := make(map[string]*unifiedModelGroup)
	for _, k := range h.runtimeKinds() {
		rt := h.cfg.Runtimes[k]
		if rt == nil || rt.Pool == nil || rt.Upstream == nil || len(rt.Pool.List()) == 0 {
			continue
		}
		var infos []provider.ModelInfo
		if refresh {
			infos = h.fetchRuntimeModels(rt)
			if len(infos) == 0 {
				rt.mu.RLock()
				infos = append([]provider.ModelInfo(nil), rt.models...)
				rt.mu.RUnlock()
			}
			if len(infos) == 0 {
				infos = rt.StaticModels
			}
		} else {
			infos = h.cachedRuntimeModels(rt)
			if len(infos) == 0 {
				infos = h.fetchRuntimeModels(rt)
			}
		}
		for _, mi := range infos {
			if mi.ID == "" {
				continue
			}
			pub := PublicModelID(k, mi.ID)
			if pub == "" {
				continue
			}
			g := byKey[pub]
			if g == nil {
				g = &unifiedModelGroup{publicID: pub}
				byKey[pub] = g
			}
			g.items = append(g.items, unifiedModelItem{kind: k, rt: rt, info: mi})
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*unifiedModelGroup, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

func (h *Handler) cachedRuntimeModels(rt *Runtime) []provider.ModelInfo {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if len(rt.models) > 0 {
		return rt.models
	}
	return rt.StaticModels
}

// unifiedModelList 生成统一模式下的 /v1/models 列表：
// 只有公开版本名（id），不含渠道前缀、倍率、upstream_id、credit_rate 或真实 owned_by。
func (h *Handler) unifiedModelList() []map[string]any {
	groups := h.buildUnifiedCatalog(true)
	out := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, buildUnifiedModelEntry(g))
	}
	return out
}

func buildUnifiedModelEntry(g *unifiedModelGroup) map[string]any {
	entry := map[string]any{
		"id":       g.publicID,
		"object":   "model",
		"created":  1753600000,
		"owned_by": "unified",
	}
	var (
		maxCtx, maxOut int64
		supportsImg    bool
		supportsReason bool
		defaultEffort  string
		efforts        []string
		seenEffort     = map[string]bool{}
	)
	for _, it := range g.items {
		mi := it.info
		if mi.ContextWindow > maxCtx {
			maxCtx = mi.ContextWindow
		}
		if mi.MaxTokens > maxOut {
			maxOut = mi.MaxTokens
		}
		if mi.SupportsImages {
			supportsImg = true
		}
		if mi.SupportsReasoning {
			supportsReason = true
		}
		for _, e := range mi.ReasoningEfforts {
			ee := strings.ToLower(strings.TrimSpace(e))
			if ee == "" || seenEffort[ee] {
				continue
			}
			seenEffort[ee] = true
			efforts = append(efforts, e)
		}
		if defaultEffort == "" && mi.DefaultReasoningEffort != "" {
			defaultEffort = mi.DefaultReasoningEffort
		}
	}
	if len(efforts) > 0 {
		supportsReason = true
	}
	if maxCtx > 0 {
		entry["context_length"] = maxCtx
	}
	if maxOut > 0 {
		entry["max_output_tokens"] = maxOut
	}
	mods := []string{"text"}
	modStr := "text->text"
	if supportsImg {
		mods = append(mods, "image")
		modStr = "text+image->text"
	}
	entry["architecture"] = map[string]any{
		"input_modalities": mods,
		"modality":         modStr,
	}
	if supportsReason {
		entry["supports_reasoning"] = true
	}
	if len(efforts) > 0 {
		entry["reasoning_supported_efforts"] = efforts
	}
	if defaultEffort != "" {
		entry["reasoning_default_effort"] = defaultEffort
	}
	return entry
}

// UnifiedChannelModels 返回按公开版本名合并后的候选模型映射（key = 公开版本名）。
// 供管理端需要与 /v1/models 完全同源列表的场景使用。
func (h *Handler) UnifiedChannelModels() map[string][]provider.ModelInfo {
	out := make(map[string][]provider.ModelInfo)
	for _, g := range h.unifiedCatalog(true) {
		infos := make([]provider.ModelInfo, 0, len(g.items))
		for _, it := range g.items {
			infos = append(infos, it.info)
		}
		out[g.publicID] = infos
	}
	return out
}
