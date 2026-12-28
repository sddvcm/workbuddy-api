package server

// 统一模式的思考档位映射：只在统一调度路径内使用，不改变非统一模式行为。

import (
	"strings"

	"workbuddy-api/internal/provider"
)

// orderedEffortRank 与 internal/loomy 的正向思考档位顺序一致：
// minimal < low < medium < high < xhigh < max < ultra。
// none/off/auto 不参与有序映射，避免把开启映射成关闭或改变原语义。
var orderedEffortRank = map[string]int{
	"minimal": 1,
	"low":     2,
	"medium":  3,
	"high":    4,
	"xhigh":   5,
	"max":     6,
	"ultra":   7,
}

func canonicalEffort(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func knownRouteEffort(e string) (string, bool) {
	e = canonicalEffort(e)
	if _, ok := orderedEffortRank[e]; ok {
		return e, true
	}
	switch e {
	case "none", "off", "auto":
		return e, true
	}
	return "", false
}

// modelEffortSet 把声明档位表规范化（去空白、转小写、去空项、去重）。
func modelEffortSet(declared []string) map[string]bool {
	set := make(map[string]bool, len(declared))
	for _, e := range declared {
		if k := canonicalEffort(e); k != "" {
			set[k] = true
		}
	}
	return set
}

func effortSetContains(declared []string, eff string) bool {
	for _, e := range declared {
		if canonicalEffort(e) == eff {
			return true
		}
	}
	return false
}

// mapReasoningEffort 把正向请求档位映射到模型声明的档位表：
// 精确档优先（忽略大小写/空白）；否则最近的更高档；没有更高档时最高的更低档。
// 返回值统一为小写去空白形式；none/off/auto 与未知名字不参与映射。
func mapReasoningEffort(requested string, declared []string) (string, bool) {
	reqEff := canonicalEffort(requested)
	wantRank, ok := orderedEffortRank[reqEff]
	if !ok || len(declared) == 0 {
		return "", false
	}
	set := modelEffortSet(declared)
	if set[reqEff] {
		return reqEff, true
	}
	bestUp, bestUpRank := "", 0
	bestDown, bestDownRank := "", 0
	for e := range set {
		r, positive := orderedEffortRank[e]
		if !positive {
			continue // 绝不向 none/off/auto 映射
		}
		if r > wantRank {
			if bestUp == "" || r < bestUpRank {
				bestUp, bestUpRank = e, r
			}
		} else if r < wantRank {
			if bestDown == "" || r > bestDownRank {
				bestDown, bestDownRank = e, r
			}
		}
	}
	if bestUp != "" {
		return bestUp, true
	}
	if bestDown != "" {
		return bestDown, true
	}
	return "", false
}

// effortCapabilityVerdict 评估模型对显式 reasoning_effort（或纯推理开关）的满足程度。
func effortCapabilityVerdict(mi provider.ModelInfo, effort string, needReas bool) capFit {
	eff := canonicalEffort(effort)
	if eff == "" {
		if !needReas {
			return capFitYes
		}
		if infoHasEffort(mi, "") {
			return capFitYes
		}
		if len(mi.ReasoningEfforts) > 0 {
			return capFitNo
		}
		return capFitUnknown
	}
	if len(mi.ReasoningEfforts) == 0 {
		// 未声明档位表：绝不猜测具体档位；是否保留由 unifiedCandidatesFor 按同版本档表情况决定。
		return capFitUnknown
	}
	if _, positive := orderedEffortRank[eff]; positive {
		if _, ok := mapReasoningEffort(eff, mi.ReasoningEfforts); ok {
			return capFitYes
		}
		return capFitNo // 声明表内没有任何正向档位，不能把开启映射成关闭
	}
	if effortSetContains(mi.ReasoningEfforts, eff) {
		return capFitYes
	}
	switch eff {
	case "none", "off", "auto":
		return capFitUnknown // 保持原语义透传，不做有序替换
	default:
		return capFitNo // 未知名字在明确档位表中无精确声明：视为明确不支持
	}
}

// resolveUpstreamEffort 按已规范化的请求档位 reqEff 计算发往某渠道模型时应写入的 reasoning_effort。
// rewrite=false 表示保持原请求中的 reasoning_effort 不变（不猜测、不动 none/off/auto/未知）。
func resolveUpstreamEffort(mi provider.ModelInfo, reqEff string) (effort string, rewrite bool) {
	reqEff = canonicalEffort(reqEff)
	if _, positive := orderedEffortRank[reqEff]; !positive {
		return "", false
	}
	if len(mi.ReasoningEfforts) == 0 {
		return "", false
	}
	mapped, ok := mapReasoningEffort(reqEff, mi.ReasoningEfforts)
	if !ok {
		return "", false
	}
	return mapped, true
}
