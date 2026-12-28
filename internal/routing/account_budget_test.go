package routing

import (
	"math"
	"testing"
	"time"

	"workbuddy-api/internal/provider"
)

func closeEnough(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// TestFirstSnapshotStampAndBudgetPreserved 回归：首个快照必须初始化 lastStamp。
// 否则第二次 observeBalanceLocked（同一张快照）会把 CreditsUpdatedAt 当作新快照，
// 冲掉第一次请求的真实消耗并误记成签到 granted。
func TestFirstSnapshotStampAndBudgetPreserved(t *testing.T) {
	now := time.Now()
	stamp := now.Add(-10 * time.Second)
	p := poolWithTimestamps(t, stamp, map[string]int64{"u": 100}, map[string]int64{"u": 40})
	r := New(time.Minute)
	cands := []Candidate{cand(provider.WorkBuddy, "m", p, 0.1, true)}

	b0 := r.observeBalanceLocked(r.poolTrackerLocked(p), p.List(), now)
	if !closeEnough(b0.estRemain, 100) || !closeEnough(b0.dayBudget, 100) {
		t.Fatalf("初始快照异常: %+v", b0)
	}

	pt := r.poolTrackerLocked(p)
	ad := pt.accountDay["u"]
	if ad == nil || !ad.lastStamp.Equal(stamp) {
		t.Fatalf("首快照未初始化 lastStamp: %+v (want %v)", ad, stamp)
	}

	// 第一轮真实消耗 4，但上游余额快照尚未刷新。
	pk, ok := r.Begin("m", "", cands, nil)
	if !ok {
		t.Fatal("Begin failed")
	}
	r.Finish(pk, Outcome{Success: true, Credit: 4})

	// 第二次 Begin（仍读取同一张未推进的余额快照）：必须保留扣费后的 96，
	// 不能把同一张快照误认为「签到后新快照」而冲回 100 / 多记 4 分签到。
	g1 := r.buildGroupsLocked(cands, nil, time.Now())
	if len(g1) != 1 {
		t.Fatalf("buildGroups failed: %d", len(g1))
	}
	b1 := g1[0].balance
	if !closeEnough(b1.estRemain, 96) {
		t.Fatalf("同一快照第二次 Begin 冲掉了实际消耗: estRemain=%.2f want 96", b1.estRemain)
	}
	if !closeEnough(b1.dayBudget, 100) || !closeEnough(ad.granted, 0) {
		t.Fatalf("同一快照被误判为签到: dayBudget=%.2f granted=%.2f want 100/0", b1.dayBudget, ad.granted)
	}

	// 真实快照刷新到 96：不得重复扣减成 92。
	setCredits(p, "u", 96, 36)
	b2 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b2.estRemain, 96) || !closeEnough(b2.dayBudget, 100) || !closeEnough(ad.granted, 0) {
		t.Fatalf("快照对齐异常: estRemain=%.2f dayBudget=%.2f granted=%.2f", b2.estRemain, b2.dayBudget, ad.granted)
	}
}

// TestFinishIdempotentAndRealDeductionOnce 已知实扣只扣一次：重复 Finish、
// token=0 的非配对 Finish 均不重复入账，真实快照到达后对齐不重复扣减。
func TestFinishIdempotentAndRealDeductionOnce(t *testing.T) {
	p := newTestPool(t, "u")
	setCredits(p, "u", 100, 50)
	r := New(time.Minute)
	cands := []Candidate{cand(provider.WorkBuddy, "m", p, 0.1, true)}
	pt := r.poolTrackerLocked(p)

	b0 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b0.estRemain, 100) {
		t.Fatalf("b0.estRemain=%.2f want 100", b0.estRemain)
	}

	pk, ok := r.Begin("m", "sess-1", cands, nil)
	if !ok {
		t.Fatal("Begin failed")
	}
	r.Finish(pk, Outcome{Success: true, Credit: 4})
	// 重复调用同一 Pick 的 Finish 不应重复扣费或重复计数。
	r.Finish(pk, Outcome{Success: true, Credit: 4})
	r.Finish(pk, Outcome{Success: true, Credit: 4})
	// 非 Begin 产出的 token=0 票据也绝不入账。
	r.Finish(Pick{Candidate: cands[0], UID: "u"}, Outcome{Success: true, Credit: 10})

	if got := pt.accountSpent["u"]; !closeEnough(got, 4) {
		t.Fatalf("accountSpent 重复累计: got %.2f want 4", got)
	}
	if len(r.inflight) != 0 || pt.inFlight != 0 {
		t.Fatalf("inflight 未正确释放: len=%d pt.inFlight=%d", len(r.inflight), pt.inFlight)
	}
	b1 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b1.estRemain, 96) {
		t.Fatalf("快照间 estRemain=%.2f want 96", b1.estRemain)
	}

	// 真实余额刷新为 96（与已扣 4 分一致）：不能再多记到账也不能再扣一次。
	setCredits(p, "u", 96, 46)
	b2 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b2.estRemain, 96) || !closeEnough(b2.dayBudget, 100) {
		t.Fatalf("真实快照对齐后异常: estRemain=%.2f dayBudget=%.2f", b2.estRemain, b2.dayBudget)
	}
}

// TestMissingCreditEstimateThenSnapshotAlign 无单次实扣时按最近平均/保守估计
// 减少可分配预算；不改池子真实积分、不计入 accountSpent、不记为签到；
// 真实快照刷新后估值清零并与真实余额对齐。
func TestMissingCreditEstimateThenSnapshotAlign(t *testing.T) {
	p := newTestPool(t, "u")
	setCredits(p, "u", 100, 20)
	r := New(time.Minute)
	cands := []Candidate{cand(provider.WorkBuddy, "m", p, 0.1, true)}
	pt := r.poolTrackerLocked(p)

	// 先有一次已知实扣 4，让最近平均用量变为 4。
	p0, _ := r.Begin("m", "", cands, nil)
	r.Finish(p0, Outcome{Success: true, Credit: 4})
	b0 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b0.estRemain, 96) {
		t.Fatalf("b0.estRemain=%.2f want 96", b0.estRemain)
	}

	// 第二次成功但 usage 未给出 credit（Credit=0）：按最近平均用量保守估算扣减可分配预算。
	p1, _ := r.Begin("m", "", cands, nil)
	r.Finish(p1, Outcome{Success: true, Credit: 0})
	b1 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !(b1.estRemain < 96-1.0) {
		t.Fatalf("无单次实扣未减少可分配预算: estRemain=%.3f (before %.2f)", b1.estRemain, b0.estRemain)
	}
	if !closeEnough(b1.dayBudget, 100) || !closeEnough(pt.accountSpent["u"], 4) {
		t.Fatalf("估算污染了真实扣费/签到账目: dayBudget=%.2f accountSpent=%.2f granted=%.2f",
			b1.dayBudget, pt.accountSpent["u"], pt.accountDay["u"].granted)
	}
	if st, _ := p.Status("u"); st.Credits != 100 {
		t.Fatalf("估算不得修改池子真实积分: got %d want 100", st.Credits)
	}

	// 真实快照刷新为 94（实际这次扣了 2）：估值被清零并对齐真实余额，不误认签到。
	setCredits(p, "u", 94, 14)
	b2 := r.observeBalanceLocked(pt, p.List(), time.Now())
	if !closeEnough(b2.estRemain, 94) || !closeEnough(b2.dayBudget, 100) || !closeEnough(pt.accountDay["u"].estSpent, 0) {
		t.Fatalf("真实快照刷新未对齐估值: estRemain=%.2f dayBudget=%.2f estSpent=%.2f",
			b2.estRemain, b2.dayBudget, pt.accountDay["u"].estSpent)
	}
}

// TestFreeModelNoEstimatedBudgetPenalty 仅明确免费（Priced && Rate==0）不被估算扣费；
// 已知付费 0.10x 与费率未知（Priced=false）即使连续多次无实扣也必须持续扣减预算。
func TestFreeModelNoEstimatedBudgetPenalty(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		rate       float64
		priced     bool
		wantCharge bool
	}{
		{"明确免费零费率", "free-m", 0, true, false},
		{"已知付费0.10x无实扣", "paid-m", 0.10, true, true},
		{"费率未知无实扣", "unknown-m", 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPool(t, "u")
			setCredits(p, "u", 150, 0)
			r := New(time.Minute)
			cands := []Candidate{cand(provider.WorkBuddy, tc.model, p, tc.rate, tc.priced)}
			pt := r.poolTrackerLocked(p)

			prev := r.observeBalanceLocked(pt, p.List(), time.Now()).estRemain
			for i := 0; i < 6; i++ {
				pk, ok := r.Begin(tc.model, "", cands, nil)
				if !ok {
					t.Fatalf("第 %d 次 Begin failed", i+1)
				}
				r.Finish(pk, Outcome{Success: true, Credit: 0})
				cur := r.observeBalanceLocked(pt, p.List(), time.Now()).estRemain
				if tc.wantCharge {
					if !(cur < prev) {
						t.Fatalf("第 %d 次无实扣后预算未下降: cur=%.3f prev=%.3f", i+1, cur, prev)
					}
				} else if !closeEnough(cur, prev) {
					t.Fatalf("第 %d 次明确免费请求不应扣减预算: cur=%.3f prev=%.3f", i+1, cur, prev)
				}
				prev = cur
			}

			ad := pt.accountDay["u"]
			if tc.wantCharge {
				if ad.estSpent <= 0 {
					t.Fatalf("非免费模型无实扣 6 次后 estSpent 应大于 0: %.3f", ad.estSpent)
				}
			} else if !closeEnough(ad.estSpent, 0) {
				t.Fatalf("明确免费模型 estSpent 应为 0: %.3f", ad.estSpent)
			}
			if !closeEnough(ad.granted, 0) || pt.accountSpent["u"] != 0 {
				t.Fatalf("估算污染了真实扣费/签到账目: granted=%.2f accountSpent=%.2f", ad.granted, pt.accountSpent["u"])
			}
			if st, _ := p.Status("u"); st.Credits != 150 {
				t.Fatalf("估算不得修改池子真实积分: got %d want 150", st.Credits)
			}
		})
	}
}

// TestFailedRequestWithExplicitCreditChargedOnce 失败但返回显式有效实扣时只记实扣一次，
// 不叠加估算；大量无实扣请求也不会把估算余额扣成负数。
func TestFailedRequestWithExplicitCreditChargedOnce(t *testing.T) {
	p := newTestPool(t, "u")
	setCredits(p, "u", 20, 10)
	r := New(time.Minute)
	cands := []Candidate{cand(provider.WorkBuddy, "m", p, 0.1, true)}
	pt := r.poolTrackerLocked(p)

	pk, ok := r.Begin("m", "", cands, nil)
	if !ok {
		t.Fatal("Begin failed")
	}
	r.Finish(pk, Outcome{Success: false, Credit: 3})
	r.Finish(pk, Outcome{Success: false, Credit: 3})

	if got := pt.accountSpent["u"]; !closeEnough(got, 3) {
		t.Fatalf("失败实扣应只累计一次: accountSpent=%.2f want 3", got)
	}
	if got := pt.accountDay["u"].estSpent; !closeEnough(got, 0) {
		t.Fatalf("已有实扣的失败请求不得再叠加估算: estSpent=%.2f", got)
	}
	if b := r.observeBalanceLocked(pt, p.List(), time.Now()); !closeEnough(b.estRemain, 17) {
		t.Fatalf("失败实扣未反映到预算: estRemain=%.2f want 17", b.estRemain)
	}

	// 剩余 17 余额连续 20 次无实扣成功，预算可以降到 0 但不得为负。
	for i := 0; i < 20; i++ {
		pk, ok := r.Begin("m", "", cands, nil)
		if !ok {
			t.Fatal("Begin failed")
		}
		r.Finish(pk, Outcome{Success: true, Credit: 0})
	}
	if b := r.observeBalanceLocked(pt, p.List(), time.Now()); b.estRemain < 0 {
		t.Fatalf("大量缺失实扣导致估算余额为负: estRemain=%.2f", b.estRemain)
	}
}
