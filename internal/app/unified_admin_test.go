package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/config"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/server"
	statsEngine "workbuddy-api/internal/stats"
)

func newUnifiedAdminTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.AuthDir = filepath.Join(dir, "auths")
	cfg.Listen.Host = "127.0.0.1"
	cfg.Listen.Port = 7863
	cfg.APIKey = "UnifiedTestKey"
	cfg.Compat.ModelMap = map[string]string{"claude-*": "workbuddy/glm-5.2"}
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfg, cfgPath); err != nil {
		t.Fatal(err)
	}

	wbPool := pool.New(filepath.Join(dir, "state-workbuddy.json"))
	wbPool.Add(&auth.Auth{Kind: "workbuddy", UID: "wb-acct-100", RefreshToken: "rt", ExpiresAt: 4102444800})
	tcPool := pool.New(filepath.Join(dir, "state-traecode.json"))
	tcPool.Add(&auth.Auth{Kind: "traecode", UID: "tc-acct-200", RefreshToken: "rt", ExpiresAt: 4102444800})

	h := server.NewHandler(server.Config{
		Runtimes: map[provider.Kind]*server.Runtime{
			provider.WorkBuddy: {
				Kind: provider.WorkBuddy, Pool: wbPool, Upstream: stubUnifiedUpstream{},
				StaticModels: []provider.ModelInfo{
					{ID: "deepseek-v4.1-flash", SupportsTools: true, SupportsReasoning: true},
					{ID: "deepseek-unpriced", SupportsTools: false},
				},
			},
			provider.TraeCode: {
				Kind: provider.TraeCode, Pool: tcPool, Upstream: stubUnifiedUpstream{},
				StaticModels: []provider.ModelInfo{
					{ID: "deepseek-v4.1-flash", SupportsTools: true},
				},
			},
		},
	})

	a, err := New(Options{
		ConfigPath: cfgPath,
		Config:     cfg,
		Runtimes: map[provider.Kind]*Runtime{
			provider.WorkBuddy: {Kind: provider.WorkBuddy, Pool: wbPool, Upstream: stubUnifiedUpstream{}},
			provider.TraeCode:  {Kind: provider.TraeCode, Pool: tcPool, Upstream: stubUnifiedUpstream{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.SetHandler(h)
	a.pricingCache = []provider.ModelPricing{
		{Model: "deepseek-v4.1-flash", Channel: "workbuddy", Rate: 0.11},
		{Model: "deepseek-v4.1-flash", Channel: "traecode", Rate: 0.06},
		{Model: "deepseek-unpriced", Channel: "workbuddy", Rate: 0, Explicit: boolPtr(false)},
	}
	a.pricingFetched = time.Now()
	return a
}

type stubUnifiedUpstream struct{ provider.Upstream }

func (stubUnifiedUpstream) FetchModelPricing(*auth.Auth) ([]provider.ModelPricing, error) {
	return nil, nil
}

func TestUnifiedSwitchHotUpdateOmissionAndAtomicSave(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	h := a.handler
	if h.UnifiedModels() {
		t.Fatal("默认统一开关应为关闭")
	}

	uOn := true
	if _, err := a.SetCompatWithUnified("workbuddy", 32000, map[string]string{"claude-*": "workbuddy/glm-5.2"}, &uOn); err != nil {
		t.Fatal(err)
	}
	if !h.UnifiedModels() || !a.GetState().Compat.UnifiedModels {
		t.Fatal("开启统一开关后未热更新到 handler 或 State")
	}

	// 旧调用 SetCompat（不携带开关）不得把已开启的开关重置回 false。
	if err := a.SetCompat("workbuddy", 32000, map[string]string{"claude-*": "workbuddy/glm-5.2"}); err != nil {
		t.Fatal(err)
	}
	if !h.UnifiedModels() {
		t.Fatal("旧调用 SetCompat 未传开关时错误地重置了统一开关")
	}

	// HTTP POST /api/config/compat 未传 unified_models 时同样保持。
	mux := http.NewServeMux()
	a.HandleAPI(mux)
	body := []byte(`{"default_channel":"workbuddy","max_tokens_cap":32000,"model_map":{"claude-*":"workbuddy/glm-5.2"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/config/compat", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config/compat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !h.UnifiedModels() {
		t.Fatal("旧格式 HTTP 请求未传开关时不应保持原开关")
	}

	// 关闭后恢复原有状态且映射保留。
	uOff := false
	if _, err := a.SetCompatWithUnified("workbuddy", 32000, map[string]string{"claude-*": "workbuddy/glm-5.2"}, &uOff); err != nil {
		t.Fatal(err)
	}
	if h.UnifiedModels() {
		t.Fatal("关闭开关未热更新到 handler")
	}
	reloaded, err := config.Load(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Compat.UnifiedModels || reloaded.Compat.ModelMap["claude-*"] != "workbuddy/glm-5.2" {
		t.Fatalf("关闭持久化或原映射保留失败: %+v", reloaded.Compat)
	}

	// 落盘失败时不半切换：把 cfgPath 指到已存在的目录使 Save 失败。
	badPath := filepath.Join(filepath.Dir(a.cfgPath), "block-dir")
	if err := os.Mkdir(badPath, 0o755); err != nil {
		t.Fatal(err)
	}
	origPath := a.cfgPath
	a.mu.Lock()
	a.cfgPath = badPath
	a.mu.Unlock()
	_, err = a.SetCompatWithUnified("workbuddy", 32000, nil, &uOn)
	a.mu.Lock()
	a.cfgPath = origPath
	a.mu.Unlock()
	if err == nil {
		t.Fatal("预期配置写盘失败，但返回了 nil")
	}
	if h.UnifiedModels() || a.cfg.Compat.UnifiedModels {
		t.Fatal("配置落盘失败时统一开关被半切换")
	}
}

func TestUnifiedModelsJSONDedupAndUnpriced(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	u := true
	if _, err := a.SetCompatWithUnified("workbuddy", 32000, nil, &u); err != nil {
		t.Fatal(err)
	}

	// 费率表展示保留两个渠道各自的行与倍率（供比价），不因统一模式全局去重。
	fees := a.FeesInfo()
	chs := fees["channels"].([]feesChannel)
	var foundRates []float64
	for _, ch := range chs {
		for _, m := range ch.Models {
			if m.Model == "deepseek-v4.1-flash" {
				foundRates = append(foundRates, m.Rate)
			}
		}
	}
	if len(foundRates) != 2 {
		t.Fatalf("统一模式下费率表应保留两个渠道的同名模型倍率供比价，得到 %v", foundRates)
	}

	// 预览与导出：按版本去重，包含未定价模型 deepseek-unpriced。
	pv, err := a.previewWorkBuddyModelsJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.UnifiedModels || pv.WillWrite != 2 {
		t.Fatalf("统一模式预览期望 2 个去重模型（含未定价），得到 %+v", pv)
	}

	tmpFile := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(tmpFile, []byte(`[{"id":"user-custom"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := a.writeWorkBuddyModelsJSONTo(tmpFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Backup == "" || res.Count != 2 {
		t.Fatalf("导出结果不符合预期: %+v", res)
	}
	raw, _ := os.ReadFile(tmpFile)
	var entries []WorkBuddyModelEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	ids := map[string]WorkBuddyModelEntry{}
	for _, e := range entries {
		ids[e.ID] = e
		if strings.Contains(e.ID, "/") || strings.Contains(e.ID, "(") {
			t.Fatalf("统一导出条目不应含渠道前缀或倍率后缀: %q", e.ID)
		}
	}
	if _, ok := ids["deepseek-v4.1-flash"]; !ok {
		t.Fatalf("缺少 deepseek-v4.1-flash: %s", raw)
	}
	if _, ok := ids["deepseek-unpriced"]; !ok {
		t.Fatalf("统一导出应包含未定价模型 deepseek-unpriced: %s", raw)
	}
	if !ids["deepseek-v4.1-flash"].SupportsToolCall {
		t.Fatal("合并后能力应取各渠道并集（SupportsToolCall）")
	}

	// 关闭后恢复原有导出预览口径（未定价计入 Skipped）。
	uOff := false
	if _, err := a.SetCompatWithUnified("workbuddy", 32000, nil, &uOff); err != nil {
		t.Fatal(err)
	}
	pv2, err := a.previewWorkBuddyModelsJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	if pv2.UnifiedModels || pv2.WillWrite != 2 || pv2.Skipped < 1 {
		t.Fatalf("关闭统一模式后预览未恢复原有口径: %+v", pv2)
	}
}

func TestRouteLogsAdminEndpointRedactionAndFilter(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	if a.stats == nil {
		t.Fatal("stats 未初始化")
	}
	const rawUID = "wb-acct-1606848467182378"
	a.stats.RecordRoute("req-http-1", "deepseek-v4.1-flash", []statsEngine.RouteAttempt{
		{Channel: "traecode", Account: rawUID, Model: "deepseek-v4.1-flash", Kind: "rate_limit", Status: 429, DurationMS: 120},
		{Channel: "workbuddy", Account: "wb-acct-9999", Model: "deepseek-v4.1-flash", Kind: "ok", Status: 200, DurationMS: 400},
	}, true)

	mux := http.NewServeMux()
	a.HandleAPI(mux)
	req := httptest.NewRequest(http.MethodGet, "/api/stats/routes?fail_channel=traecode&limit=20", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/stats/routes status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, rawUID) || strings.Contains(body, "wb-acct-9999") {
		t.Fatalf("接口泄露了原始账号 UID: %s", body)
	}
	if !strings.Contains(body, "req-http-1") || !strings.Contains(body, "acct-") {
		t.Fatalf("接口未返回预期的路由尝试记录: %s", body)
	}

	reqFail := httptest.NewRequest(http.MethodGet, "/api/stats/routes?only_failed=1", nil)
	recFail := httptest.NewRecorder()
	mux.ServeHTTP(recFail, reqFail)
	var decoded struct {
		Rows []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(recFail.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Rows) != 0 {
		t.Fatalf("only_failed=1 不应返回切换后成功的请求: %s", recFail.Body.String())
	}
}

func TestUnifiedConcurrentLegacySavesNeverResetSwitch(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	uOn := true
	if _, err := a.SetCompatWithUnified("workbuddy", 32000, nil, &uOn); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 旧前端/旧调用方并发保存其它 compat 项（unifiedModels=nil）
			_, _ = a.SetCompatWithUnified("workbuddy", 32000, map[string]string{"claude-*": "workbuddy/glm-5.2"}, nil)
		}()
	}
	wg.Wait()
	if !a.handler.UnifiedModels() || !a.GetState().Compat.UnifiedModels {
		t.Fatal("并发旧调用保存 compat 不应把已开启的统一开关重置")
	}
}

// TestCompatConcurrentSaveAndStateReadRace 并发保存 compat（含开关、映射）与
// GetState / FeesInfo / unifiedEnabledNow / 状态轮询读取，用于 -race 回归。
func TestCompatConcurrentSaveAndStateReadRace(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	mux := panelMux(a)

	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				st := a.GetState()
				for _, v := range st.Compat.ModelMap {
					if v != "workbuddy/glm-5.2" && v != "workbuddy/deepseek-v4.1-flash" {
						t.Errorf("读到不完整的 ModelMap 值: %q", v)
						return
					}
				}
				_ = a.FeesInfo()
				_ = a.unifiedEnabledNow()
				_ = doReq(mux, "GET", "/api/state", "", nil)
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}

	var writers sync.WaitGroup
	for w := 0; w < 3; w++ {
		writers.Add(1)
		go func(id int) {
			defer writers.Done()
			for i := 0; i < 25; i++ {
				u := (i+id)%2 == 0
				_, err := a.SetCompatWithUnified("workbuddy", 32000+i,
					map[string]string{"claude-*": "workbuddy/glm-5.2"}, &u)
				if err != nil {
					t.Errorf("SetCompatWithUnified: %v", err)
					return
				}
			}
		}(w)
	}
	writers.Wait()
	close(stop)
	readers.Wait()

	// 保存返回后：内存开关与内层 Handler 必须一致。
	st := a.GetState()
	if st.Compat.UnifiedModels != a.handler.UnifiedModels() {
		t.Fatalf("保存结束后开关不一致: state=%v handler=%v", st.Compat.UnifiedModels, a.handler.UnifiedModels())
	}
}

// TestCompatConcurrentSavesSerializeCallbacks 验证回调注入并发安全，且每次保存完成后
// handler / 内存 / 回调值按保存顺序串行生效，不残留先发起后完成的旧值。
func TestCompatConcurrentSavesSerializeCallbacks(t *testing.T) {
	a := newUnifiedAdminTestApp(t)
	var cbUnified atomic.Bool
	var inCallback atomic.Int32
	var lastCap atomic.Int64
	a.SetUnifiedModelsSyncer(func(enabled bool) {
		if n := inCallback.Add(1); n != 1 {
			t.Errorf("热更新回调发生并发交错: %d", n)
		}
		defer inCallback.Add(-1)
		cbUnified.Store(enabled)
		if got := a.handler.UnifiedModels(); got != enabled {
			t.Errorf("unifiedSyncer 时 handler=%v, want %v", got, enabled)
		}
		if got := a.GetState().Compat.UnifiedModels; got != enabled {
			t.Errorf("unifiedSyncer 时 state=%v, want %v", got, enabled)
		}
	})
	a.SetCompatSyncer(func(defaultChannel string, maxTokensCap int, modelMap map[string]string) {
		if n := inCallback.Add(1); n != 1 {
			t.Errorf("compatSyncer 发生并发交错: %d", n)
		}
		defer inCallback.Add(-1)
		// 模拟回调耗时，放大交错窗口；串行锁保护下不会与其它写者重叠。
		time.Sleep(time.Millisecond)
		lastCap.Store(int64(maxTokensCap))
		if got := a.GetState().Compat.MaxTokensCap; got != maxTokensCap {
			t.Errorf("compatSyncer 时 state.MaxTokensCap=%d, want %d", got, maxTokensCap)
		}
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			u := i%2 == 0
			got, err := a.SetCompatWithUnified("workbuddy", 1000+i,
				map[string]string{fmt.Sprintf("m-%d", i): "workbuddy/glm-5.2"}, &u)
			if err != nil {
				t.Errorf("save %d: %v", i, err)
			}
			if got != u {
				t.Errorf("save %d 返回 %v, want %v", i, got, u)
			}
		}(i)
	}
	wg.Wait()
	st := a.GetState()
	if cbUnified.Load() != st.Compat.UnifiedModels || cbUnified.Load() != a.handler.UnifiedModels() {
		t.Fatalf("最终回调/状态/handler 开关不一致: cb=%v state=%v h=%v",
			cbUnified.Load(), st.Compat.UnifiedModels, a.handler.UnifiedModels())
	}
	if lastCap.Load() != int64(st.Compat.MaxTokensCap) {
		t.Fatalf("最终回调 cap=%d 与状态 cap=%d 不一致", lastCap.Load(), st.Compat.MaxTokensCap)
	}
}

// TestAppCloseIdempotentWithConcurrentLogWrites 并发 Close、日志写入与 /api/quit
// 触发的停机不得产生数据竞争或 panic。
func TestAppCloseIdempotentWithConcurrentLogWrites(t *testing.T) {
	a := newPanelApp(t, "127.0.0.1", "")
	// 本用例直接并发调 Close（不开 /api/quit，避免触发真实 Quit→os.Exit）。
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				log.Printf("concurrent close log test worker=%d iter=%d", i, j)
				if j == 10 {
					a.Close()
				}
			}
		}(i)
	}
	wg.Wait()
	a.Close()
	a.logMu.Lock()
	f := a.logFile
	a.logMu.Unlock()
	if f != nil {
		t.Fatal("Close 后 logFile 应为 nil")
	}
}
