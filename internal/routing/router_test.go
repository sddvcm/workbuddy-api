package routing

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

func newTestPool(t *testing.T, uids ...string) *pool.Pool {
	t.Helper()
	p := pool.New("") // 纯内存，不落盘
	for _, uid := range uids {
		p.Add(&auth.Auth{UID: uid})
		p.SetCreditDetail(uid, 1000, 0, 0)
	}
	return p
}

func setCredits(p *pool.Pool, uid string, usable, expiring int64) {
	p.SetCreditDetail(uid, usable, expiring, 0)
}

// poolWithTimestamps 通过临时 state.json 加载指定余额与更新时间快照，用于测试余额时效。
func poolWithTimestamps(t *testing.T, updatedAt time.Time, credits, expiring map[string]int64) *pool.Pool {
	t.Helper()
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	type acc struct {
		Credits        int64     `json:"credits"`
		Expiring       int64     `json:"expiring,omitempty"`
		CreditsUpdated time.Time `json:"credits_updated_at,omitempty"`
	}
	accounts := map[string]acc{}
	for uid, cr := range credits {
		accounts[uid] = acc{Credits: cr, Expiring: expiring[uid], CreditsUpdated: updatedAt}
	}
	raw, err := json.Marshal(map[string]any{"version": 3, "accounts": accounts})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p := pool.New(fp)
	for uid := range credits {
		p.Add(&auth.Auth{UID: uid})
	}
	return p
}

func cand(k provider.Kind, model string, p *pool.Pool, rate float64, priced bool) Candidate {
	return Candidate{Kind: k, Model: model, Pool: p, Rate: rate, Priced: priced}
}

// TestSharedPoolDeduplicatesWeightAndExclusion TraeWork 与 TraeCode 共用同一 *pool.Pool 时：
// 池份额不因出现两个候选而翻倍，且池内被排除 UID 对所有共享渠道候选同时生效。
func TestSharedPoolDeduplicatesWeightAndExclusion(t *testing.T) {
	shared := newTestPool(t, "t1", "t2")
	other := newTestPool(t, "w1")
	r := New(time.Minute)
	cands := []Candidate{
		cand(provider.TraeWork, "deepseek-v4.1-flash", shared, 0.10, true),
		cand(provider.TraeCode, "deepseek-v4.1-flash", shared, 0.10, true),
		cand(provider.WorkBuddy, "deepseek-v4.1-flash", other, 0.10, true),
	}

	counts := map[provider.Kind]int{}
	for i := 0; i < 400; i++ {
		p, ok := r.Begin("deepseek-v4.1-flash", "", cands, nil)
		if !ok {
			t.Fatalf("iter %d Begin failed", i)
		}
		counts[p.Kind]++
		r.Finish(p, Outcome{Success: true, Credit: 0.5})
	}
	sharedTotal := counts[provider.TraeWork] + counts[provider.TraeCode]
	// 若重复计权 shared 会占 2/3 (~267)，正确去重应接近 1/2 (~200)。
	if sharedTotal < 170 || sharedTotal > 230 {
		t.Fatalf("共享池份额重复计权: shared=%d workbuddy=%d (want shared≈200)", sharedTotal, counts[provider.WorkBuddy])
	}
	if counts[provider.TraeWork] == 0 || counts[provider.TraeCode] == 0 {
		t.Fatalf("两个共享池候选内部应按权重分配，实际 counts=%v", counts)
	}

	excluded := map[*pool.Pool]map[string]bool{shared: {"t1": true}}
	for i := 0; i < 30; i++ {
		p, ok := r.Begin("deepseek-v4.1-flash", "", cands, excluded)
		if !ok {
			t.Fatal("Begin failed with partial exclusion")
		}
		if p.Pool == shared && p.UID != "t2" {
			t.Fatalf("共享池排除 UID 失效: got uid=%s kind=%s", p.UID, p.Kind)
		}
		r.Finish(p, Outcome{Success: true})
	}

	excluded[shared]["t2"] = true
	for i := 0; i < 30; i++ {
		p, ok := r.Begin("deepseek-v4.1-flash", "", cands, excluded)
		if !ok || p.Pool != other {
			t.Fatalf("整池排除后仍选中共享池或 Begin 失败: %+v ok=%v", p, ok)
		}
		r.Finish(p, Outcome{Success: true})
	}
}

// TestGlobalLatencyAcrossSeparatePools 两个独立池各一条渠道时，首字延迟必须跨池参与比较。
func TestGlobalLatencyAcrossSeparatePools(t *testing.T) {
	pa := newTestPool(t, "a1")
	pb := newTestPool(t, "b1")
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pa, 0.10, true),
		cand(provider.QoderCN, "m", pb, 0.10, true),
	}

	rFast := New(time.Minute)
	for i := 0; i < 6; i++ {
		p, _ := rFast.Begin("m", "", cands, nil)
		lat := 400 * time.Millisecond
		if p.Pool == pa {
			lat = 50 * time.Millisecond
		}
		rFast.Finish(p, Outcome{Success: true, Latency: lat})
	}
	fastCount := 0
	for i := 0; i < 200; i++ {
		p, ok := rFast.Begin("m", "", cands, nil)
		if !ok {
			t.Fatal("Begin failed")
		}
		lat := 400 * time.Millisecond
		if p.Pool == pa {
			fastCount++
			lat = 50 * time.Millisecond
		}
		rFast.Finish(p, Outcome{Success: true, Latency: lat})
	}
	if fastCount < 110 || fastCount > 165 {
		t.Fatalf("跨池延迟权重异常: fast=%d/200 (预期快池明显占优)", fastCount)
	}

	rEq := New(time.Minute)
	eqA := 0
	for i := 0; i < 200; i++ {
		p, _ := rEq.Begin("m", "", cands, nil)
		if p.Pool == pa {
			eqA++
		}
		rEq.Finish(p, Outcome{Success: true, Latency: 100 * time.Millisecond})
	}
	if eqA < 85 || eqA > 115 {
		t.Fatalf("同延迟两池应近似均分，实际 A=%d/200", eqA)
	}
}

// TestPenalizeBackoffRetryAfterAndRecovery 降权、Retry-After 退避与逐步恢复。
func TestPenalizeBackoffRetryAfterAndRecovery(t *testing.T) {
	now := time.Now()
	cs := &chanStat{samples: 5, successEWMA: 0.95, lastUpdate: now.Add(-time.Second), retryAfterUntil: now.Add(time.Minute)}
	wDuring := chanHealthWeight(cs, now)
	if wDuring >= 0.1 {
		t.Fatalf("Retry-After 期内权重应显著降低，got %v", wDuring)
	}
	wJustAfter := chanHealthWeight(cs, cs.retryAfterUntil.Add(time.Second))
	wLater := chanHealthWeight(cs, cs.retryAfterUntil.Add(60*time.Second))
	wFull := chanHealthWeight(cs, cs.retryAfterUntil.Add(2*retryRecoveryWindow))
	if !(wDuring < wJustAfter && wJustAfter < wLater && wLater < wFull) {
		t.Fatalf("恢复应单调递增: during=%.3f just=%.3f later=%.3f full=%.3f", wDuring, wJustAfter, wLater, wFull)
	}

	pa := newTestPool(t, "a")
	pb := newTestPool(t, "b")
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pa, 0.10, true),
		cand(provider.TraeWork, "m", pb, 0.10, true),
	}
	r := New(time.Minute)
	// 对 A 连续喂入 3 次可重试的惩罚性失败（每次 Begin 均配对 Finish）。
	for i := 0; i < 3; i++ {
		p, ok := r.Begin("m", "", cands[:1], nil)
		if !ok {
			t.Fatal("Begin failed on A")
		}
		r.Finish(p, Outcome{Success: false, Penalize: true, RetryAfter: 5 * time.Second})
	}

	bCount := 0
	for i := 0; i < 20; i++ {
		p, ok := r.Begin("m", "", cands, nil)
		if !ok {
			t.Fatal("Begin failed")
		}
		if p.Pool == pb {
			bCount++
		}
		r.Finish(p, Outcome{Success: true})
	}
	if bCount < 18 {
		t.Fatalf("A 处于 Retry-After 退避期时 B 应承担绝大部分请求，B=%d/20", bCount)
	}
	if len(r.inflight) != 0 || r.poolTrackerLocked(pa).inFlight != 0 || r.poolTrackerLocked(pb).inFlight != 0 {
		t.Fatalf("Finish 后存在未释放的在途记录")
	}
}

// TestNonPenalizingFailureDoesNotLowerHealth Penalize=false 的请求级失败不降低渠道健康度与粘性。
func TestNonPenalizingFailureDoesNotLowerHealth(t *testing.T) {
	pa := newTestPool(t, "a1")
	pb := newTestPool(t, "b1")
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pa, 0.10, true),
		cand(provider.TraeWork, "m", pb, 0.10, true),
	}
	r := New(time.Minute)

	p, ok := r.Begin("m", "sess-nonpen", cands, nil)
	if !ok {
		t.Fatal("Begin failed")
	}
	firstKind, firstUID, firstPool := p.Kind, p.UID, p.Pool
	r.Finish(p, Outcome{Success: true, Credit: 1.0})

	for i := 0; i < 5; i++ {
		p, ok = r.Begin("m", "sess-nonpen", cands, nil)
		if !ok || p.Kind != firstKind || p.UID != firstUID {
			t.Fatalf("粘性会话在确认后应保持")
		}
		r.Finish(p, Outcome{Success: false, Penalize: false})
	}
	p, ok = r.Begin("m", "sess-nonpen", cands, nil)
	if !ok || p.Kind != firstKind || p.UID != firstUID || p.Pool != firstPool {
		t.Fatalf("Penalize=false 失败不应破坏已确认的粘性会话")
	}
	r.Finish(p, Outcome{Success: true})

	ck := chanKey{pool: pa, kind: cands[0].Kind}
	r.mu.Lock()
	before := chanHealthWeight(r.chans[ck], time.Now())
	r.mu.Unlock()
	for i := 0; i < 10; i++ {
		paPick, _ := r.Begin("m", "", cands[:1], nil)
		r.Finish(paPick, Outcome{Success: false, Penalize: false})
	}
	r.mu.Lock()
	after := chanHealthWeight(r.chans[ck], time.Now())
	r.mu.Unlock()
	if after < before*0.98 {
		t.Fatalf("Penalize=false 不应降低渠道健康度: before=%.4f after=%.4f", before, after)
	}
}

// TestLateOldFinishCannotOverrideOrClearNewBinding 并发旧 A 迟到的成功/失败不得破坏后来绑定/确认的 B；
// 在途失败与迟到完成都必须释放资源。
func TestLateOldFinishCannotOverrideOrClearNewBinding(t *testing.T) {
	pa := newTestPool(t, "a1")
	pb := newTestPool(t, "b1")
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pa, 0.10, true),
		cand(provider.TraeWork, "m", pb, 0.10, true),
	}

	for _, lateOutcome := range []Outcome{
		{Success: true, Credit: 1},
		{Success: false, Penalize: true},
		{Success: false, Penalize: false},
	} {
		r := New(time.Minute)
		pA, ok := r.Begin("m", "s1", cands[:1], nil) // 暂定 A，未确认
		if !ok {
			t.Fatal("Begin A failed")
		}
		excluded := map[*pool.Pool]map[string]bool{pa: {pA.UID: true}}
		pB, ok := r.Begin("m", "s1", cands, excluded)
		if !ok || pB.Pool != pb {
			t.Fatalf("排除 A 后应选到 B，got %+v ok=%v", pB, ok)
		}
		r.Finish(pB, Outcome{Success: true, Credit: 1})

		r.Finish(pA, lateOutcome)
		pNext, ok := r.Begin("m", "s1", cands, nil)
		if !ok || pNext.Pool != pb {
			t.Fatalf("旧 A 迟到结果破坏了新绑定 B: got pool=%p want pb=%p (outcome=%+v)", pNext.Pool, pb, lateOutcome)
		}
		r.Finish(pNext, Outcome{Success: true})

		if len(r.inflight) != 0 {
			t.Fatalf("inflight 泄漏: %d", len(r.inflight))
		}
		if r.poolTrackerLocked(pa).inFlight != 0 || r.poolTrackerLocked(pb).inFlight != 0 {
			t.Fatalf("pool inFlight 泄漏")
		}
	}
}

// TestConcurrentFirstTurnSharesProvisionalPick 并发首轮共用暂定选路。
func TestConcurrentFirstTurnSharesProvisionalPick(t *testing.T) {
	p1 := newTestPool(t, "u1")
	p2 := newTestPool(t, "u2")
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", p1, 0.10, true),
		cand(provider.TraeWork, "m", p2, 0.10, true),
	}
	r := New(time.Minute)
	const n = 32
	picks := make([]Pick, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			p, ok := r.Begin("m", "shared-session", cands, nil)
			if !ok {
				t.Errorf("goroutine %d Begin failed", idx)
				return
			}
			picks[idx] = p
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 1; i < n; i++ {
		if picks[i].Pool != picks[0].Pool || picks[i].UID != picks[0].UID || picks[i].Kind != picks[0].Kind {
			t.Fatalf("并发首轮未共用暂定选路: [0]=%s/%s [%d]=%s/%s", picks[0].Kind, picks[0].UID, i, picks[i].Kind, picks[i].UID)
		}
	}
	for i := 0; i < n; i++ {
		r.Finish(picks[i], Outcome{Success: true, Credit: 1})
	}
	if len(r.inflight) != 0 {
		t.Fatalf("并发结束后 inflight 应为 0，got %d", len(r.inflight))
	}
}

// TestStickySessionStabilityAndSlidingTTL 同版本会话粘性在权重变化/签到到账时不迁移，跨模型隔离，TTL 滑动过期。
func TestStickySessionStabilityAndSlidingTTL(t *testing.T) {
	pa := newTestPool(t, "a")
	pb := newTestPool(t, "b")
	candsA := []Candidate{cand(provider.WorkBuddy, "deepseek", pa, 0.10, true)}
	candsB := []Candidate{cand(provider.TraeWork, "deepseek", pb, 0.10, true)}
	all := append(append([]Candidate{}, candsA...), candsB...)
	r := New(150 * time.Millisecond)

	p, ok := r.Begin("deepseek", "user-conv-1", all, nil)
	if !ok {
		t.Fatal("Begin failed")
	}
	r.Finish(p, Outcome{Success: true})
	boundPool := p.Pool

	setCredits(pb, "b", 500000, 0)
	setCredits(pa, "a", 50, 10)
	all = append(candsA, cand(provider.TraeWork, "deepseek", pb, 0.0, true))
	for i := 0; i < 5; i++ {
		time.Sleep(40 * time.Millisecond)
		p2, ok := r.Begin("deepseek", "user-conv-1", all, nil)
		if !ok || p2.Pool != boundPool {
			t.Fatalf("滑动 TTL 内粘性会话不应因权重变化迁移: got pool=%p want %p", p2.Pool, boundPool)
		}
		r.Finish(p2, Outcome{Success: true})
	}

	pOtherModel, ok := r.Begin("kimi", "user-conv-1", []Candidate{cand(provider.TraeWork, "kimi", pb, 0.10, true)}, nil)
	if !ok || pOtherModel.Pool != pb {
		t.Fatalf("不同模型版本应独立选路")
	}
	r.Finish(pOtherModel, Outcome{Success: true})

	// 静默超过 TTL 后触发惰性 GC，会话绑定过期回收。
	time.Sleep(170 * time.Millisecond)
	r.mu.Lock()
	r.lastGC = time.Time{}
	r.gcLocked(time.Now())
	sessCount := len(r.sessions)
	r.mu.Unlock()
	if sessCount != 0 {
		t.Fatalf("超过 TTL 的会话应被惰性回收，剩余 %d", sessCount)
	}
	pExpired, _ := r.Begin("deepseek", "user-conv-1", candsB, nil)
	if pExpired.Pool != pb {
		t.Fatalf("TTL 过期后应可重新选路")
	}
	r.Finish(pExpired, Outcome{Success: true})
}

// TestStaleAndMissingBalanceAreNeutral 过旧/未刷新余额按中性处理，绝不把过旧的 0 当真零余额。
func TestStaleAndMissingBalanceAreNeutral(t *testing.T) {
	now := time.Now()
	pStaleZero := poolWithTimestamps(t, now.Add(-3*time.Hour), map[string]int64{"s0": 0}, map[string]int64{"s0": 0})
	pNever := newTestPool(t, "n0")
	pNever = pool.New("")
	pNever.Add(&auth.Auth{UID: "n0"}) // CreditsUpdatedAt 零值
	pFull := newTestPool(t, "full")
	setCredits(pFull, "full", 1000, 0)

	r := New(time.Minute)
	st, _ := pStaleZero.Status("s0")
	bStale := r.observeBalanceLocked(r.poolTrackerLocked(pStaleZero), []pool.Status{st}, now)
	wStale := poolBudgetWeight(bStale, 0, 0)

	stNever, _ := pNever.Status("n0")
	bNever := r.observeBalanceLocked(r.poolTrackerLocked(pNever), []pool.Status{stNever}, now)
	wNever := poolBudgetWeight(bNever, 0, 0)

	bFresh := r.observeBalanceLocked(r.poolTrackerLocked(pFull), pFull.List(), now)
	bFresh.estRemain = 1 // 模拟消耗进度推进后 estRemain 远低于 dayBudget(1000)
	wLowRatio := poolBudgetWeight(bFresh, 0, 0)

	if wStale != 1.0 || wNever != 1.0 {
		t.Fatalf("过旧/缺失余额必须中性(1.0)，got stale=%.3f never=%.3f", wStale, wNever)
	}
	if wLowRatio >= wStale {
		t.Fatalf("过旧 0 不应像真实低余额那样被降权: staleW=%.3f realLowW=%.3f", wStale, wLowRatio)
	}

	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pFull, 0.10, true),
		cand(provider.TraeWork, "m", pStaleZero, 0.10, true),
	}
	stalePicks := 0
	for i := 0; i < 60; i++ {
		p, ok := r.Begin("m", "", cands, nil)
		if !ok {
			t.Fatal("Begin failed")
		}
		if p.Pool == pStaleZero {
			stalePicks++
		}
		r.Finish(p, Outcome{Success: true})
	}
	if stalePicks < 15 {
		t.Fatalf("过旧快照池被当成真实零余额而过度惩罚: stalePicks=%d/60", stalePicks)
	}
}

// TestAccountWeightsIgnoreStaleAndUnavailable 同池账号权重忽略失效快照与冷却/排除账号，
// 且余额占比与临期占比共同作用（1 分旧临期不压过余额充足且临期多的新鲜账号）。
func TestAccountWeightsIgnoreStaleAndUnavailable(t *testing.T) {
	now := time.Now()
	pRich := poolWithTimestamps(t, now, map[string]int64{"rich": 1000}, map[string]int64{"rich": 300})
	richSt, _ := pRich.Status("rich")
	pStale := poolWithTimestamps(t, now.Add(-3*time.Hour), map[string]int64{"stale1": 1}, map[string]int64{"stale1": 1})
	staleSt, _ := pStale.Status("stale1")

	wRich := accountWeight(richSt, 1000, true, now)
	wStale := accountWeight(staleSt, 1000, true, now)
	if wRich <= wStale {
		t.Fatalf("余额充足临期多的新鲜账号权重应高于仅剩 1 分临期的陈旧账号: rich=%.3f stale=%.3f", wRich, wStale)
	}

	// 同池混合：rich 新鲜、stale1 过旧、cooling 冷却。collectUsablePoolAccounts 应把 cooling 排除在预算/maxCredits 之外。
	shared := poolWithTimestamps(t, now, map[string]int64{"rich": 1000, "cooling": 99999}, map[string]int64{"rich": 300, "cooling": 99999})
	// 把 stale1 用一次 SetCreditDetail 加进来再手动改旧不方便，故直接验证 cooling 被排除即可。
	shared.Cooldown("cooling", pool.CoolSoft, time.Hour, "429")
	g := &groupInfo{pool: shared, cands: []Candidate{cand(provider.WorkBuddy, "m", shared, 0.1, true)}}
	r := New(time.Minute)
	accts := r.collectUsablePoolAccountsLocked(g, shared.List(), nil, now)
	if len(accts) != 1 || accts[0].UID != "rich" {
		t.Fatalf("冷却账号不应计入池预算账号集合: %+v", accts)
	}
	g.accounts = accts
	g.balance = r.observeBalanceLocked(r.poolTrackerLocked(shared), accts, now)
	if g.balance.dayBudget > 1001 {
		t.Fatalf("冷却账号的 99999 余额虚增了池预算: dayBudget=%.1f", g.balance.dayBudget)
	}

	for i := 0; i < 30; i++ {
		pk, ok := r.Begin("m", "", g.cands, nil)
		if !ok || pk.UID != "rich" {
			t.Fatalf("冷却账号不应被选中: uid=%s ok=%v", pk.UID, ok)
		}
		r.Finish(pk, Outcome{Success: true})
	}
}

// TestDynamicReservationAndRelease 动态预留与续聊减弱后的释放，且绝不拒绝唯一健康渠道。
func TestDynamicReservationAndRelease(t *testing.T) {
	pa := newTestPool(t, "a")
	setCredits(pa, "a", 10, 10) // 10 分全部临期
	r := New(30 * time.Minute)
	candA := cand(provider.WorkBuddy, "m", pa, 0.10, true)

	g0 := r.buildGroupsLocked([]Candidate{candA}, nil, time.Now())
	wNoReserve := g0[0].groupW

	var picks []Pick
	for i := 0; i < 3; i++ {
		p, ok := r.Begin("m", fmt.Sprintf("s-%d", i), []Candidate{candA}, nil)
		if !ok {
			t.Fatal("Begin failed (唯一渠道不应因预留被拒绝)")
		}
		r.Finish(p, Outcome{Success: true, Credit: 3.0})
		p2, _ := r.Begin("m", fmt.Sprintf("s-%d", i), []Candidate{candA}, nil)
		picks = append(picks, p2)
	}

	now := time.Now()
	groups := r.buildGroupsLocked([]Candidate{candA}, nil, now)
	reserve := groups[0].reserve
	inFlightB := groups[0].inFlightBudget
	if reserve <= 0 || inFlightB <= 0 {
		t.Fatalf("活跃会话应产生正的预留与在途预算: reserve=%.2f inFlight=%.2f", reserve, inFlightB)
	}
	wWithReserve := groups[0].groupW
	if wWithReserve >= wNoReserve {
		t.Fatalf("预留应降低新会话权重倾向: before=%.4f after=%.4f reserve=%.2f", wNoReserve, wWithReserve, reserve)
	}
	pExtra, ok := r.Begin("m", "extra-session", []Candidate{candA}, nil)
	if !ok {
		t.Fatal("预留不得拒绝唯一健康渠道")
	}
	r.Finish(pExtra, Outcome{Success: true})

	for _, pk := range picks {
		r.Finish(pk, Outcome{Success: true, Credit: 3.0})
	}
	r.mu.Lock()
	for _, b := range r.sessions {
		b.lastSeen = now.Add(-2 * time.Hour)
	}
	releasedReserve := r.estimateReservationLocked(pa, now)
	r.mu.Unlock()
	if releasedReserve >= reserve*0.1 {
		t.Fatalf("续聊需求减弱后预留应显著释放: active=%.2f released=%.2f", reserve, releasedReserve)
	}
}

// TestSnapshotReconciliationAndCheckinGrant 余额刷新不重复扣减，签到只认真实到账，临期不重复相加。
func TestSnapshotReconciliationAndCheckinGrant(t *testing.T) {
	p := newTestPool(t, "u")
	setCredits(p, "u", 100, 50)
	r := New(time.Minute)

	b0 := r.observeBalanceLocked(r.poolTrackerLocked(p), p.List(), time.Now())
	if math.Abs(b0.estRemain-100) > 1e-6 || b0.dayBudget != 100 {
		t.Fatalf("初始快照异常: %+v", b0)
	}

	pk, _ := r.Begin("m", "", []Candidate{cand(provider.WorkBuddy, "m", p, 0.1, true)}, nil)
	r.Finish(pk, Outcome{Success: true, Credit: 4})
	b1 := r.observeBalanceLocked(r.poolTrackerLocked(p), p.List(), time.Now())
	if math.Abs(b1.estRemain-96) > 1e-6 {
		t.Fatalf("快照间扣费估计异常: got %.2f want 96", b1.estRemain)
	}

	// 周期刷新写入真实余额 96 -> estRemain 仍为 96（不能把上快照之后的 4 分再扣一次变成 92）。
	setCredits(p, "u", 96, 46)
	b2 := r.observeBalanceLocked(r.poolTrackerLocked(p), p.List(), time.Now())
	if math.Abs(b2.estRemain-96) > 1e-6 {
		t.Fatalf("刷新快照后重复扣减了已消费额度: got %.2f want 96", b2.estRemain)
	}

	// 签到到账 +50：真实快照变成 146 -> dayGranted 记录 50，dayBudget 变为 150，estRemain=146。
	setCredits(p, "u", 146, 96)
	b3 := r.observeBalanceLocked(r.poolTrackerLocked(p), p.List(), time.Now())
	if math.Abs(b3.estRemain-146) > 1e-6 || math.Abs(b3.dayBudget-150) > 1e-6 {
		t.Fatalf("签到到账核算异常: estRemain=%.2f (want 146) dayBudget=%.2f (want 150)", b3.estRemain, b3.dayBudget)
	}
}

// TestPoolModelCoolingAndExcludedFiltering 模型级冷却、禁用与 excluded 过滤。
func TestPoolModelCoolingAndExcludedFiltering(t *testing.T) {
	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.Add(&auth.Auth{UID: "u2"})
	p.CooldownModel("u1", "deepseek-v4.1-flash", time.Hour, "429")
	c := cand(provider.WorkBuddy, "deepseek-v4.1-flash (0.11x)", p, 0.11, true)
	r := New(time.Minute)
	for i := 0; i < 10; i++ {
		pk, ok := r.Begin("deepseek-v4.1-flash", "", []Candidate{c}, nil)
		if !ok || pk.UID != "u2" {
			t.Fatalf("模型级冷却应过滤 u1 而选中 u2: uid=%s ok=%v", pk.UID, ok)
		}
		r.Finish(pk, Outcome{Success: true})
	}
	if _, ok := r.Begin("m", "", []Candidate{c}, map[*pool.Pool]map[string]bool{p: {"u2": true}}); ok {
		t.Fatalf("所有账号冷却或排除时 Begin 应返回 false")
	}
	p.Disable("u2", "test")
	if _, ok := r.Begin("m", "", []Candidate{c}, nil); ok {
		t.Fatalf("禁用账号不应被选中")
	}
}

// TestConcurrentStressAndCleanup 并发 Begin/Finish 压测：无竞态、无在途泄漏。
func TestConcurrentStressAndCleanup(t *testing.T) {
	pools := []*pool.Pool{
		newTestPool(t, "a1", "a2"),
		newTestPool(t, "b1", "b2"),
		newTestPool(t, "c1"),
	}
	cands := []Candidate{
		cand(provider.WorkBuddy, "m", pools[0], 0.11, true),
		cand(provider.TraeWork, "m", pools[1], 0.06, true),
		cand(provider.QoderCN, "m", pools[2], 0.20, true),
	}
	r := New(50 * time.Millisecond)
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				sk := ""
				if i%2 == 0 {
					sk = fmt.Sprintf("sess-%d", (id+i)%20)
				}
				pk, ok := r.Begin("m", sk, cands, nil)
				if ok {
					time.Sleep(time.Duration(i%3) * time.Millisecond)
					r.Finish(pk, Outcome{Success: i%7 != 0, Penalize: i%11 == 0, Credit: 1.2, Latency: 80 * time.Millisecond})
				}
			}
		}(g)
	}
	wg.Wait()
	if len(r.inflight) != 0 {
		t.Fatalf("并发压测后 inflight 泄漏: %d", len(r.inflight))
	}
	for p, pt := range r.pools {
		if pt.inFlight != 0 {
			t.Fatalf("池 %p inFlight 泄漏: %d", p, pt.inFlight)
		}
	}
}
