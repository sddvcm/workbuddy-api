package app

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/server"
	statsEngine "workbuddy-api/internal/stats"
)

// syncUnifiedModels 将当前统一模型开关同步给内层 Handler。
func (a *App) syncUnifiedModels(enabled bool) {
	if h := a.handler; h != nil {
		h.SetUnifiedModels(enabled)
	}
}

// unifiedEnabledNow 返回当前内层 Handler 实际生效的统一开关。
func (a *App) unifiedEnabledNow() bool {
	a.mu.Lock()
	u := a.cfg.Compat.UnifiedModels
	h := a.handler
	a.mu.Unlock()
	if h != nil {
		return h.UnifiedModels()
	}
	return u
}

// publicModelID 调用 server.PublicModelID，与 /v1/models 公开目录同源生成稳定规范化 ID。
func publicModelID(kind provider.Kind, model string) string {
	return server.PublicModelID(kind, model)
}

// unifiedMapConflicts 检查统一模式开启时与默认渠道 / model_map 同名的冲突提示。
func (a *App) unifiedMapConflicts(defaultChannel string, modelMap map[string]string) []string {
	if !a.unifiedEnabledNow() {
		return nil
	}
	return a.unifiedMapConflictsWith(nil, true, defaultChannel, modelMap)
}

// unifiedMapConflictsWith 在已确定的开关快照下计算冲突提示；h 为 nil 时现场取 handler。
func (a *App) unifiedMapConflictsWith(h *server.Handler, unifiedEnabled bool, defaultChannel string, modelMap map[string]string) []string {
	if !unifiedEnabled {
		return nil
	}
	known := make(map[string]string) // lower(publicID) -> publicID
	if h == nil {
		a.mu.Lock()
		h = a.handler
		a.mu.Unlock()
	}
	if h != nil {
		for kind, infos := range h.CachedChannelModels() {
			for _, mi := range infos {
				pub := publicModelID(kind, mi.ID)
				if pub != "" {
					known[strings.ToLower(pub)] = pub
				}
			}
		}
	}

	var warns []string
	for k := range modelMap {
		ks := strings.TrimSpace(k)
		if ks == "" {
			continue
		}
		if _, ok := known[strings.ToLower(ks)]; ok {
			warns = append(warns, fmt.Sprintf("映射 %q 与统一版本名同名：统一模式下版本名优先统一路由，该映射仅对非版本名生效", ks))
			continue
		}
		if strings.Contains(ks, "/") {
			bare := ks[strings.IndexByte(ks, '/')+1:]
			bare, _ = provider.StripRateSuffix(bare)
			if pub, ok := known[strings.ToLower(bare)]; ok {
				warns = append(warns, fmt.Sprintf("映射 %q 目标裸模型 %q 与统一版本名 %q 相近，请确认是否需保留旧前缀指定渠道", ks, bare, pub))
			}
		}
	}
	if dc := strings.TrimSpace(defaultChannel); dc != "" {
		if pub, ok := known[strings.ToLower(dc)]; ok {
			warns = append(warns, fmt.Sprintf("默认渠道名 %q 与模型版本名 %q 同名，统一版本名优先统一路由", dc, pub))
		}
	}
	sort.Strings(warns)
	return warns
}

// registerUnifiedAdminRoutes 注册路由尝试日志的查询与汇总接口（均走面板会话鉴权）。
func (a *App) registerUnifiedAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/stats/routes", func(w http.ResponseWriter, r *http.Request) {
		if a.stats == nil {
			writeJSON(w, http.StatusOK, map[string]any{"disabled": true, "rows": []any{}})
			return
		}
		q := r.URL.Query()
		qy := statsEngine.RouteQuery{
			Channel:     strings.TrimSpace(q.Get("channel")),
			FailChannel: strings.TrimSpace(q.Get("fail_channel")),
			Model:       strings.TrimSpace(q.Get("model")),
			Kind:        strings.TrimSpace(q.Get("kind")),
			OnlyFailed:  q.Get("only_failed") == "1" || q.Get("only_failed") == "true",
		}
		limit := 50
		if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
			limit = n
		}
		if limit > 500 {
			limit = 500
		}
		qy.Limit = limit
		if s := strings.TrimSpace(q.Get("since")); s != "" {
			if ts, err := parseRouteQueryTime(s, false); err == nil {
				qy.Since = ts
			} else {
				apiError(w, http.StatusBadRequest, "无效起始时间（支持 YYYY-MM-DD 或 RFC3339）")
				return
			}
		}
		if s := strings.TrimSpace(q.Get("until")); s != "" {
			if ts, err := parseRouteQueryTime(s, true); err == nil {
				qy.Until = ts
			} else {
				apiError(w, http.StatusBadRequest, "无效结束时间（支持 YYYY-MM-DD 或 RFC3339）")
				return
			}
		}

		rows := a.stats.QueryRoutes(qy)
		// 关联内存请求环形的 usage 指标（tok / TTFB / tok/s / credit），按 request_id 匹配。
		type enrichedRouteRow struct {
			statsEngine.RouteRecord
			TTFBMs    int64   `json:"ttfb_ms,omitempty"`
			Tok       int64   `json:"tok,omitempty"`
			TokPerSec float64 `json:"tok_per_sec,omitempty"`
			TotalSec  float64 `json:"total_sec,omitempty"`
			Credit    float64 `json:"credit,omitempty"`
			HasRing   bool    `json:"has_ring"`
		}
		ringRows := a.stats.Logs(500)
		ringByID := make(map[string]statsEngine.ReqRow, len(ringRows))
		for _, rr := range ringRows {
			if rr.RequestID != "" {
				ringByID[rr.RequestID] = rr
			}
		}
		out := make([]enrichedRouteRow, 0, len(rows))
		for _, rec := range rows {
			er := enrichedRouteRow{RouteRecord: rec}
			if rr, ok := ringByID[rec.RequestID]; ok {
				er.HasRing = true
				er.TTFBMs = rr.TTFBMs
				er.Tok = rr.Tok
				er.TokPerSec = rr.TokPerSec
				er.TotalSec = rr.TotalSec
				er.Credit = rr.Credit
			}
			out = append(out, er)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"rows":           out,
			"channels":       a.stats.RouteChannels(),
			"retention_days": 7,
			"max_mb":         50,
		})
	})
}

func parseRouteQueryTime(s string, endOfDay bool) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.ParseInLocation("2006-01-02", s, time.Local)
	if err != nil {
		return time.Time{}, err
	}
	if endOfDay {
		t = t.Add(24*time.Hour - time.Nanosecond)
	}
	return t, nil
}

// unifiedModelEntries 生成统一模式下的 models.json 候选条目（按版本去重，
// 不含渠道前缀与倍率；能力取各渠道已声明能力的并集）。
// 目录成员由「已接入且可路由的模型清单」决定，与费率是否返回无关；
// Skipped 在统一模式下恒为 0。
func (a *App) unifiedModelEntries(exclude map[string]bool) (map[string]WorkBuddyModelEntry, int) {
	var modelsByKind map[provider.Kind][]provider.ModelInfo
	a.mu.Lock()
	h := a.handler
	a.mu.Unlock()
	if h != nil {
		modelsByKind = h.CachedChannelModels()
	}
	if len(modelsByKind) == 0 {
		modelsByKind = a.staticModelFallback()
	}
	apiKey := a.adminAPIKey()
	endpoint := a.modelsJSONEndpoint()

	byPub := make(map[string]WorkBuddyModelEntry)
	for kind, infos := range modelsByKind {
		if exclude[kind.String()] {
			continue
		}
		for _, mi := range infos {
			pub := publicModelID(kind, mi.ID)
			if pub == "" {
				continue
			}
			key := strings.ToLower(pub)
			e, exists := byPub[key]
			if !exists {
				e = WorkBuddyModelEntry{
					APIKey: apiKey, ID: pub, Name: pub, URL: endpoint,
					UseCustomProtocol: false, Vendor: "Custom",
				}
			}
			e.SupportsImages = e.SupportsImages || mi.SupportsImages
			e.SupportsReasoning = e.SupportsReasoning || mi.SupportsReasoning
			e.SupportsToolCall = e.SupportsToolCall || mi.SupportsTools
			byPub[key] = e
		}
	}
	return byPub, 0
}
