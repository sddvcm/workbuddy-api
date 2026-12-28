package pool

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
)

func authTestAuth(uid string) *auth.Auth { return &auth.Auth{UID: uid} }

// TestCreditDetailRecordsAndPersistsUpdatedAt 锁定余额最后成功更新时间的口径：
// 周期/手动刷新 SetCreditDetail 与签到解冻 ReenableIfCredits 都必须推进 CreditsUpdatedAt，
// 且随 state.json 持久化；纯附加字段不得 bump stateVersion 导致老余额被误判 stale。
func TestCreditDetailRecordsAndPersistsUpdatedAt(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	p := New(fp)
	p.Add(authTestAuth("u1"))
	if st, _ := p.Status("u1"); !st.CreditsUpdatedAt.IsZero() {
		t.Fatalf("未刷新前 CreditsUpdatedAt 应为零值，got %v", st.CreditsUpdatedAt)
	}

	p.SetCreditDetail("u1", 120, 30, 50)
	st, ok := p.Status("u1")
	if !ok || st.CreditsUpdatedAt.IsZero() || st.CreditsStale {
		t.Fatalf("SetCreditDetail 后 CreditsUpdatedAt 应非零且非 stale: %+v", st)
	}
	first := st.CreditsUpdatedAt

	p.ReenableIfCredits("u1", 200, 40, 60)
	st2, _ := p.Status("u1")
	if st2.CreditsUpdatedAt.Before(first) || st2.Credits != 200 {
		t.Fatalf("ReenableIfCredits 应更新 CreditsUpdatedAt 与余额: before=%v after=%v", first, st2.CreditsUpdatedAt)
	}

	// 重新加载持久化文件。
	reloaded := New(fp)
	reloaded.Add(authTestAuth("u1"))
	rst, ok := reloaded.Status("u1")
	if !ok || rst.Credits != 200 || rst.CreditsUpdatedAt.IsZero() {
		t.Fatalf("重载后余额与更新时间应保持: %+v", rst)
	}
	if rst.CreditsStale {
		t.Fatalf("stateVersion 未变化，重载不应被标为 stale")
	}
}

// TestLegacyStateWithoutUpdatedAtKeepsVersion 旧版 state.json 没有 credits_updated_at 字段时
// 按零值加载、沿用原版本号，不触发 CreditsStale（避免升级即把全部历史快照打成待刷新）。
func TestLegacyStateWithoutUpdatedAtKeepsVersion(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "state.json")
	legacy := `{"version":3,"accounts":{"u1":{"credits":88,"expiring":10,"unusable":0,"disabled":false}}}`
	if err := os.WriteFile(fp, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(fp)
	p.Add(authTestAuth("u1"))
	st, ok := p.Status("u1")
	if !ok || st.Credits != 88 || st.CreditsStale {
		t.Fatalf("version=3 旧文件不应标 stale: %+v", st)
	}
	if !st.CreditsUpdatedAt.IsZero() {
		t.Fatalf("旧文件未记录更新时间时 CreditsUpdatedAt 应为零值: %v", st.CreditsUpdatedAt)
	}
	// 首次成功刷新后写入非零时间。
	p.SetCreditDetail("u1", 90, 12, 0)
	if st, _ = p.Status("u1"); st.CreditsUpdatedAt.IsZero() || time.Since(st.CreditsUpdatedAt) > time.Minute {
		t.Fatalf("刷新后应写入新时间: %v", st.CreditsUpdatedAt)
	}
}
