package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/config"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
	"workbuddy-api/internal/server"
)

type feesPublicUpstream struct{ provider.Upstream }

func (feesPublicUpstream) FetchModelPricing(*auth.Auth) ([]provider.ModelPricing, error) {
	return nil, nil
}

// newFeesPublicTestApp 只使用临时目录、内存池与静态模型；预填新鲜费率缓存，
// 使 FeesInfo 不会因空缓存/过期缓存触发后台网络刷新。
func newFeesPublicTestApp(t *testing.T) (*App, *server.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.AuthDir = filepath.Join(dir, "auths")
	cfg.Listen.Host = "127.0.0.1"
	cfg.Listen.Port = 7863
	cfg.APIKey = "fees-public-test-key"
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfg, cfgPath); err != nil {
		t.Fatal(err)
	}

	runtimes := map[provider.Kind]*server.Runtime{
		provider.WorkBuddy: {
			Kind: provider.WorkBuddy, Pool: pool.New(filepath.Join(dir, "wb-state.json")),
			Upstream: feesPublicUpstream{},
			StaticModels: []provider.ModelInfo{
				{ID: "DeepSeek-V4.1-Flash", ContextWindow: 128000, ContextFromAPI: true},
			},
		},
		provider.Raccoon: {
			Kind: provider.Raccoon, Pool: pool.New(filepath.Join(dir, "rc-state.json")),
			Upstream: feesPublicUpstream{},
			StaticModels: []provider.ModelInfo{
				{ID: "sn-deepseek-v4-1-flash", ContextWindow: 64000},
				{ID: "sn-kimi-k3"},
			},
		},
	}
	runtimes[provider.WorkBuddy].Pool.Add(&auth.Auth{
		Kind: "workbuddy", UID: "fees-wb", RefreshToken: "synthetic", ExpiresAt: 4102444800,
	})
	runtimes[provider.Raccoon].Pool.Add(&auth.Auth{
		Kind: "raccoon", UID: "fees-rc", RefreshToken: "synthetic", ExpiresAt: 4102444800,
	})

	h := server.NewHandler(server.Config{Runtimes: runtimes})
	h.SetUnifiedModels(false)
	a, err := New(Options{ConfigPath: cfgPath, Config: cfg, Handler: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.pricingCache = []provider.ModelPricing{
		{Channel: "workbuddy", Model: "DeepSeek-V4.1-Flash", Rate: 0.08},
		{Channel: "raccoon", Model: "sn-deepseek-v4-1-flash", Rate: 0.11},
		// 公开名作为另一条伪费率，验证定价查找仍严格按原始 Model 匹配。
		{Channel: "raccoon", Model: "deepseek-v4.1-flash", Rate: 9.99},
	}
	a.pricingFetched = time.Now()
	return a, h
}

func findFeesChannelRow(t *testing.T, channels []feesChannel, kind provider.Kind, rawModel string) feesModelRow {
	t.Helper()
	for _, ch := range channels {
		if ch.Channel != kind.String() {
			continue
		}
		for _, row := range ch.Models {
			if row.Model == rawModel {
				return row
			}
		}
	}
	t.Fatalf("未找到费率行 %s/%s: %+v", kind, rawModel, channels)
	return feesModelRow{}
}

func TestFeesBuildKeepsRawModelAndAddsPublicID(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.WorkBuddy: {{ID: "DeepSeek-V4.1-Flash", ContextWindow: 128000, ContextFromAPI: true}},
		provider.Raccoon: {
			{ID: "sn-deepseek-v4-1-flash"},
			{ID: "sn-kimi-k3"},
		},
	}
	pricing := []provider.ModelPricing{
		{Channel: "workbuddy", Model: "DeepSeek-V4.1-Flash", Rate: 0.08},
		{Channel: "raccoon", Model: "sn-deepseek-v4-1-flash", Rate: 0.11},
		{Channel: "raccoon", Model: "deepseek-v4.1-flash", Rate: 9.99},
	}
	chs := buildFeesChannels(models, pricing, []provider.Kind{provider.WorkBuddy, provider.Raccoon})

	wb := findFeesChannelRow(t, chs, provider.WorkBuddy, "DeepSeek-V4.1-Flash")
	if wb.PublicID != "deepseek-v4.1-flash" || !wb.Priced || wb.Rate != 0.08 {
		t.Fatalf("workbuddy 行应保留原始大小写并按原始 ID 配价: %+v", wb)
	}
	rc := findFeesChannelRow(t, chs, provider.Raccoon, "sn-deepseek-v4-1-flash")
	if rc.PublicID != "deepseek-v4.1-flash" || !rc.Priced || rc.Rate != 0.11 {
		t.Fatalf("raccoon 别名应映射公开 ID，但费率仍按原始 ID 精确匹配: %+v", rc)
	}
	kimi := findFeesChannelRow(t, chs, provider.Raccoon, "sn-kimi-k3")
	if kimi.PublicID != "kimi-k3" || kimi.Priced {
		t.Fatalf("未定价 raccoon 别名应仅补 PublicID，不应误配公开名费率: %+v", kimi)
	}
}

func TestFeesInfoUnifiedToggleRefreshAndExportKeepPublicID(t *testing.T) {
	a, h := newFeesPublicTestApp(t)

	feesOff := a.FeesInfo()
	if feesOff["unified_models"].(bool) {
		t.Fatal("初始应为旧模式")
	}
	chsOff := feesOff["channels"].([]feesChannel)
	rcOff := findFeesChannelRow(t, chsOff, provider.Raccoon, "sn-deepseek-v4-1-flash")
	if rcOff.PublicID != "deepseek-v4.1-flash" || rcOff.Rate != 0.11 {
		t.Fatalf("旧模式 FeesInfo 也应携带正确的 PublicID 与倍率: %+v", rcOff)
	}

	// 旧模式导出保持带渠道前缀、倍率后缀与原始大小写。
	legacyPath := filepath.Join(t.TempDir(), "legacy-models.json")
	if _, err := a.writeWorkBuddyModelsJSONTo(legacyPath, nil); err != nil {
		t.Fatal(err)
	}
	rawLegacy, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawLegacy), "raccoon/sn-deepseek-v4-1-flash (0.11x)") {
		t.Fatalf("旧模式导出不应被 PublicID 改变: %s", rawLegacy)
	}

	uOn := true
	if _, err := a.SetCompatWithUnified("", 32000, map[string]string{}, &uOn); err != nil {
		t.Fatal(err)
	}
	if !h.UnifiedModels() {
		t.Fatal("开启统一模式未同步到 handler")
	}

	// 模拟刷新费率（后台刷新完成后前端重新拉取 FeesInfo）：统一标记与公开 ID 均不得回退。
	feesOn := a.FeesInfo()
	if !feesOn["unified_models"].(bool) {
		t.Fatal("统一模式下 FeesInfo 回退为旧模式")
	}
	chsOn := feesOn["channels"].([]feesChannel)
	rcOn := findFeesChannelRow(t, chsOn, provider.Raccoon, "sn-deepseek-v4-1-flash")
	if rcOn.Model != "sn-deepseek-v4-1-flash" || rcOn.PublicID != "deepseek-v4.1-flash" || rcOn.Rate != 0.11 {
		t.Fatalf("统一模式费率行展示/定价与公开复制字段不符: %+v", rcOn)
	}
	wbOn := findFeesChannelRow(t, chsOn, provider.WorkBuddy, "DeepSeek-V4.1-Flash")
	if wbOn.Model != "DeepSeek-V4.1-Flash" || wbOn.PublicID != "deepseek-v4.1-flash" {
		t.Fatalf("大小写原始 ID 与 PublicID 关系不符: %+v", wbOn)
	}

	// 统一导出与费率行 PublicID 同源：raccoon 别名与小写版本名归并为一个条目。
	unifiedPath := filepath.Join(t.TempDir(), "unified-models.json")
	res, err := a.writeWorkBuddyModelsJSONTo(unifiedPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Count != 2 {
		t.Fatalf("统一导出应按公开版本去重为 2 条，实得 %+v", res)
	}
	rawUnified, err := os.ReadFile(unifiedPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries []WorkBuddyModelEntry
	if err := json.Unmarshal(rawUnified, &entries); err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]bool, len(entries))
	for _, e := range entries {
		ids[e.ID] = true
	}
	if !ids["deepseek-v4.1-flash"] || !ids["kimi-k3"] || ids["sn-deepseek-v4-1-flash"] || ids["DeepSeek-V4.1-Flash"] {
		t.Fatalf("统一导出模型 ID 未使用 PublicModelID 规范化: %s", rawUnified)
	}

	// 关闭统一模式后旧模式导出仍回原始渠道前缀格式，再开启也不回退。
	uOff := false
	if _, err := a.SetCompatWithUnified("", 32000, map[string]string{}, &uOff); err != nil {
		t.Fatal(err)
	}
	legacyAgain := filepath.Join(t.TempDir(), "legacy-again.json")
	if _, err := a.writeWorkBuddyModelsJSONTo(legacyAgain, nil); err != nil {
		t.Fatal(err)
	}
	againRaw, _ := os.ReadFile(legacyAgain)
	if !strings.Contains(string(againRaw), "raccoon/sn-deepseek-v4-1-flash (0.11x)") {
		t.Fatalf("关闭统一模式后导出未恢复旧口径: %s", againRaw)
	}
}

func TestFeesUnifiedConflictsUseChannelKindForAliases(t *testing.T) {
	a, _ := newFeesPublicTestApp(t)
	// 直接基于 raccoon 别名缓存计算冲突：公开名应视为统一版本名，别名本身不应被误判为公开版本名。
	modelMap := map[string]string{
		"deepseek-v4.1-flash":    "workbuddy/glm-5.2",
		"sn-deepseek-v4-1-flash": "workbuddy/glm-5.2",
		"KIMI-K3":                "workbuddy/glm-5.2",
	}
	warns := a.unifiedMapConflictsWith(a.handler, true, "kimi-k3", modelMap)
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, `映射 "deepseek-v4.1-flash" 与统一版本名同名`) {
		t.Fatalf("raccoon 别名对应的公开版本名冲突未识别: %v", warns)
	}
	if !strings.Contains(joined, `映射 "KIMI-K3" 与统一版本名同名`) || !strings.Contains(joined, `默认渠道名 "kimi-k3" 与模型版本名 "kimi-k3" 同名`) {
		t.Fatalf("冲突比较大小写规范化不符合预期: %v", warns)
	}
	if strings.Contains(joined, `映射 "sn-deepseek-v4-1-flash" 与统一版本名同名`) {
		t.Fatalf("供应商专用别名本身不应被当作统一公开版本名: %v", warns)
	}
	if got := a.unifiedMapConflictsWith(a.handler, false, "kimi-k3", modelMap); got != nil {
		t.Fatalf("关闭统一模式不应产生冲突提示: %v", got)
	}
}
