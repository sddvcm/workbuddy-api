package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

type catalogStubUpstream struct {
	provider.Upstream
	mu     sync.Mutex
	models []provider.ModelInfo
	err    error
	calls  int
}

func (u *catalogStubUpstream) FetchModels(_ *auth.Auth) ([]provider.ModelInfo, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	if u.err != nil {
		return nil, u.err
	}
	return append([]provider.ModelInfo(nil), u.models...), nil
}

func (u *catalogStubUpstream) set(models []provider.ModelInfo, err error) {
	u.mu.Lock()
	u.models = models
	u.err = err
	u.mu.Unlock()
}

func (u *catalogStubUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func newCatalogTestHandler(kind provider.Kind, static, dynamic []provider.ModelInfo) (*Handler, *catalogStubUpstream, *Runtime) {
	p := pool.New("")
	p.Add(&auth.Auth{Kind: kind.String(), UID: "cat-u1", AccessToken: "tok", ExpiresAt: 4102444800})
	up := &catalogStubUpstream{models: dynamic}
	rt := &Runtime{Kind: kind, Pool: p, Upstream: up, StaticModels: static}
	h := NewHandler(Config{
		Runtimes:     map[provider.Kind]*Runtime{kind: rt},
		APIKey:       "cat-key",
		HardCooldown: time.Minute, SoftCooldown: time.Second, ErrThreshold: 3,
		ErrCooldown: time.Second, MaxRotate: 3,
	})
	return h, up, rt
}

func fetchUnifiedIDs(t *testing.T, h *Handler) map[string]bool {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer cat-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]bool, len(out.Data))
	for _, m := range out.Data {
		id, _ := m["id"].(string)
		ids[id] = true
	}
	return ids
}

func TestUnifiedCatalogSwitchThenFirstDynamicFetch(t *testing.T) {
	static := []provider.ModelInfo{{ID: "old-static-model"}}
	h, up, _ := newCatalogTestHandler(provider.QoderCN, static, nil)

	// 开关切换本身只改内存标志：不发网络请求。
	h.SetUnifiedModels(true)
	if got := up.callCount(); got != 0 {
		t.Fatalf("SetUnifiedModels 不应发起网络请求，实际调用 %d 次", got)
	}
	// 开启后上游尚未拉到（初始缓存为空），第一次 GET /v1/models 同步拉取有效动态清单。
	up.set([]provider.ModelInfo{{ID: "Synth-Model-A"}, {ID: "synth-model-b"}}, nil)
	ids := fetchUnifiedIDs(t, h)
	if !ids["synth-model-a"] || !ids["synth-model-b"] || ids["old-static-model"] {
		t.Fatalf("首次动态目录不符合预期: %v", ids)
	}
	_ = fetchUnifiedIDs(t, h)
	if got := up.callCount(); got != 1 {
		t.Fatalf("TTL 内第二次 GET 不应重复拉取，FetchModels 调用=%d", got)
	}
}

func TestUnifiedCatalogDynamicOverridesStaticWithoutUnion(t *testing.T) {
	static := []provider.ModelInfo{{ID: "removed-static-model"}, {ID: "shared-model"}}
	dynamic := []provider.ModelInfo{{ID: "Shared-Model"}, {ID: "only-dynamic-model"}}
	h, _, _ := newCatalogTestHandler(provider.WorkBuddyAI, static, dynamic)
	h.SetUnifiedModels(true)

	ids := fetchUnifiedIDs(t, h)
	if ids["removed-static-model"] {
		t.Fatalf("静态与动态不得求并集，已下线静态型号仍出现: %v", ids)
	}
	if !ids["shared-model"] || !ids["only-dynamic-model"] {
		t.Fatalf("缺少有效动态型号: %v", ids)
	}
	for _, g := range h.unifiedCatalog(false) {
		if g.publicID == "removed-static-model" {
			t.Fatalf("聊天候选目录也不应包含已被动态覆盖下线的型号: %s", g.publicID)
		}
	}
}

func TestUnifiedCatalogRefreshFailureKeepsLastGood(t *testing.T) {
	h, up, rt := newCatalogTestHandler(provider.QoderCOM, []provider.ModelInfo{{ID: "static-fallback-model"}}, []provider.ModelInfo{{ID: "good-model-1"}})
	h.SetUnifiedModels(true)
	if ids := fetchUnifiedIDs(t, h); !ids["good-model-1"] {
		t.Fatalf("首次拉取应成功: %v", ids)
	}

	// 使 TTL 过期且清除失败冷却，模拟一次临时失败。
	rt.mu.Lock()
	rt.fetched = time.Now().Add(-2 * dynamicModelsTTL)
	rt.lastFail = time.Time{}
	rt.mu.Unlock()
	up.set(nil, errors.New("synthetic transient network error"))

	ids := fetchUnifiedIDs(t, h)
	if !ids["good-model-1"] || ids["static-fallback-model"] {
		t.Fatalf("临时刷新失败应保留上次成功的 rt.models 而非静态或空: %v", ids)
	}

	// 再测从未成功过（无 rt.models）且拉取失败时退回静态表。
	rt.mu.Lock()
	rt.models = nil
	rt.fetched = time.Time{}
	rt.lastFail = time.Time{}
	rt.mu.Unlock()
	if ids := fetchUnifiedIDs(t, h); !ids["static-fallback-model"] || ids["good-model-1"] {
		t.Fatalf("无历史成功缓存且刷新失败时应回退静态表: %v", ids)
	}
}

func TestUnifiedCatalogRefreshSuccessRemovesOldModels(t *testing.T) {
	h, up, rt := newCatalogTestHandler(provider.QoderCN, nil, []provider.ModelInfo{{ID: "legacy-model"}})
	h.SetUnifiedModels(true)
	if ids := fetchUnifiedIDs(t, h); !ids["legacy-model"] {
		t.Fatalf("首次拉取应包含 legacy-model: %v", ids)
	}

	// TTL 到期 + 上游删除旧型号，同时模拟新账号加入后的 InvalidateModels。
	rt.mu.Lock()
	rt.fetched = time.Now().Add(-2 * dynamicModelsTTL)
	rt.mu.Unlock()
	up.set([]provider.ModelInfo{{ID: "new-gen-model"}}, nil)
	h.InvalidateModels()

	ids := fetchUnifiedIDs(t, h)
	if ids["legacy-model"] || !ids["new-gen-model"] {
		t.Fatalf("刷新成功/InvalidateModels 后不得保留旧型号: %v", ids)
	}
}

func TestUnifiedCatalogChatHotPathNoRepeatedFetch(t *testing.T) {
	// 场景 1：渠道有静态表，聊天热路径绝不因缓存为空而同步请求上游。
	static := []provider.ModelInfo{{ID: "hot-static-model"}}
	h, up, _ := newCatalogTestHandler(provider.WorkBuddyAI, static, []provider.ModelInfo{{ID: "unused-dynamic"}})
	h.SetUnifiedModels(true)
	for i := 0; i < 5; i++ {
		_ = h.IsUnifiedModel("hot-static-model")
		groups := h.unifiedCatalog(false)
		if len(groups) != 1 || groups[0].publicID != "hot-static-model" {
			t.Fatalf("热路径目录异常: %+v", groups)
		}
	}
	if got := up.callCount(); got != 0 {
		t.Fatalf("有静态表时聊天热路径不应获取动态模型，调用=%d", got)
	}

	// 场景 2：无静态表、缓存为空，热路径只尝试一次加载，之后命中 rt.models 不重复获取。
	h2, up2, _ := newCatalogTestHandler(provider.QoderCN, nil, []provider.ModelInfo{{ID: "dyn-hot-model"}})
	h2.SetUnifiedModels(true)
	for i := 0; i < 5; i++ {
		groups := h2.unifiedCatalog(false)
		if len(groups) != 1 || groups[0].publicID != "dyn-hot-model" {
			t.Fatalf("无静态表时热路径首次应加载动态模型: %+v", groups)
		}
	}
	if got := up2.callCount(); got != 1 {
		t.Fatalf("无静态表时热路径应只拉取一次，实际=%d", got)
	}

	// 场景 3：无静态表且上游持续失败，失败冷却期内热路径不重复打上游。
	h3, up3, _ := newCatalogTestHandler(provider.QoderCOM, nil, nil)
	up3.set(nil, errors.New("synthetic fetch failure"))
	h3.SetUnifiedModels(true)
	for i := 0; i < 5; i++ {
		_ = h3.unifiedCatalog(false)
	}
	if got := up3.callCount(); got != 1 {
		t.Fatalf("失败冷却期内热路径不应重复获取，实际=%d", got)
	}
}
