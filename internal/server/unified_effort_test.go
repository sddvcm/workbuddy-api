package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	statsEngine "workbuddy-api/internal/stats"
)

func TestMapReasoningEffortRules(t *testing.T) {
	cases := []struct {
		name     string
		req      string
		declared []string
		want     string
		ok       bool
	}{
		{"exact", "max", []string{"low", "max", "high"}, "max", true},
		{"exact_case_space", "  XHigh ", []string{"low", " XHIGH ", "max"}, "xhigh", true},
		{"prefer_up", "max", []string{"low", "xhigh", "high"}, "xhigh", true},
		{"down_when_no_higher", "max", []string{"low", "high"}, "high", true},
		{"minimal_up", "minimal", []string{"none", "medium", "high"}, "medium", true},
		{"never_up_to_none", "minimal", []string{"none", "off"}, "", false},
		{"ultra_down", "ultra", []string{"low", "high", "max"}, "max", true},
		{"unordered_dedup_case", "medium", []string{"HIGH", " low ", "high", "XHigh", ""}, "high", true},
		{"none_not_ordered", "none", []string{"low", "high", "none"}, "", false},
		{"off_not_ordered", "off", []string{"low", "high", "off"}, "", false},
		{"auto_not_ordered", "auto", []string{"low", "high", "auto"}, "", false},
		{"unknown_not_ordered", "turbo", []string{"low", "high", "turbo"}, "", false},
		{"empty_declared", "high", nil, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mapReasoningEffort(tc.req, tc.declared)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("mapReasoningEffort(%q, %v) = (%q, %v), want (%q, %v)", tc.req, tc.declared, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func newEffortTestRuntime(kind provider.Kind, modelID string, efforts []string) (*Runtime, *unifiedMockUpstream) {
	p := pool.New("")
	p.Add(&auth.Auth{Kind: kind.String(), UID: "uid-" + kind.String(), AccessToken: "tok-effort", ExpiresAt: 4102444800})
	mi := provider.ModelInfo{
		ID: modelID, SupportsReasoning: true, SupportsTools: true,
		ContextWindow: 128000, MaxTokens: 16384, ReasoningEfforts: efforts,
	}
	up := &unifiedMockUpstream{kind: kind, models: []provider.ModelInfo{mi}}
	rt := &Runtime{Kind: kind, Pool: p, Upstream: up, StaticModels: []provider.ModelInfo{mi}}
	rt.models = []provider.ModelInfo{mi}
	rt.fetched = time.Now()
	return rt, up
}

func setEffortRuntimeModels(rt *Runtime, mi provider.ModelInfo) {
	rt.mu.Lock()
	rt.models = []provider.ModelInfo{mi}
	rt.StaticModels = []provider.ModelInfo{mi}
	rt.fetched = time.Now()
	rt.mu.Unlock()
}

func TestUnifiedEffortCandidateFilteringAndCatalogUnion(t *testing.T) {
	rtWB, _ := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", []string{" low ", "HIGH", "none", "low"})
	rtTC, _ := newEffortTestRuntime(provider.TraeCode, "DeepSeek-V4.1-Flash", []string{"ultra", "xhigh", "none"})
	h := NewHandler(Config{
		Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC},
		APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
		ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
	})
	h.SetUnifiedModels(true)

	// 目录仍是真实声明并集，不凭空添加映射后的档位。
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer effort-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var models struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatal(err)
	}
	for _, m := range models.Data {
		if m["id"] != "deepseek-v4.1-flash" {
			continue
		}
		rawEff, _ := json.Marshal(m["reasoning_supported_efforts"])
		got := string(rawEff)
		for _, want := range []string{"low", "high", "none", "ultra", "xhigh"} {
			if !strings.Contains(strings.ToLower(got), want) {
				t.Fatalf("目录并集缺少真实声明档位 %q: %s", want, got)
			}
		}
		for _, notWant := range []string{"max", "medium", "minimal"} {
			if strings.Contains(strings.ToLower(got), notWant) {
				t.Fatalf("目录不应凭空添加档位 %q: %s", notWant, got)
			}
		}
	}

	// max 同时保留两个可映射渠道（WB 无精确 max 也不能被全局排除）。
	_, cands := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"reasoning_effort":"max"}`)))
	if len(cands) != 2 {
		t.Fatalf("两个渠道都可映射 max，应全部保留参与余额/粘性/Fallback，got=%+v", cands)
	}

	// 正向档位请求不落未声明档表的渠道；全版本都无档表时才保持兼容透传。
	setEffortRuntimeModels(rtTC, provider.ModelInfo{
		ID: "DeepSeek-V4.1-Flash", SupportsReasoning: true, ReasoningEfforts: nil,
	})
	_, candsMixed := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"reasoning_effort":"high"}`)))
	if len(candsMixed) != 1 || candsMixed[0].kind != provider.WorkBuddy {
		t.Fatalf("版本内已有档表声明时，正向档位请求不应落未声明档表的渠道: %+v", candsMixed)
	}
	setEffortRuntimeModels(rtWB, provider.ModelInfo{
		ID: "deepseek-v4.1-flash", SupportsReasoning: true, ReasoningEfforts: nil,
	})
	_, candsNoneDeclared := h.unifiedCandidatesFor("deepseek-v4.1-flash", extractUnifiedRequirements([]byte(`{"reasoning_effort":"max"}`)))
	if len(candsNoneDeclared) != 2 {
		t.Fatalf("所有渠道都无档表时应保持原有兼容处理: %+v", candsNoneDeclared)
	}
}

func callEffortChat(t *testing.T, h *Handler, model string, extra map[string]any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	payload := map[string]any{
		"model": model, "stream": false,
		"messages": []any{map[string]any{"role": "user", "content": "请检查 tool 参数"}},
	}
	for k, v := range extra {
		payload[k] = v
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer effort-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func decodeEffortBody(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("上游收到非 JSON body: %v: %s", err, raw)
	}
	return m
}

func TestUnifiedEffortEndToEndMappingPreservesPayloadAndStats(t *testing.T) {
	st, err := statsEngine.New(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// WB: low/medium（high 向下映射到 medium）；TC: low/high（high 精确命中）。
	// 若第二次尝试错误地基于第一次改写后的 medium 计算，TC 会错发 medium 而非 high。
	rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", []string{"low", "medium"})
	rtTC, upTC := newEffortTestRuntime(provider.TraeCode, "DeepSeek-V4.1-Flash", []string{"low", "high"})
	h := NewHandler(Config{
		Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC},
		APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
		ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
		SessionEnabled: true, SessionTTL: 30 * time.Minute,
	})
	h.stats = st
	h.SetUnifiedModels(true)

	var mu sync.Mutex
	calls := 0
	var bodies []string
	for _, up := range []*unifiedMockUpstream{upWB, upTC} {
		u := up
		u.chatFn = func(a *auth.Auth, body []byte) (io.ReadCloser, int, []byte, error) {
			mu.Lock()
			calls++
			n := calls
			bodies = append(bodies, string(body))
			mu.Unlock()
			if n == 1 {
				return nil, http.StatusServiceUnavailable, []byte(`{"error":"synthetic 503"}`), nil
			}
			return io.NopCloser(strings.NewReader(`{"ok":true}`)), http.StatusOK, nil, nil
		}
	}

	tools := []any{map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "inspect_model", "parameters": map[string]any{"type": "object", "properties": map[string]any{"reasoning_effort": map[string]any{"type": "string"}}},
		},
	}}
	rec, _ := callEffortChat(t, h, "deepseek-v4.1-flash", map[string]any{
		"reasoning_effort": " HIGH ",
		"tools":            tools,
		"tool_choice":      map[string]any{"type": "function", "function": map[string]any{"name": "inspect_model"}},
		"prompt_cache_key": "cache-key-effort-1",
		"max_tokens":       2048,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("503 切换后应成功: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(bodies) != 2 {
		t.Fatalf("预期两次上游尝试，实际 %d", len(bodies))
	}
	gotByKind := map[string]string{}
	for _, raw := range bodies {
		obj := decodeEffortBody(t, raw)
		origEff := strField(obj, "reasoning_effort")
		upstreamModel := strField(obj, "model")
		delete(obj, "model")
		delete(obj, "reasoning_effort")
		wantRest := map[string]any{
			"stream": false,
			"messages": []any{
				map[string]any{"role": "user", "content": "请检查 tool 参数"},
			},
			"tools":            tools,
			"tool_choice":      map[string]any{"type": "function", "function": map[string]any{"name": "inspect_model"}},
			"prompt_cache_key": "cache-key-effort-1",
			"max_tokens":       float64(2048),
		}
		gotRestRaw, _ := json.Marshal(obj)
		wantRestRaw, _ := json.Marshal(wantRest)
		if string(gotRestRaw) != string(wantRestRaw) {
			t.Fatalf("除 model/reasoning_effort 外的请求内容被改动:\n got=%s\nwant=%s", gotRestRaw, wantRestRaw)
		}
		switch upstreamModel {
		case "deepseek-v4.1-flash":
			gotByKind["workbuddy"] = origEff
		case "DeepSeek-V4.1-Flash":
			gotByKind["traecode"] = origEff
		default:
			t.Fatalf("发往上游的 model 不是该渠道原始模型 ID: %s", raw)
		}
	}
	if gotByKind["workbuddy"] != "medium" || gotByKind["traecode"] != "high" {
		t.Fatalf("每次尝试应从原始 high 独立映射: got=%v want workbuddy=medium traecode=high", gotByKind)
	}

	routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 5})
	if len(routes) != 1 || len(routes[0].Attempts) != 2 {
		t.Fatalf("路由统计尝试数异常: %+v", routes)
	}
	for _, a := range routes[0].Attempts {
		if a.RequestedEffort != "high" {
			t.Fatalf("RequestedEffort 应为规范化后的 high，got=%q", a.RequestedEffort)
		}
		switch a.Channel {
		case "workbuddy":
			if a.EffectiveEffort != "medium" {
				t.Fatalf("WB EffectiveEffort=%q want medium", a.EffectiveEffort)
			}
		case "traecode":
			if a.EffectiveEffort != "high" {
				t.Fatalf("TC EffectiveEffort=%q want high", a.EffectiveEffort)
			}
		}
	}

	// none / off / auto / 未指定保持原语义，不改写顶层 reasoning_effort。
	for _, tc := range []struct {
		extra map[string]any
		want  string
		has   bool
	}{
		{map[string]any{"reasoning_effort": "none"}, "none", true},
		{map[string]any{"reasoning_effort": "off"}, "off", true},
		{map[string]any{"reasoning_effort": " Auto "}, " Auto ", true},
		{map[string]any{}, "", false},
	} {
		upWB.mu.Lock()
		upWB.seenBody = nil
		upWB.mu.Unlock()
		upWB.chatFn = nil
		upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }
		r, _ := callEffortChat(t, h, "workbuddy/deepseek-v4.1-flash", tc.extra)
		if r.Code != http.StatusOK {
			t.Fatalf("原样语义请求失败: code=%d", r.Code)
		}
		obj := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
		v, ok := obj["reasoning_effort"].(string)
		if ok != tc.has || v != tc.want {
			t.Fatalf("extra=%v 时 reasoning_effort=(%q,%v), want (%q,%v)", tc.extra, v, ok, tc.want, tc.has)
		}
	}

	// 未知名字在所有有档表候选中均无精确声明 → 400，不发给上游。
	beforeCalls := len(upWB.calls) + len(upTC.calls)
	rUnknown, _ := callEffortChat(t, h, "deepseek-v4.1-flash", map[string]any{"reasoning_effort": "super-ultra-unknown"})
	if rUnknown.Code != http.StatusBadRequest {
		t.Fatalf("全部明确不支持未知档位应返回 400，got %d body=%s", rUnknown.Code, rUnknown.Body.String())
	}
	if afterCalls := len(upWB.calls) + len(upTC.calls); afterCalls != beforeCalls {
		t.Fatalf("未知档位 400 不应触达上游: before=%d after=%d", beforeCalls, afterCalls)
	}

	// 非统一模式完全不受映射影响。
	h.SetUnifiedModels(false)
	upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }
	rLegacy, _ := callEffortChat(t, h, "workbuddy/deepseek-v4.1-flash", map[string]any{"reasoning_effort": "max"})
	if rLegacy.Code != http.StatusOK {
		t.Fatalf("非统一模式请求失败: %d", rLegacy.Code)
	}
	legacyObj := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
	if strField(legacyObj, "reasoning_effort") != "max" {
		t.Fatalf("非统一模式不应改写 reasoning_effort: %s", upWB.seenBody[len(upWB.seenBody)-1])
	}
}

func TestUnifiedEffortPinnedUsesCacheOnlyAndRecomputes(t *testing.T) {
	rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", []string{"low", "high"})
	rtTC, upTC := newEffortTestRuntime(provider.TraeCode, "DeepSeek-V4.1-Flash", []string{"max", "ultra"})
	h := NewHandler(Config{
		Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC},
		APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
		ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
	})
	h.SetUnifiedModels(true)
	upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }
	upTC.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }

	// 显式旧名 pin：只走原渠道，但可按缓存档表调整档位。
	r, _ := callEffortChat(t, h, "workbuddy/deepseek-v4.1-flash", map[string]any{"reasoning_effort": "max"})
	if r.Code != http.StatusOK || len(upWB.seenBody) != 1 || len(upTC.seenBody) != 0 {
		t.Fatalf("pinned 请求应只命中 WB: code=%d wb=%d tc=%d", r.Code, len(upWB.seenBody), len(upTC.seenBody))
	}
	obj := decodeEffortBody(t, upWB.seenBody[0])
	if strField(obj, "model") != "deepseek-v4.1-flash" || strField(obj, "reasoning_effort") != "high" {
		t.Fatalf("pinned 缓存映射不符: %s", upWB.seenBody[0])
	}

	// 缓存里找不到该原始模型档表：未知保持透传，不猜档。
	rUnknown, _ := callEffortChat(t, h, "workbuddy/unlisted-model", map[string]any{"reasoning_effort": "max"})
	if rUnknown.Code != http.StatusOK {
		t.Fatalf("pinned 未缓存模型应正常透传: %d", rUnknown.Code)
	}
	objUnknown := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
	if strField(objUnknown, "model") != "unlisted-model" || strField(objUnknown, "reasoning_effort") != "max" {
		t.Fatalf("pinned 未知模型档表不得猜测修改: %s", upWB.seenBody[len(upWB.seenBody)-1])
	}
}

func TestUnifiedEffortMinimalNeverMapsToOff(t *testing.T) {
	if got, ok := mapReasoningEffort("minimal", []string{"none", "low"}); !ok || got != "low" {
		t.Fatalf("minimal 应向上映射到 low 而非 none，got=(%q,%v)", got, ok)
	}
	if _, ok := mapReasoningEffort("minimal", []string{"none", "off"}); ok {
		t.Fatal("只有关闭档时不得把开启映射成关闭")
	}
}

type effortRefreshFailUpstream struct {
	*unifiedMockUpstream
	refreshErr error
}

func (u *effortRefreshFailUpstream) RefreshToken(*auth.Auth) error { return u.refreshErr }

func TestUnifiedEffortUnconfirmedEffectiveEffort(t *testing.T) {
	t.Run("目录模型无档表时原样透传且EffectiveEffort留空", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", nil)
		h := NewHandler(Config{
			Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB},
			APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
			ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
		})
		h.stats = st
		h.SetUnifiedModels(true)
		upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }

		rec, _ := callEffortChat(t, h, "deepseek-v4.1-flash", map[string]any{"reasoning_effort": " MAX "})
		if rec.Code != http.StatusOK {
			t.Fatalf("无档表兼容透传应成功: code=%d body=%s", rec.Code, rec.Body.String())
		}
		obj := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
		if strField(obj, "reasoning_effort") != " MAX " {
			t.Fatalf("无档表时 reasoning_effort 必须原样透传（含原始空白/大小写），got %q", strField(obj, "reasoning_effort"))
		}

		routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 5})
		if len(routes) != 1 || len(routes[0].Attempts) != 1 {
			t.Fatalf("路由统计异常: %+v", routes)
		}
		a := routes[0].Attempts[0]
		if a.RequestedEffort != "max" {
			t.Fatalf("RequestedEffort 应为规范化后的 max，got %q", a.RequestedEffort)
		}
		if a.EffectiveEffort != "" {
			t.Fatalf("模型未声明档位表时 EffectiveEffort 必须留空（未确认），got %q", a.EffectiveEffort)
		}
	})

	t.Run("pinned缓存模型无档表或未命中模型时EffectiveEffort留空", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", nil)
		h := NewHandler(Config{
			Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB},
			APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
			ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
		})
		h.stats = st
		h.SetUnifiedModels(true)
		upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }

		for _, model := range []string{"workbuddy/deepseek-v4.1-flash", "workbuddy/unlisted-model"} {
			rec, _ := callEffortChat(t, h, model, map[string]any{"reasoning_effort": "max"})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 请求应成功: %d", model, rec.Code)
			}
			obj := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
			if strField(obj, "reasoning_effort") != "max" {
				t.Fatalf("%s 应保持 reasoning_effort=max 透传，got %q", model, strField(obj, "reasoning_effort"))
			}
		}

		routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 5})
		if len(routes) != 2 {
			t.Fatalf("预期 2 条路由记录，got %d", len(routes))
		}
		for _, r := range routes {
			if len(r.Attempts) != 1 {
				t.Fatalf("预期每次 1 次尝试: %+v", r.Attempts)
			}
			a := r.Attempts[0]
			if a.RequestedEffort != "max" || a.EffectiveEffort != "" {
				t.Fatalf("未确认档位的尝试应为 Requested=max Effective=\"\"，got %+v", a)
			}
		}
	})

	t.Run("有档表时精确命中与换档记录EffectiveEffort而none保持原值", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", []string{"low", "none", "high"})
		h := NewHandler(Config{
			Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB},
			APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
			ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
		})
		h.stats = st
		h.SetUnifiedModels(true)
		upWB.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }

		cases := []struct {
			req, wantEff, wantReq string
		}{
			{req: "high", wantEff: "high", wantReq: "high"},
			{req: "max", wantEff: "high", wantReq: "max"},
			{req: "none", wantEff: "none", wantReq: "none"},
		}
		for _, tc := range cases {
			rec, _ := callEffortChat(t, h, "deepseek-v4.1-flash", map[string]any{"reasoning_effort": tc.req})
			if rec.Code != http.StatusOK {
				t.Fatalf("请求 %s 失败: %d", tc.req, rec.Code)
			}
			obj := decodeEffortBody(t, upWB.seenBody[len(upWB.seenBody)-1])
			if strField(obj, "reasoning_effort") != tc.wantEff {
				t.Fatalf("请求 %s 上游实收 %q，want %q", tc.req, strField(obj, "reasoning_effort"), tc.wantEff)
			}
		}

		routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 5})
		if len(routes) != len(cases) {
			t.Fatalf("预期 %d 条路由记录，got %d", len(cases), len(routes))
		}
		got := map[string][2]string{}
		for _, r := range routes {
			a := r.Attempts[0]
			got[a.RequestedEffort] = [2]string{a.RequestedEffort, a.EffectiveEffort}
		}
		for _, tc := range cases {
			pair, ok := got[tc.wantReq]
			if !ok || pair[1] != tc.wantEff {
				t.Fatalf("Requested=%s 的 EffectiveEffort 不符: got=%v want=%q", tc.wantReq, pair, tc.wantEff)
			}
		}
	})

	t.Run("刷新认证失败的尝试不记录EffectiveEffort", func(t *testing.T) {
		st, err := statsEngine.New(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		rtWB, upWB := newEffortTestRuntime(provider.WorkBuddy, "deepseek-v4.1-flash", []string{"low", "high"})
		rtTC, upTC := newEffortTestRuntime(provider.TraeCode, "DeepSeek-V4.1-Flash", []string{"low", "high"})
		// 让 WB token 进入刷新窗口，且刷新必失败。
		for _, a := range rtWB.Pool.List() {
			if acct := rtWB.Pool.AuthByUID(a.UID); acct != nil {
				acct.ExpiresAt = time.Now().Add(time.Minute).Unix()
			}
		}
		upWBRefresh := &effortRefreshFailUpstream{unifiedMockUpstream: upWB, refreshErr: errors.New("synthetic refresh rejected")}
		rtWB.Upstream = upWBRefresh
		upTC.handler = func(uid, body string) (int, string, []byte) { return 200, "", nil }

		h := NewHandler(Config{
			Runtimes: map[provider.Kind]*Runtime{provider.WorkBuddy: rtWB, provider.TraeCode: rtTC},
			APIKey:   "effort-key", HardCooldown: time.Minute, SoftCooldown: time.Second,
			ErrThreshold: 3, ErrCooldown: time.Second, MaxRotate: 3,
		})
		h.stats = st
		h.SetUnifiedModels(true)

		// pinned WB 确保首次（也是唯一可用账号）必走 WB 的刷新失败路径。
		rec, _ := callEffortChat(t, h, "workbuddy/deepseek-v4.1-flash", map[string]any{"reasoning_effort": "high"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("唯一账号刷新失败应返回 503 channel_unavailable: code=%d body=%s", rec.Code, rec.Body.String())
		}
		if len(upWB.seenBody) != 0 {
			t.Fatalf("WB 刷新失败不应向对话上游发送请求，实际发送 %d 次", len(upWB.seenBody))
		}

		routes := st.QueryRoutes(statsEngine.RouteQuery{Limit: 5})
		if len(routes) != 1 || len(routes[0].Attempts) != 1 {
			t.Fatalf("预期 1 次尝试（WB 刷新失败，无号可换）: %+v", routes)
		}
		a := routes[0].Attempts[0]
		if a.Kind != "auth_error" {
			t.Fatalf("尝试分类应为 auth_error，got %+v", a)
		}
		if a.RequestedEffort != "high" {
			t.Fatalf("RequestedEffort 仍应记录原始请求档位 high，got %q", a.RequestedEffort)
		}
		if a.EffectiveEffort != "" {
			t.Fatalf("刷新失败未发送请求的 EffectiveEffort 必须为空，got %q", a.EffectiveEffort)
		}
	})
}
