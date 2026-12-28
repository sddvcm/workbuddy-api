// Package routing 在统一模型模式下按积分余额、临期额度、倍率、健康度与粘性会话
// 为同版本候选选择具体渠道与账号。
//
// 设计约束（与统一路由方案一致）：
//   - Begin/Finish 只做纯内存状态计算，绝不发起网络请求、不跨网络持有锁；
//   - 无后台 goroutine，所有过期回收都在 Begin/Finish 内惰性执行，无泄漏；
//   - 临期积分是可消耗余额的子集，绝不重复相加；专用/不可用/展示额度由 Pool.List
//     的 Credits（仅可用）与 ExpiringCredits（可用中的临期部分）口径天然排除；
//   - 过旧或缺失的余额按中性权重处理，绝不把未刷新/过旧的 0 当成真实零余额；
//   - 同一 *pool.Pool（如 TraeWork/TraeCode 共享池）只按一个池子计权，避免重复加权。
package routing

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

const (
	defaultSessionTTL   = 30 * time.Minute
	defaultTurnCredit   = 1.5
	balanceStaleAfter   = 2 * time.Hour
	defaultRate         = 0.10
	gcInterval          = 30 * time.Second
	maxChannelBackoff   = 5 * time.Minute
	retryRecoveryWindow = 90 * time.Second
	softRecoveryWindow  = 60 * time.Second
)

// expireDayLoc 与项目积分到期日口径一致（UTC+8 日期）。
var expireDayLoc = time.FixedZone("UTC+8", 8*60*60)

// Candidate 统一模型模式下的一条候选（由 core 先按版本和能力筛过）。
type Candidate struct {
	Kind   provider.Kind
	Model  string
	Pool   *pool.Pool
	Rate   float64
	Priced bool
}

// Pick Begin 选出的渠道与账号。未导出字段用于配对 Finish 的计数与粘性确认。
type Pick struct {
	Candidate
	UID string

	token     uint64
	sid       sessionID
	sessGen   uint64
	startedAt time.Time
}

// Outcome 一次渠道尝试的结果，由 core 在请求结束后传入。
type Outcome struct {
	Success    bool
	Penalize   bool
	Latency    time.Duration
	Credit     float64
	RetryAfter time.Duration
}

type sessionID struct {
	model string
	key   string
}

type sessionBinding struct {
	gen         uint64
	confirmed   bool
	pool        *pool.Pool
	kind        provider.Kind
	model       string
	uid         string
	expiresAt   time.Time
	lastSeen    time.Time
	avgCredit   float64
	provisional bool
	provPool    *pool.Pool
	provKind    provider.Kind
	provModel   string
	provUID     string
}

type chanKey struct {
	pool *pool.Pool
	kind provider.Kind
}

type chanStat struct {
	samples         int
	successEWMA     float64
	latencyEWMA     time.Duration
	failStreak      int
	retryAfterUntil time.Time
	softUntil       time.Time
	lastUpdate      time.Time
	lastSeen        time.Time
}

type accountDayBudget struct {
	day          string
	initial      float64
	granted      float64
	lastCr       float64
	lastStamp    time.Time
	appliedKnown float64 // 已对齐进上一次余额快照的累计实扣（不含估算）
	estSpent     float64 // 当前快照之后累计的无单次实扣保守估算（纯内存，不入池、不参与签到判定）
}

type poolTracker struct {
	accountDay   map[string]*accountDayBudget
	accountSpent map[string]float64 // 本进程累计记录的各账号已知实扣（单调递增，上限封顶防无限增长）

	avgTurnCredit  float64
	inFlight       int
	inFlightBudget float64
	curGroupWeight float64
	accountRR      map[string]float64
	candRR         map[string]float64
	lastSeen       time.Time
}

type inflightEntry struct {
	pick Pick
	cost float64
}

type pairOption struct {
	candIdx int
	st      pool.Status
}

type groupInfo struct {
	pool           *pool.Pool
	cands          []Candidate
	accounts       []pool.Status // 池内非禁用账号快照（用于余额预算）
	eligible       []pairOption  // 通过健康、模型冷却和 excluded 过滤的 (候选,账号) 对
	chanW          []float64     // 每个候选的渠道内权重（倍率*健康*延迟）
	groupW         float64
	balance        poolBalance
	reserve        float64
	inFlightBudget float64
}

type poolBalance struct {
	fresh     bool
	estRemain float64
	expiring  float64
	dayBudget float64
	updatedAt time.Time
}

// Router 统一版本模型的积分均衡与粘性路由调度器。请用 New 创建。
type Router struct {
	mu  sync.Mutex
	ttl time.Duration

	nextToken uint64
	inflight  map[uint64]inflightEntry
	sessions  map[sessionID]*sessionBinding
	chans     map[chanKey]*chanStat
	pools     map[*pool.Pool]*poolTracker
	nextGen   uint64
	lastGC    time.Time
}

// New 创建路由调度器。ttl <= 0 时使用默认 30 分钟滑动会话有效期。
func New(ttl time.Duration) *Router {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	return &Router{
		ttl:      ttl,
		inflight: make(map[uint64]inflightEntry),
		sessions: make(map[sessionID]*sessionBinding),
		chans:    make(map[chanKey]*chanStat),
		pools:    make(map[*pool.Pool]*poolTracker),
	}
}

func (r *Router) nextGenerationLocked() uint64 {
	r.nextGen++
	return r.nextGen
}

// Begin 从 candidates 中选出当前可用的渠道与账号。
//
// 非空 sessionKey 在同版本下保持渠道+账号的滑动 TTL 绑定：健康且未被排除时不因
// 权重或签到到账变化迁移；并发首轮共用暂定选路，Finish 成功后才确认绑定，失败
// 释放暂定绑定以便重试改绑其他候选。无会话请求按权重平滑轮询（SWRR）。
func (r *Router) Begin(publicModel, sessionKey string, candidates []Candidate, excluded map[*pool.Pool]map[string]bool) (Pick, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.gcLocked(now)

	groups := r.buildGroupsLocked(candidates, excluded, now)
	if len(groups) == 0 {
		return Pick{}, false
	}
	r.applyGlobalLatencyWeightsLocked(groups, now)

	var sid sessionID
	hasSession := sessionKey != ""
	if hasSession {
		sid = sessionID{model: publicModel, key: sessionKey}
	}

	var chosenGroup *groupInfo
	var chosenCandIdx int
	var chosenUID string
	found := false

	if hasSession {
		if b, ok := r.sessions[sid]; ok {
			// 1) 已确认绑定：健康且未被本次重试排除时原样复用，保持渠道与上下文缓存。
			if b.confirmed {
				if gi, ci, uid, ok := findPairForTarget(groups, b.pool, b.kind, b.model, b.uid); ok {
					chosenGroup, chosenCandIdx, chosenUID, found = gi, ci, uid, true
					b.expiresAt = now.Add(r.ttl)
				}
			}
			// 2) 并发首轮暂定绑定：供并发请求共用同一选路结果。
			if !found && b.provisional {
				if gi, ci, uid, ok := findPairForTarget(groups, b.provPool, b.provKind, b.provModel, b.provUID); ok {
					chosenGroup, chosenCandIdx, chosenUID, found = gi, ci, uid, true
					b.expiresAt = now.Add(r.ttl)
				}
			}
			// 3) 原账号不可用（如模型级 429）但未排除整个渠道：同池内优先换号不换渠道。
			if !found && b.confirmed {
				if gi, ci, uid, ok := r.pickInSpecificPoolLocked(groups, b.pool); ok {
					chosenGroup, chosenCandIdx, chosenUID, found = gi, ci, uid, true
				}
			}
		}
	}

	if !found {
		chosenGroup, chosenCandIdx, chosenUID, found = r.pickNewGroupLocked(groups)
	}
	if !found || chosenGroup == nil {
		return Pick{}, false
	}

	c := chosenGroup.cands[chosenCandIdx]
	var sessGen uint64
	if hasSession {
		b := r.sessions[sid]
		if b == nil {
			b = &sessionBinding{}
			r.sessions[sid] = b
		}
		sameProv := b.provisional && b.provPool == chosenGroup.pool && b.provKind == c.Kind &&
			b.provModel == c.Model && b.provUID == chosenUID
		sameConfirmed := b.confirmed && b.pool == chosenGroup.pool && b.kind == c.Kind &&
			b.model == c.Model && b.uid == chosenUID
		if b.gen == 0 || (!sameProv && !sameConfirmed) {
			b.gen = r.nextGenerationLocked()
			b.confirmed = false
		}
		b.provisional = !sameConfirmed
		b.provPool = chosenGroup.pool
		b.provKind = c.Kind
		b.provModel = c.Model
		b.provUID = chosenUID
		b.expiresAt = now.Add(r.ttl)
		sessGen = b.gen
	}

	p := r.makePickLocked(c, chosenUID, sid, sessGen, now)
	r.startInflightLocked(p, now)
	chosenGroup.pool.NotifyUsed(chosenUID)
	return p, true
}

// Finish 与 Begin 严格配对（每次 Begin 返回 true 必须恰好调用一次 Finish）。
func (r *Router) Finish(p Pick, outcome Outcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.gcLocked(now)
	if p.Pool == nil || p.token == 0 {
		return
	}

	// 每次 Begin 返回的 token 只允许结算一次：重复调用 Finish 直接忽略，
	// 绝不重复扣费、重复累计健康样本或重复更新会话状态。
	inf, ok := r.inflight[p.token]
	if !ok {
		return
	}
	delete(r.inflight, p.token)
	p = inf.pick
	if pt := r.pools[p.Pool]; pt != nil {
		pt.inFlight--
		if pt.inFlight < 0 {
			pt.inFlight = 0
		}
		pt.inFlightBudget -= inf.cost
		if pt.inFlightBudget < 0 || pt.inFlight == 0 {
			pt.inFlightBudget = 0
		}
		if outcome.Success && outcome.Credit > 0 && validFloat(outcome.Credit) {
			if pt.avgTurnCredit <= 0 {
				pt.avgTurnCredit = outcome.Credit
			} else {
				pt.avgTurnCredit = 0.7*pt.avgTurnCredit + 0.3*outcome.Credit
			}
		}
	}

	r.recordOutcomeLocked(p, outcome, now)
	r.recordAccountConsumptionLocked(p, outcome)
	if p.sid.key == "" {
		return
	}
	b := r.sessions[p.sid]
	if b == nil {
		// 会话已被淘汰或因新失败删除：迟到的 Finish 不复活旧绑定。
		return
	}
	if b.gen != 0 && p.sessGen != 0 && b.gen != p.sessGen {
		// 旧代数请求的迟到结果不得覆盖或清除后来成功绑定的目标。
		return
	}
	if outcome.Success {
		b.provisional = false
		b.confirmed = true
		b.pool = p.Pool
		b.kind = p.Kind
		b.model = p.Model
		b.uid = p.UID
		b.expiresAt = now.Add(r.ttl)
		b.lastSeen = now
		if outcome.Credit > 0 && validFloat(outcome.Credit) {
			if b.avgCredit <= 0 {
				b.avgCredit = outcome.Credit
			} else {
				b.avgCredit = 0.7*b.avgCredit + 0.3*outcome.Credit
			}
		}
		return
	}

	// 失败：未确认的暂定绑定释放（允许其他候选绑定）；已确认绑定仅在惩罚性错误
	// （限流/账号故障）或账号不再健康时释放，请求级非惩罚失败保留原会话缓存粘性。
	if !b.confirmed || outcome.Penalize || r.targetUnhealthyLocked(b, p.Model, now) {
		delete(r.sessions, p.sid)
	}
}

// ---------------------------------------------------------------------------
// Begin 内部：候选分组、过滤、加权选路
// ---------------------------------------------------------------------------

func (r *Router) buildGroupsLocked(candidates []Candidate, excluded map[*pool.Pool]map[string]bool, now time.Time) []*groupInfo {
	byPool := make(map[*pool.Pool]*groupInfo)
	var order []*groupInfo
	seenCand := make(map[*pool.Pool]map[string]bool)
	lists := make(map[*pool.Pool][]pool.Status)

	for _, c := range candidates {
		if c.Pool == nil {
			continue
		}
		g, ok := byPool[c.Pool]
		if !ok {
			g = &groupInfo{pool: c.Pool}
			byPool[c.Pool] = g
			order = append(order, g)
			lists[c.Pool] = c.Pool.List()
		}
		if seenCand[c.Pool] == nil {
			seenCand[c.Pool] = make(map[string]bool)
		}
		candKey := string(c.Kind) + "\x00" + c.Model
		if seenCand[c.Pool][candKey] {
			continue
		}
		seenCand[c.Pool][candKey] = true
		candIdx := len(g.cands)
		g.cands = append(g.cands, c)

		var skipUID map[string]bool
		if excluded != nil {
			skipUID = excluded[c.Pool]
		}
		for _, st := range lists[c.Pool] {
			if !accountUsable(st, c, now) {
				continue
			}
			if skipUID != nil && skipUID[st.UID] {
				continue
			}
			g.eligible = append(g.eligible, pairOption{candIdx: candIdx, st: st})
		}
	}

	out := order[:0]
	for _, g := range order {
		if len(g.eligible) == 0 {
			continue
		}
		pt := r.poolTrackerLocked(g.pool)
		g.accounts = r.collectUsablePoolAccountsLocked(g, lists[g.pool], excluded, now)
		g.balance = r.observeBalanceLocked(pt, g.accounts, now)
		g.reserve = r.estimateReservationLocked(g.pool, now)
		g.inFlightBudget = pt.inFlightBudget
		r.computeGroupWeightsLocked(g, now)
		out = append(out, g)
	}
	return out
}

// collectUsablePoolAccountsLocked 返回参与池积分预算与 maxCredits 基准的账号并集：
// 排除当前被禁用、冷却（整号或本候选模型）或本请求 excluded 的账号，避免不可选
// 账号的余额虚增预算或充当 maxCredits 基准导致可选账号权重失真。
func (r *Router) collectUsablePoolAccountsLocked(g *groupInfo, all []pool.Status, excluded map[*pool.Pool]map[string]bool, now time.Time) []pool.Status {
	var skipUID map[string]bool
	if excluded != nil {
		skipUID = excluded[g.pool]
	}
	out := make([]pool.Status, 0, len(all))
	for _, st := range all {
		if skipUID != nil && skipUID[st.UID] {
			continue
		}
		usable := false
		for _, c := range g.cands {
			if accountUsable(st, c, now) {
				usable = true
				break
			}
		}
		if usable {
			out = append(out, st)
		}
	}
	return out
}

func (r *Router) computeGroupWeightsLocked(g *groupInfo, now time.Time) {
	g.chanW = make([]float64, len(g.cands))
	for i := range g.chanW {
		g.chanW[i] = rateWeight(g.cands[i]) * chanHealthWeight(r.chans[chanKey{pool: g.pool, kind: g.cands[i].Kind}], now)
	}
	r.recomputeGroupWeight(g)
}

func (r *Router) recomputeGroupWeight(g *groupInfo) {
	sumChan := 0.0
	for _, w := range g.chanW {
		sumChan += w
	}
	// 共享同一 Pool 的多个候选（如 TraeWork + TraeCode）只算一次池权重：渠道均值
	// 乘以池预算因子，绝不因渠道别名出现两次而双倍放大池份额。
	avgChanW := sumChan / float64(len(g.chanW))
	g.groupW = clamp(avgChanW*poolBudgetWeight(g.balance, g.reserve, g.inFlightBudget), 0.0001, 100.0)
}

// applyGlobalLatencyWeightsLocked 对本次所有有效候选（跨所有池）一起计算相对首字延迟，
// 避免常见「两个独立池各一条渠道」时同池只有一个候选导致延迟完全不参与比较。
func (r *Router) applyGlobalLatencyWeightsLocked(groups []*groupInfo, now time.Time) {
	var lats []float64
	for _, g := range groups {
		for _, c := range g.cands {
			cs := r.chans[chanKey{pool: g.pool, kind: c.Kind}]
			if cs != nil && cs.samples >= 2 && cs.latencyEWMA > 0 {
				lats = append(lats, float64(cs.latencyEWMA))
			}
		}
	}
	sort.Float64s(lats)
	var ref float64
	switch len(lats) {
	case 0:
		for _, g := range groups {
			r.recomputeGroupWeight(g)
		}
		return
	default:
		if len(lats)%2 == 1 {
			ref = lats[len(lats)/2]
		} else {
			ref = 0.5 * (lats[len(lats)/2-1] + lats[len(lats)/2])
		}
	}
	for _, g := range groups {
		for i, c := range g.cands {
			cs := r.chans[chanKey{pool: g.pool, kind: c.Kind}]
			latFactor := 1.0
			if cs != nil && cs.samples >= 2 && cs.latencyEWMA > 0 {
				latFactor = clamp(ref/float64(cs.latencyEWMA), 0.5, 2.0)
			}
			// chanW 此前只含 rate*health，这里叠加延迟因子并归一化避免二次放大。
			g.chanW[i] = clamp(rateWeight(c)*chanHealthWeight(cs, now)*latFactor, 0.001, 10.0)
		}
		r.recomputeGroupWeight(g)
	}
}

func (r *Router) pickNewGroupLocked(groups []*groupInfo) (*groupInfo, int, string, bool) {
	if len(groups) == 1 {
		g := groups[0]
		ci, uid, ok := r.pickPairInGroupLocked(g)
		return g, ci, uid, ok
	}
	var totalW float64
	for _, g := range groups {
		pt := r.poolTrackerLocked(g.pool)
		pt.curGroupWeight += g.groupW
		totalW += g.groupW
	}
	best := 0
	for i := 1; i < len(groups); i++ {
		if r.poolTrackerLocked(groups[i].pool).curGroupWeight > r.poolTrackerLocked(groups[best].pool).curGroupWeight {
			best = i
		}
	}
	bestPT := r.poolTrackerLocked(groups[best].pool)
	bestPT.curGroupWeight -= totalW
	bestPT.curGroupWeight = clamp(bestPT.curGroupWeight, -totalW, totalW)
	g := groups[best]
	ci, uid, ok := r.pickPairInGroupLocked(g)
	return g, ci, uid, ok
}

func (r *Router) pickInSpecificPoolLocked(groups []*groupInfo, tp *pool.Pool) (*groupInfo, int, string, bool) {
	for _, g := range groups {
		if g.pool == tp {
			ci, uid, ok := r.pickPairInGroupLocked(g)
			return g, ci, uid, ok
		}
	}
	return nil, 0, "", false
}

func (r *Router) pickPairInGroupLocked(g *groupInfo) (int, string, bool) {
	if len(g.eligible) == 0 {
		return 0, "", false
	}
	pt := r.poolTrackerLocked(g.pool)
	var maxCredits int64
	for _, st := range g.accounts {
		if st.Credits > maxCredits {
			maxCredits = st.Credits
		}
	}

	// 先按 UID 做平滑加权轮询，保证账号消耗均衡；选中 UID 后再在其可用候选里
	// 按渠道权重挑一个（共享池的多个渠道也会按 chanW 平滑分配）。
	now := time.Now()
	uidWeight := make(map[string]float64)
	uidOrder := make([]string, 0)
	for _, pr := range g.eligible {
		w := accountWeight(pr.st, maxCredits, g.balance.fresh, now)
		if old, ok := uidWeight[pr.st.UID]; ok {
			if w > old {
				uidWeight[pr.st.UID] = w
			}
		} else {
			uidWeight[pr.st.UID] = w
			uidOrder = append(uidOrder, pr.st.UID)
		}
	}
	sort.Strings(uidOrder)
	var totalW float64
	for _, uid := range uidOrder {
		totalW += uidWeight[uid]
	}
	bestUID := ""
	bestCur := math.Inf(-1)
	for _, uid := range uidOrder {
		cur := pt.accountRR[uid] + uidWeight[uid]
		if cur > bestCur {
			bestCur = cur
			bestUID = uid
		}
	}
	for _, uid := range uidOrder {
		pt.accountRR[uid] += uidWeight[uid]
	}
	pt.accountRR[bestUID] -= totalW
	for _, uid := range uidOrder {
		pt.accountRR[uid] = clamp(pt.accountRR[uid], -10*totalW, 10*totalW)
	}

	bestCandIdx := -1
	bestCandCur := math.Inf(-1)
	var candTotal float64
	candW := make(map[int]float64)
	for _, pr := range g.eligible {
		if pr.st.UID != bestUID {
			continue
		}
		candW[pr.candIdx] = g.chanW[pr.candIdx]
		candTotal += g.chanW[pr.candIdx]
	}
	cidxs := make([]int, 0, len(candW))
	for ci := range candW {
		cidxs = append(cidxs, ci)
	}
	sort.Ints(cidxs)
	for _, ci := range cidxs {
		key := candCursorKey(ci, bestUID)
		cur := pt.candRR[key] + candW[ci]
		pt.candRR[key] = cur
		if cur > bestCandCur {
			bestCandCur = cur
			bestCandIdx = ci
		}
	}
	pt.candRR[candCursorKey(bestCandIdx, bestUID)] -= candTotal
	return bestCandIdx, bestUID, true
}

func candCursorKey(candIdx int, uid string) string {
	return string(rune(candIdx)) + "\x00" + uid
}

func findPairForTarget(groups []*groupInfo, tp *pool.Pool, tk provider.Kind, tm, uid string) (*groupInfo, int, string, bool) {
	if tp == nil {
		return nil, 0, "", false
	}
	for _, g := range groups {
		if g.pool != tp {
			continue
		}
		for _, pr := range g.eligible {
			c := g.cands[pr.candIdx]
			if pr.st.UID == uid && c.Kind == tk && c.Model == tm {
				return g, pr.candIdx, pr.st.UID, true
			}
		}
	}
	for _, g := range groups {
		if g.pool != tp {
			continue
		}
		for _, pr := range g.eligible {
			if pr.st.UID == uid {
				return g, pr.candIdx, pr.st.UID, true
			}
		}
	}
	return nil, 0, "", false
}

func (r *Router) makePickLocked(c Candidate, uid string, sid sessionID, sessGen uint64, now time.Time) Pick {
	r.nextToken++
	return Pick{
		Candidate: c,
		UID:       uid,
		token:     r.nextToken,
		sid:       sid,
		sessGen:   sessGen,
		startedAt: now,
	}
}

func (r *Router) startInflightLocked(p Pick, now time.Time) {
	pt := r.poolTrackerLocked(p.Pool)
	cost := defaultTurnCredit
	if pt.avgTurnCredit > 0 {
		cost = pt.avgTurnCredit
	}
	pt.inFlight++
	pt.inFlightBudget += cost
	pt.lastSeen = now
	r.inflight[p.token] = inflightEntry{pick: p, cost: cost}
}

// ---------------------------------------------------------------------------
// 积分预算、时效、临期动态预留
// ---------------------------------------------------------------------------

func (r *Router) poolTrackerLocked(p *pool.Pool) *poolTracker {
	pt := r.pools[p]
	if pt == nil {
		pt = &poolTracker{
			avgTurnCredit: defaultTurnCredit,
			accountDay:    make(map[string]*accountDayBudget),
			accountSpent:  make(map[string]float64),
			accountRR:     make(map[string]float64),
			candRR:        make(map[string]float64),
		}
		r.pools[p] = pt
	}
	return pt
}

func (r *Router) observeBalanceLocked(pt *poolTracker, accounts []pool.Status, now time.Time) poolBalance {
	if pt.accountDay == nil {
		pt.accountDay = make(map[string]*accountDayBudget)
	}
	day := now.In(expireDayLoc).Format("2006-01-02")
	var estRemain, expiring, dayBudget float64
	freshCount := 0
	var maxUpdated time.Time
	for _, st := range accounts {
		if st.Disabled || st.CreditsStale || st.CreditsUpdatedAt.IsZero() {
			continue
		}
		if now.Sub(st.CreditsUpdatedAt) > balanceStaleAfter {
			continue // 过旧快照不参与算术，避免把陈旧低余额/0 当成实时真值
		}
		freshCount++
		if st.CreditsUpdatedAt.After(maxUpdated) {
			maxUpdated = st.CreditsUpdatedAt
		}
		cr := st.Credits
		if cr < 0 {
			cr = 0
		}
		ex := st.ExpiringCredits
		if ex < 0 {
			ex = 0
		}
		if ex > cr {
			ex = cr // 临期是可用余额子集
		}

		// 用「账号累计已知实扣 + 保守估算」对齐每个账号自己的余额快照，避免毫秒级
		// 时间戳相同导致刚发生的扣费没被算进快照之后（lastStamp 首快照必须初始化）。
		// 当快照更新时，新快照已包含此前全部消耗，故只把超出「旧快照余额 - 已消耗」
		// 的正向增量认定为签到/充值到账。估算值只扣减 estRemain，不计入 dayBudget、
		// 也不写入 accountSpent，因此绝不会把估算当成实际签到或落库。
		ad := pt.accountDay[st.UID]
		curCr := float64(cr)
		spentKnown := pt.accountSpent[st.UID]
		if ad == nil || ad.day != day {
			ad = &accountDayBudget{
				day:          day,
				initial:      maxFloat(curCr, 1.0),
				lastCr:       curCr,
				lastStamp:    st.CreditsUpdatedAt,
				appliedKnown: spentKnown,
			}
			pt.accountDay[st.UID] = ad
		} else if st.CreditsUpdatedAt.After(ad.lastStamp) {
			// 快照确实推进了：对齐累计扣费基线。
			// 签到判定只用已知实扣推算基准（不用估算值），避免估算偏高导致真实
			// 余额回落/持平被误判成「到账」而虚增 dayBudget；估算误差随快照对齐清零。
			expected := ad.lastCr - (spentKnown - ad.appliedKnown)
			if curCr > expected {
				ad.granted += curCr - expected
			}
			ad.lastCr = curCr
			ad.appliedKnown = spentKnown
			ad.estSpent = 0
			ad.lastStamp = st.CreditsUpdatedAt
		}

		spentSince := (spentKnown - ad.appliedKnown) + ad.estSpent
		remain := maxFloat(curCr-spentSince, 0)
		estRemain += remain
		dayBudget += ad.initial + ad.granted
		// 临期额度扣除快照后的已消耗部分（优先消耗临期），且不超过剩余可用余额。
		exNow := math.Min(maxFloat(float64(ex)-spentSince, 0), remain)
		expiring += exNow
	}
	if freshCount == 0 || maxUpdated.IsZero() {
		return poolBalance{fresh: false}
	}
	dayBudget = maxFloat(dayBudget, 1.0)
	pt.lastSeen = now
	return poolBalance{
		fresh:     true,
		estRemain: estRemain,
		expiring:  expiring,
		dayBudget: dayBudget,
		updatedAt: maxUpdated,
	}
}

// recordAccountConsumptionLocked 记录单次已完成请求的消耗：
//   - 有已知实扣（Credit > 0）：只累加一次到 accountSpent（Finish 已按 token 去重）；
//     含失败时上游显式返回的有效实扣，不再叠加估算；
//   - 成功但无单次实扣（Credit == 0）且非明确免费：持续按最近平均用量
//     或保守默认估算扣减可分配预算（仅内存 estSpent），不改真实积分、不计入签到判定；
//   - 明确免费仅指 Priced && Rate == 0：不估算扣费。其余模型即使长期未返回实扣，
//     也持续保守估算，避免把实际收费渠道误当免费而耗尽预算。
func (r *Router) recordAccountConsumptionLocked(p Pick, outcome Outcome) {
	if p.Pool == nil {
		return
	}
	pt := r.poolTrackerLocked(p.Pool)
	if outcome.Credit > 0 && validFloat(outcome.Credit) {
		if pt.accountSpent == nil {
			pt.accountSpent = make(map[string]float64)
		}
		if cur := pt.accountSpent[p.UID]; cur < 1e12 {
			pt.accountSpent[p.UID] = cur + outcome.Credit
		}
		// 即使流中断但上游已返回部分 usage 扣费，也只记这一次实扣，不再叠加估算。
		return
	}
	if !outcome.Success || p.UID == "" {
		return // 失败且无实扣：不估算扣费，交由健康度/惩罚逻辑处理
	}
	if p.Priced && p.Rate == 0 {
		return
	}

	cost := 0.0
	if b, ok := r.sessions[p.sid]; ok && p.sid.key != "" && b.uid == p.UID && b.avgCredit > 0 && validFloat(b.avgCredit) {
		cost = b.avgCredit
	} else if pt.avgTurnCredit > 0 && validFloat(pt.avgTurnCredit) {
		cost = pt.avgTurnCredit
	} else {
		cost = defaultTurnCredit
	}
	// 保守估计：按默认/均值的 1.5 倍预留，但不超过账号当前剩余余额的合理比例。
	cost *= 1.5
	if ad, ok := pt.accountDay[p.UID]; ok {
		ad.estSpent = math.Min(ad.estSpent+cost, 1e9)
	}
}

func (r *Router) estimateReservationLocked(tp *pool.Pool, now time.Time) float64 {
	reserved := 0.0
	tau := r.ttl.Seconds() / 3.0
	if tau < 60 {
		tau = 60
	}
	for _, b := range r.sessions {
		if b.pool != tp || now.After(b.expiresAt) {
			continue
		}
		turnCredit := b.avgCredit
		if turnCredit <= 0 {
			turnCredit = r.poolTrackerLocked(tp).avgTurnCredit
		}
		idleSec := now.Sub(b.lastSeen).Seconds()
		if idleSec < 0 {
			idleSec = 0
		}
		// 活跃会话预留约 2 轮续聊预算；静默后按指数衰减逐步释放。
		reserved += turnCredit * 2.0 * math.Exp(-idleSec/tau)
	}
	return reserved
}

func poolBudgetWeight(b poolBalance, reserve, inFlightBudget float64) float64 {
	if !b.fresh {
		return 1.0 // 过旧或未知余额：中性，不误判 0，不猜期限
	}
	// 预留只影响分配倾向，绝不让权重归零拒绝唯一可用的健康渠道。
	avail := maxFloat(b.estRemain-reserve-inFlightBudget, 0)
	ratio := clamp(avail/maxFloat(b.dayBudget, 1.0), 0.0, 1.0)
	w := 0.25 + 0.75*ratio

	// 临期额度：扣除活跃会话预留与在途预算后仍可自由分配给新会话的部分优先消耗。
	if b.expiring > 0 {
		expFree := maxFloat(b.expiring-reserve-inFlightBudget, 0)
		expFreeRatio := clamp(expFree/b.expiring, 0.0, 1.0)
		expShare := clamp(b.expiring/maxFloat(b.estRemain, 1.0), 0.0, 1.0)
		w += 0.8 * expFreeRatio * (0.4 + expShare)
	}
	return clamp(w, 0.05, 3.0)
}

// ---------------------------------------------------------------------------
// 倍率、健康、延迟、退避与账号权重
// ---------------------------------------------------------------------------

func rateWeight(c Candidate) float64 {
	rate := defaultRate
	if c.Priced {
		if math.IsNaN(c.Rate) || math.IsInf(c.Rate, 0) || c.Rate <= 0 {
			rate = 0.03 // 免费模型温和优先（上限 2.0），不主导分配
		} else {
			rate = clamp(c.Rate, 0.03, 1.0)
		}
	}
	// Priced=false（倍率未知）保持中性 rate=0.10 -> weight=1.0。
	return clamp(defaultRate/rate, 0.35, 2.0)
}

func chanHealthWeight(cs *chanStat, now time.Time) float64 {
	if cs == nil {
		return 1.0
	}
	succ := cs.successEWMA
	if cs.samples == 0 {
		succ = 0.95
	} else if !cs.lastUpdate.IsZero() {
		// 失败影响随时间向健康基准缓慢恢复（逐步恢复流量，避免一次错误永久压死渠道）。
		dt := now.Sub(cs.lastUpdate).Seconds()
		if dt > 0 {
			alpha := 1.0 - math.Exp(-dt/180.0)
			succ = succ + (0.95-succ)*alpha
		}
	}
	succ = clamp(succ, 0.05, 1.0)
	w := 0.15 + 0.85*succ

	// 显式 Retry-After（如 429 重置点）：退避期内显著降权，到期后 90s 线性恢复。
	if !cs.retryAfterUntil.IsZero() {
		if now.Before(cs.retryAfterUntil) {
			w *= 0.05
		} else {
			ramp := clamp(now.Sub(cs.retryAfterUntil).Seconds()/retryRecoveryWindow.Seconds(), 0.0, 1.0)
			w *= 0.3 + 0.7*ramp
		}
	}
	// 一般 Penalize 软退避：退避期 0.2，结束后 60s 线性恢复到 1.0。
	if !cs.softUntil.IsZero() {
		if now.Before(cs.softUntil) {
			w *= 0.2
		} else {
			ramp := clamp(now.Sub(cs.softUntil).Seconds()/softRecoveryWindow.Seconds(), 0.0, 1.0)
			w *= 0.5 + 0.5*ramp
		}
	}
	return clamp(w, 0.005, 1.5)
}

// accountWeight 同池内账号权重：只在快照新鲜且可信时使用余额/临期数值；
// 过期、未刷新或标记 stale 的快照一律按中性处理，避免「只剩 1 分旧临期」的假快照
// 获得高临期奖励，压过同池余额充足的真实账号。
func accountWeight(st pool.Status, maxCredits int64, poolFresh bool, now time.Time) float64 {
	if !poolFresh || st.CreditsStale || st.CreditsUpdatedAt.IsZero() || now.Sub(st.CreditsUpdatedAt) > balanceStaleAfter {
		// 快照不可信：不给临期/余额奖励，只给温和的中性略低权重（0.9），既不会把
		// 过旧 1 分临期捧成高优先，也不会把未知余额账号彻底饿死。
		return 0.9
	}
	cr := st.Credits
	if cr < 0 {
		cr = 0
	}
	ex := st.ExpiringCredits
	if ex < 0 {
		ex = 0
	}
	if ex > cr {
		ex = cr
	}
	creditsRatio := clamp(float64(cr)/float64(maxInt64(maxCredits, 1)), 0.0, 1.0)
	expRatio := clamp(float64(ex)/float64(maxInt64(cr, 1)), 0.0, 1.0)
	w := 0.2 + 0.6*creditsRatio + 0.4*expRatio
	if cr == 0 {
		w = 0.05
	}
	if pool.InUse(st.LastUsedAt, now) {
		w *= 0.5
	}
	return clamp(w, 0.05, 2.0)
}

func accountUsable(st pool.Status, c Candidate, now time.Time) bool {
	if st.Disabled || st.Cooling {
		return false
	}
	if len(st.ModelCooling) > 0 {
		keys := []string{c.Model}
		if bare, ok := provider.StripRateSuffix(c.Model); ok {
			keys = append(keys, bare)
		}
		if i := strings.LastIndex(c.Model, "/"); i >= 0 && i+1 < len(c.Model) {
			keys = append(keys, c.Model[i+1:])
		}
		for _, k := range keys {
			if t, ok := st.ModelCooling[k]; ok && now.Before(t) {
				return false
			}
		}
	}
	return true
}

func (r *Router) targetUnhealthyLocked(b *sessionBinding, model string, now time.Time) bool {
	if b.pool == nil {
		return true
	}
	st, ok := b.pool.Status(b.uid)
	if !ok || st.Disabled || st.Cooling {
		return true
	}
	if len(st.ModelCooling) > 0 {
		for _, m := range []string{model, b.model} {
			if t, ok := st.ModelCooling[m]; ok && now.Before(t) {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Finish 内部：统计与扣费记录
// ---------------------------------------------------------------------------

func (r *Router) recordOutcomeLocked(p Pick, outcome Outcome, now time.Time) {
	ck := chanKey{pool: p.Pool, kind: p.Kind}
	cs := r.chans[ck]
	if cs == nil {
		cs = &chanStat{successEWMA: 0.95, lastUpdate: now, lastSeen: now}
		r.chans[ck] = cs
	}
	if !cs.lastUpdate.IsZero() && now.After(cs.lastUpdate) {
		alpha := 1.0 - math.Exp(-now.Sub(cs.lastUpdate).Seconds()/180.0)
		cs.successEWMA = cs.successEWMA + (0.95-cs.successEWMA)*alpha
	}
	cs.samples++
	cs.lastUpdate = now
	cs.lastSeen = now
	if outcome.Success {
		cs.successEWMA = 0.8*cs.successEWMA + 0.2*1.0
		cs.failStreak = 0
		if outcome.Penalize {
			cs.failStreak = 0
		}
	} else if outcome.Penalize {
		// 只有渠道/账号级惩罚性失败（限流、凭据失效、账号故障、可重试服务故障）才降低
		// 渠道健康度；请求级错误（坏参数/内容拦截/Penalize=false）与渠道健康无关，绝不降权。
		cs.successEWMA = 0.8*cs.successEWMA + 0.2*0.0
		cs.failStreak++
		step := time.Duration(10*cs.failStreak) * time.Second
		if step > maxChannelBackoff {
			step = maxChannelBackoff
		}
		if until := now.Add(step); until.After(cs.softUntil) {
			cs.softUntil = until
		}
	}
	if outcome.Success && outcome.Latency > 0 {
		if cs.latencyEWMA <= 0 {
			cs.latencyEWMA = outcome.Latency
		} else {
			cs.latencyEWMA = time.Duration(0.7*float64(cs.latencyEWMA) + 0.3*float64(outcome.Latency))
		}
	}
	if outcome.RetryAfter > 0 {
		d := outcome.RetryAfter
		if d > 30*time.Minute {
			d = 30 * time.Minute
		}
		if until := now.Add(d); until.After(cs.retryAfterUntil) {
			cs.retryAfterUntil = until
		}
	}

}

// ---------------------------------------------------------------------------
// 惰性 GC 与数学小工具
// ---------------------------------------------------------------------------

func (r *Router) gcLocked(now time.Time) {
	if !r.lastGC.IsZero() && now.Sub(r.lastGC) < gcInterval {
		return
	}
	r.lastGC = now
	// 防御兜底：约定上每次 Begin 都必配对 Finish，若极端情况下调用方遗漏 Finish，
	// 超过 1h 的孤立在途记录也会被回收，避免内存与预算永久滞留。
	for token, inf := range r.inflight {
		if now.Sub(inf.pick.startedAt) > time.Hour {
			delete(r.inflight, token)
			if pt := r.pools[inf.pick.Pool]; pt != nil {
				pt.inFlight--
				if pt.inFlight < 0 {
					pt.inFlight = 0
				}
				pt.inFlightBudget -= inf.cost
				if pt.inFlightBudget < 0 || pt.inFlight == 0 {
					pt.inFlightBudget = 0
				}
			}
		}
	}
	for sid, b := range r.sessions {
		if now.After(b.expiresAt) {
			delete(r.sessions, sid)
		}
	}
	for ck, cs := range r.chans {
		if now.Sub(cs.lastSeen) > 24*time.Hour {
			delete(r.chans, ck)
		}
	}
	for tp, pt := range r.pools {
		if !pt.lastSeen.IsZero() && now.Sub(pt.lastSeen) > 24*time.Hour && pt.inFlight == 0 {
			delete(r.pools, tp)
		}
	}
}

func validFloat(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func clamp(v, lo, hi float64) float64 {
	if !validFloat(v) {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
