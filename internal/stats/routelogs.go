package stats

// 路由尝试日志：记录一次客户端逻辑请求在统一模型模式（及普通跨渠道重试）下的
// 每次上游尝试，供管理员在「运行统计 → 请求日志」追溯失败渠道与切换结果。
//
// 安全边界（强制）：
//   - Account 传入的是原始账号 UID，进入 RecordRoute 后**立即**做不可逆哈希脱敏，
//     无任何例外（包括看起来已带 acct- 前缀的真实 UID），磁盘与接口绝不出现原始 UID；
//   - Kind 只接受固定错误分类标识（rate_limit / timeout / server_error / ok 等），
//     RequestedEffort / EffectiveEffort 只接受固定思考档位枚举，未知字符串一律过滤，
//     不接收、不存储任何上游错误原文、对话正文、工具参数或 token；
//   - Channel / Model 仅保留安全字符，防控制字符与注入。

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	routeLogRetention    = 7 * 24 * time.Hour
	routeLogMaxBytes     = int64(50 * 1024 * 1024)
	routeLogMemCap       = 20000 // 内存条目软上限（触发批量清理）
	routeLogQueryLimit   = 500
	routeLogCompactRatio = 2 // 无效磁盘字节超过有效字节*2 且超过 2MiB 时压缩
	routeLogCompactMin   = 2 * 1024 * 1024
)

// RouteAttempt 一次上游渠道/账号尝试（仅安全元数据，无错误原文）。
type RouteAttempt struct {
	Channel         string `json:"channel"`
	Account         string `json:"account"` // 输入原始 UID，落盘/展示前已哈希脱敏
	Model           string `json:"model"`
	Kind            string `json:"kind"` // ok / rate_limit / timeout / server_error / stream_error ...
	Status          int    `json:"status"`
	DurationMS      int64  `json:"duration_ms"`
	RequestedEffort string `json:"requested_effort,omitempty"`
	EffectiveEffort string `json:"effective_effort,omitempty"`
}

const routeLogFormatVersion = 1

var reMaskedAccount = regexp.MustCompile(`^acct-[0-9a-f]{12}$`)

// RouteRecord 一次逻辑请求的路由日志（合并多次尝试为一行，明细在 Attempts）。
type RouteRecord struct {
	Version   int            `json:"v,omitempty"` // 格式版本：v=1 表示 Account 字段已是哈希脱敏值
	RequestID string         `json:"request_id"`
	Time      string         `json:"time"` // RFC3339Nano，本地时区
	Model     string         `json:"model"`
	Success   bool           `json:"success"` // 最终逻辑请求是否成功
	Channel   string         `json:"channel"` // 最终尝试所在渠道
	Status    int            `json:"status"`  // 最终状态码（最后一次尝试）
	Attempts  []RouteAttempt `json:"attempts"`
}

// RouteQuery 请求日志筛选条件。
type RouteQuery struct {
	Limit       int
	Channel     string // 任一尝试经过该渠道
	FailChannel string // 该渠道在其中有失败尝试（即使最终备用渠道成功）
	Model       string // 模型名包含匹配（不区分大小写）
	Kind        string // 任一尝试的 Kind 匹配
	OnlyFailed  bool   // 仅最终失败的请求
	Since       time.Time
	Until       time.Time
}

type routeStore struct {
	mu        sync.Mutex
	file      string
	dir       string
	logf      func(string, ...any)
	rows      []RouteRecord // 按写入顺序升序（旧在前）
	deadBytes int64         // 已被覆盖的旧行在磁盘上占用的字节估算
	liveBytes int64         // 当前有效行对应的磁盘字节估算
	index     map[string]int
	nowFn     func() time.Time
}

// HashRouteAccount 对原始账号 UID 做不可逆哈希脱敏（SHA-256 前 12 位 hex）。
// 空串返回空；其余任何非空输入（包括形似哈希的字符串）一律哈希。
func HashRouteAccount(uid string) string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(uid))
	return "acct-" + hex.EncodeToString(sum[:6])
}

func cleanRouteToken(s string, max int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == '/' || r == ':' {
			b.WriteRune(r)
		}
		if b.Len() >= max {
			break
		}
	}
	return b.String()
}

func cleanRouteKind(k string) string {
	k = strings.ToLower(strings.TrimSpace(k))
	switch k {
	case "", "ok", "success":
		return "ok"
	}
	out := make([]rune, 0, 32)
	for _, r := range k {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			out = append(out, r)
		}
		if len(out) >= 32 {
			break
		}
	}
	return string(out)
}

// cleanRouteEffort 只保留固定思考档位枚举，防止未知字符串随路由日志落盘。
func cleanRouteEffort(e string) string {
	switch e {
	case "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "none", "off", "auto":
		return e
	default:
		return ""
	}
}

func sanitizeRouteEfforts(r *RouteRecord) {
	for i := range r.Attempts {
		r.Attempts[i].RequestedEffort = cleanRouteEffort(r.Attempts[i].RequestedEffort)
		r.Attempts[i].EffectiveEffort = cleanRouteEffort(r.Attempts[i].EffectiveEffort)
	}
}

func cloneRouteRecord(r RouteRecord) RouteRecord {
	cp := r
	cp.Attempts = append([]RouteAttempt(nil), r.Attempts...)
	return cp
}

func (s *Stats) routeJournal() *routeStore {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	if s.routes != nil {
		return s.routes
	}
	dir := s.dir
	if dir == "" {
		dir = "."
	}
	rs := &routeStore{
		file:  filepath.Join(dir, "route-logs.jsonl"),
		dir:   dir,
		logf:  s.logf,
		index: make(map[string]int),
		nowFn: time.Now,
	}
	if rs.logf == nil {
		rs.logf = func(string, ...any) {}
	}
	_ = rs.loadLocked()
	s.routes = rs
	return rs
}

func (rs *routeStore) reindexLocked() {
	rs.index = make(map[string]int, len(rs.rows))
	for i, r := range rs.rows {
		rs.index[r.RequestID] = i
	}
}

func routeLineSize(r RouteRecord) int64 {
	b, err := json.Marshal(r)
	if err != nil {
		return 256
	}
	return int64(len(b) + 1)
}

func (rs *routeStore) loadLocked() error {
	f, err := os.Open(rs.file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	cutoff := rs.nowFn().Add(-routeLogRetention)
	positions := make(map[string]int)
	kept := make(map[string]RouteRecord)
	originalBytes := int64(0)
	keptBytes := int64(0)
	br := bufio.NewReader(f)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			originalBytes += int64(len(line))
			trim := strings.TrimSpace(string(line))
			if trim != "" {
				var r RouteRecord
				if json.Unmarshal([]byte(trim), &r) == nil && r.RequestID != "" {
					sanitizeRouteEfforts(&r)
					// 只信任带本模块版本标记 v=1 的日志行中已脱敏的 acct-<12hex> 标识；
					// 其余任何内容（含旧版无 v 字段行、异常手工写入）一律重新哈希。
					for i := range r.Attempts {
						if r.Version == routeLogFormatVersion && reMaskedAccount.MatchString(r.Attempts[i].Account) {
							continue
						}
						r.Attempts[i].Account = HashRouteAccount(r.Attempts[i].Account)
					}
					r.Version = routeLogFormatVersion
					ts, perr := parseRouteTime(r.Time)
					if perr == nil && !ts.Before(cutoff) {
						if pos, dup := positions[r.RequestID]; dup {
							keptBytes -= routeLineSize(kept[r.RequestID])
							kept[r.RequestID] = r
							_ = pos
						} else {
							positions[r.RequestID] = 1
						}
						kept[r.RequestID] = r
					}
				}
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				rs.logf("route-logs 读取中断，已忽略尾部损坏行: %v", rerr)
			}
			break
		}
	}
	_ = f.Close()

	// 按时间稳定排序；同时丢弃过旧记录。
	out := make([]RouteRecord, 0, len(kept))
	for _, r := range kept {
		ts, err := parseRouteTime(r.Time)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	for len(out) > routeLogMemCap {
		// 超出内存软上限时按 80% 批量保留（切片整体前移一次 O(n)）。
		dropN := len(out) - routeLogMemCap*8/10
		if dropN < 1 {
			dropN = 1
		}
		copy(out, out[dropN:])
		out = out[:len(out)-dropN]
	}
	rs.rows = out
	rs.reindexLocked()
	rs.recalcBytesLocked()
	// 若体积超上限，先批量淘汰旧行至 90% 上限（pruneLocked 内部会落盘）。
	if rs.liveBytes > routeLogMaxBytes {
		rs.pruneLocked(cutoff)
		return nil
	}
	// 加载时若存在被过滤/覆盖的脏行，立即原子重写清理磁盘文件。
	var cleanBytes int64
	for _, r := range rs.rows {
		cleanBytes += routeLineSize(r)
	}
	if originalBytes != cleanBytes {
		rs.writeAllLocked()
	}
	return nil
}

func (rs *routeStore) recalcBytesLocked() {
	var b int64
	for _, r := range rs.rows {
		b += routeLineSize(r)
	}
	rs.liveBytes = b
	rs.deadBytes = 0
}

func parseRouteTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

func (rs *routeStore) writeAllLocked() {
	tmp := rs.file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		rs.logf("route-logs 创建临时文件失败: %v", err)
		return
	}
	w := bufio.NewWriter(f)
	var written int64
	out := make([]RouteRecord, 0, len(rs.rows))
	for _, r := range rs.rows {
		b, merr := json.Marshal(r)
		if merr != nil {
			continue
		}
		b = append(b, '\n')
		if _, werr := w.Write(b); werr != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			rs.logf("route-logs 重写失败: %v", werr)
			return
		}
		written += int64(len(b))
		out = append(out, r)
	}
	if ferr := w.Flush(); ferr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		rs.logf("route-logs flush 失败: %v", ferr)
		return
	}
	_ = f.Close()
	if rerr := os.Rename(tmp, rs.file); rerr != nil {
		_ = os.Remove(tmp)
		rs.logf("route-logs rename 失败: %v", rerr)
		return
	}
	rs.rows = out
	rs.reindexLocked()
	rs.liveBytes = written
	rs.deadBytes = 0
}

// pruneLocked 批量淘汰最旧记录直到满足年龄、字节与内存上限，并一次性压缩文件。
func (rs *routeStore) pruneLocked(cutoff time.Time) {
	drop := 0
	for drop < len(rs.rows) {
		ts, err := parseRouteTime(rs.rows[drop].Time)
		if err != nil || ts.Before(cutoff) {
			drop++
			continue
		}
		break
	}
	// 若年龄清完仍超体积上限，继续从最旧往下按字节淘汰到 90% 上限。
	sizeDrop := 0
	var exactLive int64
	for i := drop; i < len(rs.rows); i++ {
		exactLive += routeLineSize(rs.rows[i])
	}
	for sizeDrop < len(rs.rows)-drop && exactLive > routeLogMaxBytes*9/10 {
		exactLive -= routeLineSize(rs.rows[drop+sizeDrop])
		sizeDrop++
	}
	// 内存软上限按 80% 批量回收（避免每次请求触发全量重写）。
	memDrop := 0
	if len(rs.rows)-drop-sizeDrop > routeLogMemCap {
		memDrop = (len(rs.rows) - drop - sizeDrop) * 2 / 10
	}
	totalDrop := drop + sizeDrop + memDrop
	if totalDrop > 0 {
		keep := make([]RouteRecord, len(rs.rows)-totalDrop)
		copy(keep, rs.rows[totalDrop:])
		rs.rows = keep
		rs.writeAllLocked()
	}
}

// RecordRoute 记录一次逻辑请求的路由尝试（每个逻辑请求结束调用一次）。
// requestID 由核心生成（无凭证）；为空时自动补一个非敏感时间哈希。
// attempts 内 Account 传入原始 UID，在此处立即哈希脱敏后再进内存与磁盘。
func (s *Stats) RecordRoute(requestID, model string, attempts []RouteAttempt, success bool) {
	if len(attempts) == 0 {
		return
	}
	rs := s.routeJournal()
	rs.mu.Lock()
	defer rs.mu.Unlock()

	now := rs.nowFn()
	if strings.TrimSpace(requestID) == "" {
		sum := sha256.Sum256([]byte(strings.Join([]string{model, now.Format(time.RFC3339Nano)}, "|")))
		requestID = "req-auto-" + hex.EncodeToString(sum[:6])
	}
	rec := RouteRecord{
		Version:   routeLogFormatVersion,
		RequestID: cleanRouteToken(requestID, 80),
		Time:      now.Format(time.RFC3339Nano),
		Model:     cleanRouteToken(model, 128),
		Success:   success,
		Attempts:  make([]RouteAttempt, 0, len(attempts)),
	}
	if rec.RequestID == "" {
		rec.RequestID = "req-" + now.Format("20060102150405.000000000")
	}
	for _, a := range attempts {
		dms := a.DurationMS
		if dms < 0 {
			dms = 0
		}
		rec.Attempts = append(rec.Attempts, RouteAttempt{
			Channel:         cleanRouteToken(a.Channel, 32),
			Account:         HashRouteAccount(a.Account),
			Model:           cleanRouteToken(a.Model, 128),
			Kind:            cleanRouteKind(a.Kind),
			Status:          a.Status,
			DurationMS:      dms,
			RequestedEffort: cleanRouteEffort(a.RequestedEffort),
			EffectiveEffort: cleanRouteEffort(a.EffectiveEffort),
		})
	}
	last := rec.Attempts[len(rec.Attempts)-1]
	rec.Channel = last.Channel
	rec.Status = last.Status

	// 若最后一次尝试 status=200 但 kind 不是 ok（例如 HTTP 200 流内错误帧），
	// 该次尝试本身仍属失败；逻辑请求 success 由核心结合真实结果传入，不做反向覆盖。
	b, err := json.Marshal(rec)
	if err != nil {
		rs.logf("route-logs marshal 失败: %v", err)
		return
	}
	b = append(b, '\n')

	// 常数时间追加与索引更新；重复 requestID 仅更新内存并追加新版本，旧行计入 deadBytes，
	// 达到阈值后再批量压缩，绝不每请求重写全文件。
	if err := os.MkdirAll(rs.dir, 0o755); err != nil {
		rs.logf("route-logs 创建目录失败: %v", err)
	} else {
		f, oerr := os.OpenFile(rs.file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if oerr == nil {
			_, werr := f.Write(b)
			_ = f.Close()
			if werr != nil {
				rs.logf("route-logs 追加失败: %v", werr)
			}
		} else {
			rs.logf("route-logs 打开失败: %v", oerr)
		}
	}

	if idx, ok := rs.index[rec.RequestID]; ok && idx >= 0 && idx < len(rs.rows) {
		oldSize := routeLineSize(rs.rows[idx])
		rs.rows[idx] = rec
		rs.deadBytes += oldSize
		rs.liveBytes += int64(len(b)) - oldSize
	} else {
		rs.rows = append(rs.rows, rec)
		rs.index[rec.RequestID] = len(rs.rows) - 1
		rs.liveBytes += int64(len(b))
	}

	oldest, _ := parseRouteTime(rs.rows[0].Time)
	cutoff := now.Add(-routeLogRetention)
	needPrune := (!oldest.IsZero() && oldest.Before(cutoff)) || len(rs.rows) > routeLogMemCap || (rs.liveBytes+rs.deadBytes) > routeLogMaxBytes
	if needPrune {
		rs.pruneLocked(cutoff)
	}
	if rs.deadBytes > routeLogCompactMin && rs.deadBytes > rs.liveBytes*routeLogCompactRatio {
		rs.writeAllLocked()
	}
}

// QueryRoutes 返回匹配的路由请求日志（按时间倒序，最新在前），仅返回保留窗口内数据。
func (s *Stats) QueryRoutes(q RouteQuery) []RouteRecord {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > routeLogQueryLimit {
		limit = routeLogQueryLimit
	}
	rs := s.routeJournal()
	rs.mu.Lock()
	defer rs.mu.Unlock()

	cutoff := rs.nowFn().Add(-routeLogRetention)
	q.Channel = strings.TrimSpace(q.Channel)
	q.FailChannel = strings.TrimSpace(q.FailChannel)
	q.Model = strings.ToLower(strings.TrimSpace(q.Model))
	rawKind := strings.TrimSpace(q.Kind)
	if rawKind == "" {
		q.Kind = ""
	} else {
		q.Kind = cleanRouteKind(rawKind)
	}

	out := make([]RouteRecord, 0, limit)
	for i := len(rs.rows) - 1; i >= 0 && len(out) < limit; i-- {
		r := rs.rows[i]
		ts, err := parseRouteTime(r.Time)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		if !matchRouteRecord(r, q) {
			continue
		}
		out = append(out, cloneRouteRecord(r))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out
}

// RouteChannels 返回保留窗口内日志中出现过的渠道列表（供管理端筛选下拉框）。
func (s *Stats) RouteChannels() []string {
	rs := s.routeJournal()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	cutoff := rs.nowFn().Add(-routeLogRetention)
	set := make(map[string]bool)
	for _, r := range rs.rows {
		ts, err := parseRouteTime(r.Time)
		if err != nil || ts.Before(cutoff) {
			continue
		}
		for _, a := range r.Attempts {
			if a.Channel != "" {
				set[a.Channel] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// attemptFailed 判定单次尝试是否失败：HTTP >=400，或状态码 200 但 Kind 非 ok
// （例如流内错误帧 / 业务错误 envelope）。
func attemptFailed(a RouteAttempt) bool {
	if a.Status >= 400 {
		return true
	}
	k := a.Kind
	return k != "" && k != "ok" && k != "success"
}

func matchRouteRecord(r RouteRecord, q RouteQuery) bool {
	if q.OnlyFailed && r.Success {
		return false
	}
	if q.Model != "" && !strings.Contains(strings.ToLower(r.Model), q.Model) {
		return false
	}
	if q.Channel != "" {
		found := r.Channel == q.Channel
		for _, a := range r.Attempts {
			if a.Channel == q.Channel {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if q.FailChannel != "" {
		found := false
		for _, a := range r.Attempts {
			if a.Channel == q.FailChannel && attemptFailed(a) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if q.Kind != "" {
		found := false
		for _, a := range r.Attempts {
			if a.Kind == q.Kind {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if !q.Since.IsZero() || !q.Until.IsZero() {
		ts, err := parseRouteTime(r.Time)
		if err == nil {
			if !q.Since.IsZero() && ts.Before(q.Since) {
				return false
			}
			if !q.Until.IsZero() && ts.After(q.Until) {
				return false
			}
		}
	}
	return true
}

// RouteSummaryFor 返回匹配 requestID 的路由记录（用于与 ReqRow 关联展开）。
func (s *Stats) RouteSummaryFor(requestIDs []string) map[string]RouteRecord {
	rs := s.routeJournal()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	cutoff := rs.nowFn().Add(-routeLogRetention)
	out := make(map[string]RouteRecord, len(requestIDs))
	for _, id := range requestIDs {
		if idx, ok := rs.index[id]; ok && idx >= 0 && idx < len(rs.rows) {
			ts, err := parseRouteTime(rs.rows[idx].Time)
			if err == nil && !ts.Before(cutoff) {
				out[id] = cloneRouteRecord(rs.rows[idx])
			}
		}
	}
	return out
}
