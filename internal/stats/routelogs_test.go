package stats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordRouteMasksAccountBeforePersistAndDisplay(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	const rawUID = "QA_ACC_PRIVATE_1606848467182378"
	s.RecordRoute("req-1", "deepseek-v4.1-flash", []RouteAttempt{
		{Channel: "traecode", Account: rawUID, Model: "deepseek-v4.1-flash", Kind: "rate_limit", Status: 429, DurationMS: 320},
		{Channel: "workbuddy", Account: "wb-99887766", Model: "deepseek-v4.1-flash", Kind: "ok", Status: 200, DurationMS: 850},
	}, true)

	got := s.QueryRoutes(RouteQuery{Limit: 10})
	if len(got) != 1 {
		t.Fatalf("got %d rows, want 1", len(got))
	}
	j, _ := json.Marshal(got[0])
	rawFile, err := os.ReadFile(dir + "/route-logs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{rawUID, "wb-99887766"} {
		if strings.Contains(string(j), leaked) || strings.Contains(string(rawFile), leaked) {
			t.Fatalf("原始账号信息泄露 %q: api=%s file=%s", leaked, j, rawFile)
		}
	}
	if got[0].Attempts[0].Account != HashRouteAccount(rawUID) {
		t.Fatalf("Account 应为哈希脱敏值，得到 %q", got[0].Attempts[0].Account)
	}

	byFail := s.QueryRoutes(RouteQuery{FailChannel: "traecode"})
	if len(byFail) != 1 || byFail[0].Channel != "workbuddy" {
		t.Fatalf("按失败渠道筛选未命中切换成功记录: %+v", byFail)
	}
	byCh := s.QueryRoutes(RouteQuery{Channel: "traecode"})
	if len(byCh) != 1 {
		t.Fatalf("按经过渠道筛选失败: %d", len(byCh))
	}
	onlyFail := s.QueryRoutes(RouteQuery{OnlyFailed: true})
	if len(onlyFail) != 0 {
		t.Fatalf("成功切换不应算入最终失败: %d", len(onlyFail))
	}

	s2, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	reloaded := s2.QueryRoutes(RouteQuery{FailChannel: "traecode", Kind: "rate_limit"})
	if len(reloaded) != 1 || len(reloaded[0].Attempts) != 2 {
		t.Fatalf("重启恢复路由日志失败: %+v", reloaded)
	}
}

func TestRecordRouteRetentionByAgeAndSize(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := s.routeJournal()
	now := time.Now()
	rs.mu.Lock()
	rs.nowFn = func() time.Time { return now }
	old := RouteRecord{RequestID: "old", Time: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano), Model: "m", Success: true,
		Attempts: []RouteAttempt{{Channel: "workbuddy", Kind: "ok", Status: 200}}}
	fresh := RouteRecord{RequestID: "fresh", Time: now.Add(-time.Hour).Format(time.RFC3339Nano), Model: "m", Success: true,
		Attempts: []RouteAttempt{{Channel: "workbuddy", Kind: "ok", Status: 200}}}
	for _, r := range []RouteRecord{old, fresh} {
		b, _ := json.Marshal(r)
		b = append(b, '\n')
		rs.rows = append(rs.rows, r)
		_ = b
	}
	rs.recalcBytesLocked()
	rs.reindexLocked()
	rs.recalcBytesLocked()
	rs.pruneLocked(now.Add(-routeLogRetention))
	if len(rs.rows) != 1 || rs.rows[0].RequestID != "fresh" {
		t.Fatalf("7 天滚动清理未生效: %+v", rs.rows)
	}
	rs.liveBytes = routeLogMaxBytes + 1
	rs.pruneLocked(now.Add(-routeLogRetention))
	rs.mu.Unlock()

	if _, err := New(dir, nil); err != nil {
		t.Fatal(err)
	}
}

func TestHashRouteAccountNeverPassesRawThrough(t *testing.T) {
	// 即使原始 UID 恰好长得像 "acct-"+12hex，也必须再哈希，不能原样返回。
	raw := "acct-0123456789ab"
	got := HashRouteAccount(raw)
	if got == raw {
		t.Fatalf("形似哈希的原始 UID 不应被原样放行: %s", got)
	}
	if HashRouteAccount("") != "" {
		t.Fatal("空 UID 应保持空串")
	}
}

func TestRouteHTTP200StreamErrorCountsAsAttemptFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 首个渠道 HTTP 200 但流内错误帧（kind=stream_error），备用渠道成功。
	s.RecordRoute("req-stream", "kimi-k3.2-flash", []RouteAttempt{
		{Channel: "traework", Account: "u-111", Model: "kimi", Kind: "stream_error", Status: 200, DurationMS: 40},
		{Channel: "workbuddy", Account: "u-222", Model: "kimi", Kind: "ok", Status: 200, DurationMS: 300},
	}, true)
	got := s.QueryRoutes(RouteQuery{FailChannel: "traework", Kind: "stream_error"})
	if len(got) != 1 || !got[0].Success {
		t.Fatalf("HTTP 200 + stream_error 应作为失败渠道可追溯: %+v", got)
	}
}

func TestRecordRouteAccountHashStableAcrossReload(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	const rawUID = "acct-0123456789ab" // 即使 UID 本身长成哈希形态
	s.RecordRoute("req-stable-1", "deepseek-v4.1-flash", []RouteAttempt{
		{Channel: "workbuddy", Account: rawUID, Model: "deepseek-v4.1-flash", Kind: "ok", Status: 200},
	}, true)
	before := s.QueryRoutes(RouteQuery{Limit: 10})
	if len(before) != 1 {
		t.Fatal("missing record")
	}
	wantAcct := before[0].Attempts[0].Account

	// 多次重启加载：标识必须保持稳定，且绝不等于原始 UID。
	for i := 0; i < 3; i++ {
		s2, err := New(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		rows := s2.QueryRoutes(RouteQuery{Limit: 10})
		if len(rows) != 1 || rows[0].Attempts[0].Account != wantAcct {
			t.Fatalf("第 %d 次重启后脱敏标识变化: got %+v want %s", i+1, rows, wantAcct)
		}
	}
	if wantAcct == rawUID {
		t.Fatal("脱敏标识不得等于原始 UID")
	}
}

func TestRouteLogDiskSizeLimitEnforced(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := s.routeJournal()
	rs.mu.Lock()
	// 直接构造超过 50 MiB 的模拟有效行集合（带真实大字段），调用 pruneLocked 落盘并检查磁盘文件。
	bigModel := strings.Repeat("m", 120)
	nowStr := time.Now().Format(time.RFC3339Nano)
	total := 0
	for rs.liveBytes <= routeLogMaxBytes*11/10 && total < routeLogMemCap+5000 {
		r := RouteRecord{Version: routeLogFormatVersion, RequestID: "req-big-" + strconv.Itoa(total), Time: nowStr, Model: bigModel, Success: true,
			Attempts: make([]RouteAttempt, 12)}
		for i := range r.Attempts {
			r.Attempts[i] = RouteAttempt{Channel: "workbuddy", Account: HashRouteAccount("uid-" + strconv.Itoa(total)), Model: bigModel, Kind: "ok", Status: 200, DurationMS: 100}
		}
		rs.rows = append(rs.rows, r)
		rs.liveBytes += routeLineSize(r)
		total++
	}
	if rs.liveBytes <= routeLogMaxBytes {
		t.Fatalf("测试构造的数据未超过 50 MiB: %d", rs.liveBytes)
	}
	rs.writeAllLocked()
	// 写入后模拟超出阈值再触发裁剪
	rs.liveBytes = routeLogMaxBytes + 1024
	rs.pruneLocked(time.Now().Add(-routeLogRetention))
	rs.mu.Unlock()

	st, err := os.Stat(filepath.Join(dir, "route-logs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > routeLogMaxBytes {
		t.Fatalf("落盘文件超过 50 MiB 上限: size=%d", st.Size())
	}
}

func TestRecordRouteConcurrent(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				s.RecordRoute("req-concurrent-"+strconv.Itoa(g)+"-"+strconv.Itoa(i), "kimi-k3.2-flash", []RouteAttempt{
					{Channel: "workbuddy", Account: "u12345678", Kind: "ok", Status: 200, DurationMS: 10},
				}, true)
				_ = s.QueryRoutes(RouteQuery{Limit: 20})
			}
		}(g)
	}
	wg.Wait()
	got := s.QueryRoutes(RouteQuery{Limit: 500})
	if len(got) != 200 {
		t.Fatalf("并发写入条数不符: got %d want 200", len(got))
	}
}

func TestRecordRouteEffortEnumPersistAndReload(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	valid := []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra", "none", "off", "auto"}
	var attempts []RouteAttempt
	for i, e := range valid {
		attempts = append(attempts, RouteAttempt{
			Channel: "workbuddy", Account: "u-eff-" + strconv.Itoa(i), Model: "m",
			Kind: "ok", Status: 200, RequestedEffort: e, EffectiveEffort: valid[len(valid)-1-i],
		})
	}
	invalid := []string{"HIGH", " max", "xhigh ", "extreme", "<script>alert(1)</script>", "low\nhigh", "NONE"}
	for _, bad := range invalid {
		attempts = append(attempts, RouteAttempt{
			Channel: "workbuddy", Account: "u-bad-" + bad, Model: "m",
			Kind: "ok", Status: 200, RequestedEffort: bad, EffectiveEffort: bad,
		})
	}
	s.RecordRoute("req-efforts", "m", attempts, true)

	checkEfforts := func(label string, rows []RouteRecord) {
		t.Helper()
		if len(rows) != 1 || len(rows[0].Attempts) != len(attempts) {
			t.Fatalf("%s: 记录数/尝试数不符: %+v", label, rows)
		}
		for i, e := range valid {
			a := rows[0].Attempts[i]
			if a.RequestedEffort != e || a.EffectiveEffort != valid[len(valid)-1-i] {
				t.Fatalf("%s: 合法枚举未保留 i=%d: %+v", label, i, a)
			}
		}
		for i := range invalid {
			a := rows[0].Attempts[len(valid)+i]
			if a.RequestedEffort != "" || a.EffectiveEffort != "" {
				t.Fatalf("%s: 非枚举档位未过滤: %+v", label, a)
			}
		}
	}

	checkEfforts("内存查询", s.QueryRoutes(RouteQuery{Limit: 10}))
	rawFile, err := os.ReadFile(filepath.Join(dir, "route-logs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"<script>", "extreme", "HIGH", `"requested_effort":""`} {
		if strings.Contains(string(rawFile), leaked) {
			t.Fatalf("落盘文件包含未过滤内容 %q: %s", leaked, rawFile)
		}
	}

	s2, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkEfforts("重启重载", s2.QueryRoutes(RouteQuery{Limit: 10}))
}

func TestRouteLogsReloadLegacyAndUnknownEfforts(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Format(time.RFC3339Nano)
	legacy := `{"request_id":"legacy-no-effort","time":"` + now + `","model":"m","success":true,"attempts":[{"channel":"workbuddy","account":"raw-uid-1","model":"m","kind":"ok","status":200,"duration_ms":12}]}`
	mixed := `{"v":1,"request_id":"mixed-effort","time":"` + now + `","model":"m","success":true,"attempts":[{"channel":"workbuddy","account":"` + HashRouteAccount("u1") + `","model":"m","kind":"ok","status":200,"requested_effort":"max","effective_effort":"xhigh"},{"channel":"workbuddy","account":"` + HashRouteAccount("u2") + `","model":"m","kind":"ok","status":200,"requested_effort":"bogus","effective_effort":"ULTRA"}]}`
	// 末行不带换行也应正常重载。
	if err := os.WriteFile(filepath.Join(dir, "route-logs.jsonl"), []byte(legacy+"\n"+mixed), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := s.QueryRoutes(RouteQuery{Limit: 10})
	if len(rows) != 2 {
		t.Fatalf("旧记录或混合记录未加载: %+v", rows)
	}
	for _, r := range rows {
		switch r.RequestID {
		case "legacy-no-effort":
			if r.Attempts[0].RequestedEffort != "" || r.Attempts[0].EffectiveEffort != "" {
				t.Fatalf("无档位旧记录应保持空值: %+v", r.Attempts[0])
			}
			if r.Attempts[0].Account != HashRouteAccount("raw-uid-1") {
				t.Fatalf("旧记录账号脱敏回归: %+v", r.Attempts[0])
			}
		case "mixed-effort":
			if r.Attempts[0].RequestedEffort != "max" || r.Attempts[0].EffectiveEffort != "xhigh" {
				t.Fatalf("合法档位重载丢失: %+v", r.Attempts[0])
			}
			if r.Attempts[1].RequestedEffort != "" || r.Attempts[1].EffectiveEffort != "" {
				t.Fatalf("磁盘非法档位未在重载时清洗: %+v", r.Attempts[1])
			}
		default:
			t.Fatalf("意外 request_id: %s", r.RequestID)
		}
	}
	rawFile, err := os.ReadFile(filepath.Join(dir, "route-logs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawFile), "bogus") || strings.Contains(string(rawFile), "ULTRA") || strings.Contains(string(rawFile), "raw-uid-1") {
		t.Fatalf("重载清理后磁盘仍残留非法档位或原始 UID: %s", rawFile)
	}
}
