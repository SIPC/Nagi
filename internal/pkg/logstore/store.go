// Package logstore 保存本机日志。每个库有独立且持久的来源编号和只增序号；
// 不负责网络传输、身份、选路或通知，未来的 mesh 查询/复制复用这里的记录与缺口信息。
package logstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/diskspace"
)

// 类别决定清理顺序，先清低优先级，再按采集顺序清最旧的。
const (
	Runtime   = "runtime"
	Access    = "access"
	Container = "container"
	Metrics   = "metrics"
	Task      = "task"
	Audit     = "audit"
	Security  = "security"
	Alert     = "alert"
	System    = "logstore"
)

const maxRecordBytes = 64 << 10

var ErrCapacity = errors.New("本地日志额度不足")

// ErrArchiveBusy is returned by an Archive's Trim for the background cleanup
// (see BackgroundTrim) that could not make progress promptly, for example
// because its database is in use. Trim runs under the journal lock, so it
// gives up instead of waiting; cleanup retries it later.
var ErrArchiveBusy = errors.New("历史库正忙，稍后再清理")

// backgroundTrim holds the end of the current background cleanup step.
type backgroundTrim struct{}

// BackgroundTrim reports whether a Trim runs for the background cleanup, which
// retries later: such a Trim may return ErrArchiveBusy instead of waiting.
func BackgroundTrim(ctx context.Context) bool {
	_, ok := ctx.Value(backgroundTrim{}).(time.Time)
	return ok
}

// stepEnd is when the current background cleanup step must release the
// journal gate; ok is false outside the background cleanup.
func stepEnd(ctx context.Context) (time.Time, bool) {
	end, ok := ctx.Value(backgroundTrim{}).(time.Time)
	return end, ok
}

// TrimWait bounds how long a background Trim may wait for its database: at
// most limit, and never past the end of the cleanup step holding the gate.
func TrimWait(ctx context.Context, limit time.Duration) time.Duration {
	if end, ok := stepEnd(ctx); ok {
		return max(0, min(limit, time.Until(end)))
	}
	return limit
}

// ErrBusy marks a write that gave up waiting for the journal gate: nothing was
// written. It wraps the context error. A write with a source position
// (RecordCheckpoint, SaveAlertLedger) is retried by its caller from that
// position, so it is not counted as a write failure.
var ErrBusy = errors.New("日志库正忙，稍后重试")

func priority(category string) (int, bool) {
	switch category {
	case Runtime:
		return 0, true
	case Access, Container:
		return 1, true
	case Metrics:
		return 2, true
	case Task:
		return 3, true
	case Audit, Security, Alert, System:
		return 4, true
	}
	return 0, false
}

// Event 的 Time 是来源的事件时间；Received 是本机实际采到的时间，不用远端时间决定清理顺序。
// Data 入库前做通用脱敏；调用方仍须按语义隐藏命令、配置正文和无法自动识别的敏感内容。
type Event struct {
	Seq      int64     `json:"seq"`
	Source   string    `json:"source"`
	Time     time.Time `json:"time"`
	Received time.Time `json:"received"`
	Category string    `json:"category"`
	Kind     string    `json:"kind"`
	Project  string    `json:"project,omitempty"`
	Object   string    `json:"object,omitempty"`
	Data     any       `json:"data"`
}

// Filter 只查本库；After 为独占序号游标（倒序时为上界，0 从最新开始）。
// From/To 为事件时间的闭开区间；副本传输仍默认正序。
type Filter struct {
	After       int64
	NewestFirst bool
	From, To    time.Time
	Category    string
	Project     string
	Object      string
	Search      string
	KindPrefix  string
	Limit       int
	// Live skips records imported from pre-upgrade history (ImportCheckpoint,
	// ImportBatch). Recent copies send only what this machine observed live:
	// imported history stays in its own verifiable stores and their sync.
	Live    bool
	through int64 // ReadPage's scan bound for Live pages; 0 means none
}

// liveScan bounds how many sequence numbers one Live page walks.
var liveScan int64 = 20000

// Pruned 是某类别累计主动清理的范围包络，范围内不表示每条都已删除。
// 每类别只占一行，不会因为清理日志而生成无限增长的清理日志。
type Pruned struct {
	Category string `json:"category"`
	First    int64  `json:"first"`
	Last     int64  `json:"last"`
	Count    int64  `json:"count"`
}

type State struct {
	Source      string         `json:"source"`
	Last        int64          `json:"last"`
	DiskBytes   int64          `json:"disk_bytes"`
	BudgetBytes int64          `json:"budget_bytes"`
	WriteErrors uint64         `json:"write_errors"`
	Failures    []WriteFailure `json:"failures"`
	Pruned      []Pruned       `json:"pruned"`
	Archives    []ArchiveUsage `json:"archives"`
}

// Migration describes live background work, not a durable checkpoint or a copy's state.
type Migration struct {
	ID        string
	Phase     string
	Completed int64
	Total     int64
	Error     string
}

type Store struct {
	gate      chan struct{}
	db        *sql.DB
	path      string
	source    string
	budget    int64
	automatic bool
	statSpace func(string) (int64, int64)
	dbLimit   int64
	closed    bool
	w         writer
	errors    atomic.Uint64
	// lastDisk is the physical size last measured under the gate (see Reserve).
	lastDisk atomic.Int64
	// Report 的失败仅写原始 stderr logger，不能递归写回自身。
	lastError atomic.Int64
	archives  []Archive
	// pruneRate is the time per record (ns) the last journal prune batch
	// took; it sizes the background cleanup's batches (batchFor).
	pruneRate atomic.Int64
	// backfillRate is the time per sequence number (ns) the last
	// log_projects backfill batch took (see backfillStep).
	backfillRate atomic.Int64
	// cleanup wakes cleanupLoop once a write reaches the cleanup line.
	cleanup     chan struct{}
	cleanupOnce sync.Once
	migrations  sync.Map // string → immutable Migration; independent of the disk writer gate.
}

func (s *Store) SetMigration(m Migration) {
	if s != nil {
		s.migrations.Store(m.ID, m)
	}
}

func (s *Store) Migrations() []Migration {
	var out []Migration
	if s != nil {
		s.migrations.Range(func(_, v any) bool {
			out = append(out, v.(Migration))
			return true
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Open 允许小额度供本地测试和近期副本使用；生产节点的范围由 LoadConfig 校验。
// 额度包含此库的索引、WAL 和 SHM。20% 空间留给写事务/清理，不把逻辑正文大小冒充实际占盘。
func Open(ctx context.Context, path string, budget int64) (*Store, error) {
	return open(ctx, path, budget, true, false)
}

func open(ctx context.Context, path string, budget int64, pruneOnOpen, auto bool) (*Store, error) {
	if budget < 2<<20 {
		return nil, fmt.Errorf("日志库额度不能小于 2 MiB")
	}
	d, err := db.Open(path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: d, path: path, statSpace: diskspace.Stat, budget: budget, dbLimit: budget * 4 / 5, gate: make(chan struct{}, 1), cleanup: make(chan struct{}, 1)}
	fail := func(err error) (*Store, error) { d.Close(); return nil, err }
	var vacuum int
	if err := d.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&vacuum); err != nil {
		return fail(err)
	}
	if vacuum != 2 {
		// db.Open 已切换 WAL，空库也可能已有页头。此时仅设置 auto_vacuum 不会生效，
		// 必须在还没有任何历史时初始化页布局，不能在满库上做需要额外整库空间的 VACUUM。
		var tables int
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
			return fail(err)
		}
		if tables != 0 {
			return fail(fmt.Errorf("日志库不是增量回收格式，拒绝未经迁移覆盖历史"))
		}
		if _, err := d.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; VACUUM`); err != nil {
			return fail(err)
		}
	}
	// 单连接且所有查询在锁内读完，任何 checkpoint 都不会被本模块自己的长游标阻塞。
	// 默认 WAL + NORMAL：进程崩溃不丢已提交记录，断电可能丢最后几次提交，但库不会损坏。
	// 审计、安全、告警和日志库自身记录的事务在 write 里临时切到 FULL，断电也不丢。
	// WAL 交给自动 checkpoint（不再每次提交后 TRUNCATE），阈值按额度缩放，
	// WAL 物理大小始终留在额度预留的 20% 以内。
	walPages := min(1000, max(16, budget/32/4096))
	for _, pragma := range []string{
		"PRAGMA auto_vacuum = INCREMENTAL", "PRAGMA synchronous = NORMAL",
		fmt.Sprintf("PRAGMA wal_autocheckpoint = %d", walPages), "PRAGMA journal_size_limit = 0", "PRAGMA temp_store = MEMORY",
	} {
		if _, err := d.ExecContext(ctx, pragma); err != nil {
			return fail(err)
		}
	}
	if _, err := d.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS log_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS log_events (
			seq INTEGER PRIMARY KEY AUTOINCREMENT, time_ns INTEGER NOT NULL, received_ns INTEGER NOT NULL,
			category TEXT NOT NULL, priority INTEGER NOT NULL, kind TEXT NOT NULL,
			project TEXT NOT NULL, object TEXT NOT NULL, data BLOB NOT NULL);
		CREATE INDEX IF NOT EXISTS log_prune ON log_events(priority, seq);
		CREATE INDEX IF NOT EXISTS log_time ON log_events(time_ns, seq);
		CREATE INDEX IF NOT EXISTS log_category ON log_events(category, seq);
		CREATE TABLE IF NOT EXISTS log_pruned (
			category TEXT PRIMARY KEY, first_seq INTEGER NOT NULL, last_seq INTEGER NOT NULL, count INTEGER NOT NULL);
		CREATE TABLE IF NOT EXISTS log_checkpoints (
			key TEXT PRIMARY KEY, data BLOB NOT NULL);
		CREATE TABLE IF NOT EXISTS log_imported (seq INTEGER PRIMARY KEY);
		CREATE TRIGGER IF NOT EXISTS log_imported_delete AFTER DELETE ON log_events
			BEGIN DELETE FROM log_imported WHERE seq=OLD.seq; END;
	`); err != nil {
		return fail(err)
	}
	if auto {
		// 只有新库没有 source。旧库沿用 5 GiB，避免在升级启动时突然淘汰历史。
		if _, err := d.ExecContext(ctx, `INSERT OR IGNORE INTO log_meta SELECT 'auto_capacity','1' WHERE NOT EXISTS (SELECT 1 FROM log_meta WHERE key='source')`); err != nil {
			return fail(err)
		}
		if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM log_meta WHERE key='auto_capacity')`).Scan(&s.automatic); err != nil {
			return fail(err)
		}
		if s.automatic {
			total, _ := diskspace.Stat(path)
			s.budget = automaticBudget(total)
			s.dbLimit = s.budget * 4 / 5
		}
	}
	if err := indexGaps(ctx, d); err != nil {
		return fail(err)
	}
	// recent.db (pruneOnOpen false) is read through copy_origins, not by project.
	if pruneOnOpen {
		if err := indexProjects(ctx, d); err != nil {
			return fail(err)
		}
	}
	var source [16]byte
	if _, err := rand.Read(source[:]); err != nil {
		return fail(err)
	}
	if _, err := d.ExecContext(ctx, `INSERT OR IGNORE INTO log_meta VALUES ('source', ?)`, hex.EncodeToString(source[:])); err != nil {
		return fail(err)
	}
	if err := d.QueryRowContext(ctx, `SELECT value FROM log_meta WHERE key='source'`).Scan(&s.source); err != nil {
		return fail(err)
	}
	var pageSize int64
	if err := d.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return fail(err)
	}
	// 缩小配置时先清历史，再限制新页数；不以新配额静默启动一个已经超大的库。
	if pruneOnOpen {
		if err := s.prune(ctx, s.dbLimit*8/10, 4, time.Time{}, nil); err != nil {
			return fail(err)
		}
	}
	// Free pages are kept for reuse (see reclaimPercent); reclaim them on open
	// only when the files would not fit comfortably, such as after the
	// capacity was lowered.
	if n, err := s.diskBytes(); err != nil {
		return fail(err)
	} else if n > s.dbLimit*reclaimPercent/100 {
		if err := s.compact(ctx); err != nil {
			return fail(err)
		}
	}
	if n, err := s.diskBytes(); err != nil || n > s.budget {
		return fail(fmt.Errorf("日志库无法收缩到额度内: bytes=%d: %v", n, err))
	}
	if _, err := d.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count = %d", s.dbLimit/pageSize)); err != nil {
		return fail(err)
	}
	if pruneOnOpen {
		go s.backfillProjects()
	}
	return s, nil
}

// gapMarker marks collection gaps. The logs page always searches the runtime
// and logstore categories for it, and its few matches are spread through the
// whole history, so checking the search on each record reads the category:
// seconds with a cold page cache, all under the gate. Triggers keep the
// matching sequence numbers in log_gaps; an existing history is indexed once.
const gapMarker = `"history_complete":false`

var gapSchema = fmt.Sprintf(`
	CREATE TABLE log_gaps (seq INTEGER PRIMARY KEY);
	CREATE TRIGGER log_gaps_insert AFTER INSERT ON log_events
		WHEN NEW.category IN ('%[1]s','%[2]s') AND instr(lower(NEW.kind || ' ' || NEW.project || ' ' || NEW.object || ' ' || CAST(NEW.data AS TEXT)),'%[3]s')>0
		BEGIN INSERT OR IGNORE INTO log_gaps(seq) VALUES (NEW.seq); END;
	CREATE TRIGGER log_gaps_delete AFTER DELETE ON log_events WHEN OLD.category IN ('%[1]s','%[2]s')
		BEGIN DELETE FROM log_gaps WHERE seq=OLD.seq; END;
	INSERT INTO log_gaps(seq) SELECT seq FROM log_events WHERE category IN ('%[1]s','%[2]s')
		AND instr(lower(kind || ' ' || project || ' ' || object || ' ' || CAST(data AS TEXT)),'%[3]s')>0;`, Runtime, System, gapMarker)

func indexGaps(ctx context.Context, d *sql.DB) error {
	var exists bool
	if err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='log_gaps')`).Scan(&exists); err != nil || exists {
		return err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, gapSchema); err != nil {
		return err
	}
	return tx.Commit()
}

// gapSearch reports whether every record matching f is in log_gaps: the
// search contains the marker under SQLite's lower(), which folds ASCII only.
func gapSearch(f Filter) bool {
	if f.Category != Runtime && f.Category != System {
		return false
	}
	b := []byte(f.Search)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return strings.Contains(string(b), gapMarker)
}

// Close 等待正在写入的记录，刷新 WAL；关闭后不会生成第二个来源或复用已删除序号。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.stopWriter()
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	if s.closed {
		return nil
	}
	s.closed = true
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return errors.Join(err, s.db.Close())
}

// Record 同步落盘，调用方得到成功后记录已提交。失败不会外送，也不会自动改用控制连接。
func (s *Store) Record(ctx context.Context, e Event) error {
	return s.record(ctx, e, "", nil, false)
}

// RecordCheckpoint 把已采到的记录和来源读取位置放在同一事务内。
// 位置不是可轮换的历史，清理历史不能删除或倒退它；位置本身也受数据库页数硬上限约束。
func (s *Store) RecordCheckpoint(ctx context.Context, e Event, key string, position any) error {
	b, err := json.Marshal(position)
	if err != nil {
		return err
	}
	if key == "" || len(key) > 200 || len(b) > 4096 {
		return fmt.Errorf("无效或过大的日志采集断点")
	}
	return s.record(ctx, e, key, b, false)
}

// ImportCheckpoint atomically reconciles an identical normalized historical
// fact and advances its source position. Normal live writes never deduplicate:
// identical container output lines still represent separate observed facts.
// Data must include the original identity and timestamp. The indexed time match
// allows millisecond precision in legacy SQLite audit stores.
func (s *Store) ImportCheckpoint(ctx context.Context, e Event, key string, position any) error {
	b, err := json.Marshal(position)
	if err != nil {
		return err
	}
	if key == "" || len(key) > 200 || len(b) > 4096 {
		return fmt.Errorf("无效或过大的日志采集断点")
	}
	return s.record(ctx, e, key, b, true)
}

// ImportBatch is ImportCheckpoint for several facts in one transaction, so a
// startup import does not pay one synchronous commit per historical record.
func (s *Store) ImportBatch(ctx context.Context, events []Event, key string, position any) error {
	if s == nil || len(events) == 0 {
		return nil
	}
	b, err := json.Marshal(position)
	if err != nil {
		return err
	}
	if key == "" || len(key) > 200 || len(b) > 4096 {
		return fmt.Errorf("无效或过大的日志采集断点")
	}
	rows := make([]row, 0, len(events))
	for _, e := range events {
		r, err := prepareRow(e)
		if err != nil {
			s.fail(e.Category, 1, 0, err)
			return err
		}
		rows = append(rows, r)
	}
	if err := s.write(ctx, rows, key, b, true); err != nil {
		s.fail(events[0].Category, uint64(len(events)), 0, err)
		return err
	}
	return nil
}

// Checkpoint 返回最近一次已随记录提交的位置；没有位置不等于过去没有日志。
func (s *Store) Checkpoint(ctx context.Context, key string) (json.RawMessage, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.gate }()
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM log_checkpoints WHERE key=?`, key).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return json.RawMessage(b), err
}

func prepareRow(e Event) (row, error) {
	p, ok := priority(e.Category)
	if !ok || e.Kind == "" {
		return row{}, fmt.Errorf("未知日志类别或空事件名称")
	}
	b, err := json.Marshal(e.Data)
	if err != nil {
		return row{}, err
	}
	b, err = sanitizeJSON(b)
	if err != nil {
		return row{}, err
	}
	if len(b) > maxRecordBytes {
		b, _ = json.Marshal(map[string]any{"truncated": true, "original_bytes": len(b), "head": string(b[:8<<10])})
	}
	e.Kind, e.Project, e.Object = clipText(e.Kind, 200), clipText(e.Project, 200), clipText(e.Object, 1000)
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	return row{e: e, p: p, data: b}, nil
}

func (s *Store) record(ctx context.Context, e Event, key string, position []byte, reconcile bool) error {
	if s == nil {
		return nil
	}
	r, err := prepareRow(e)
	if err == nil {
		err = s.write(ctx, []row{r}, key, position, reconcile)
	}
	if err != nil && !(key != "" && errors.Is(err, ErrBusy)) {
		s.fail(e.Category, 1, 0, err)
	}
	return err
}

// writeRows commits one queued batch in a single transaction (FULL sync when it holds important records).
func (s *Store) writeRows(ctx context.Context, rows []row) error {
	return s.write(ctx, rows, "", nil, false)
}

func (s *Store) write(ctx context.Context, rows []row, key string, position []byte, reconcile bool) error {
	reserve, maxP, minP := int64(32<<10), 0, 4
	for _, r := range rows {
		reserve += int64(len(r.data)) * 2
		maxP = max(maxP, r.p)
		minP = min(minP, r.p)
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer func() { <-s.gate }()
	if s.closed {
		return sql.ErrConnDone
	}
	if !s.admits(minP, reserve) {
		return ErrCapacity
	}
	if err := s.prepare(ctx, maxP, reserve); err != nil {
		return err
	}
	if slices.ContainsFunc(rows, func(r row) bool { return important(r.e.Category) }) {
		if _, err := s.db.ExecContext(ctx, `PRAGMA synchronous = FULL`); err != nil {
			return err
		}
		defer s.db.Exec(`PRAGMA synchronous = NORMAL`)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	received := time.Now().UTC().UnixNano()
	for _, r := range rows {
		e := r.e
		query := `INSERT INTO log_events(time_ns, received_ns, category, priority, kind, project, object, data)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?`
		args := []any{e.Time.UnixNano(), received, e.Category, r.p, e.Kind, e.Project, e.Object, r.data}
		if reconcile {
			at := e.Time.Truncate(time.Millisecond)
			// A millisecond window is narrower than a category's entire history.
			// Keep the category-page index from turning each import into a full scan.
			query += ` WHERE NOT EXISTS (SELECT 1 FROM log_events INDEXED BY log_time WHERE time_ns>=? AND time_ns<? AND category=? AND kind=? AND project=? AND object=? AND data=?)`
			args = append(args, at.UnixNano(), at.Add(time.Millisecond).UnixNano(), e.Category, e.Kind, e.Project, e.Object, r.data)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if reconcile {
			// Only history imports reconcile; mark them so recent copies skip them.
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO log_imported(seq) VALUES (last_insert_rowid())`); err != nil {
					return err
				}
			}
		}
	}
	if key != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO log_checkpoints(key,data) VALUES (?,?)
			ON CONFLICT(key) DO UPDATE SET data=excluded.data`, key, position); err != nil {
			return err
		}
	}
	// 提交后不再每次 TRUNCATE checkpoint：实测它占接收副本耗时六成以上，把整机写锁拖到数百毫秒。
	// WAL 交给自动 checkpoint；只有大事务把 WAL 撑过额度的 1/16 时才截断，保证物理额度。
	if err := tx.Commit(); err != nil {
		return err
	}
	s.trimWAL(ctx)
	return nil
}

// trimWAL truncates an oversized WAL after a commit. The commit already
// succeeded, so a failed truncation is not a write failure; the next large
// commit or cleanup tries again, and prepare still counts the WAL's bytes.
func (s *Store) trimWAL(ctx context.Context) {
	if st, err := os.Stat(s.path + "-wal"); err == nil && st.Size() > s.budget/16 {
		_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
}

func (s *Store) liveBytes(ctx context.Context) (int64, error) {
	var pages, free, size int64
	for _, v := range []struct {
		query string
		to    *int64
	}{{"PRAGMA page_count", &pages}, {"PRAGMA freelist_count", &free}, {"PRAGMA page_size", &size}} {
		if err := s.db.QueryRowContext(ctx, v.query).Scan(v.to); err != nil {
			return 0, err
		}
	}
	total := (pages - free) * size
	for _, a := range s.archives {
		n, err := a.Size()
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// pruneBatch is how many journal records one cleanup transaction deletes at
// most. The background cleanup sizes each batch to the time left in its step
// (see pruneRate), starting from minPruneBatch.
const (
	pruneBatch    = 512
	minPruneBatch = 16
)

// errStepEnded stops a background cleanup step between batches.
var errStepEnded = errors.New("cleanup step ended")

// prune deletes batches until usage is at target. A non-zero stop ends it
// between batches: cancelling ctx mid-batch would roll that batch back, so a
// step shorter than one batch would never make progress.
//
// A batch cannot be interrupted, so with a stop the batch is sized to fit the
// time left: deleting a record rewrites its pages in the table and three
// indexes, about 6 KB of WAL each, and on LA-001's busy spinning disk a full
// 512-record batch took 10 s under the gate. The measured time per record of
// the previous batch (s.pruneRate) decides the next batch's size.
func (s *Store) prune(ctx context.Context, target int64, maxPriority int, stop time.Time, exhausted map[string]bool) error {
	if exhausted == nil {
		exhausted = map[string]bool{}
	}
	for {
		if !stop.IsZero() && time.Now().After(stop) {
			return errStepEnded
		}
		live, err := s.liveBytes(ctx)
		if err != nil || live <= target {
			return err
		}
		// 小批次删除，给 WAL 留足预算；每批与缺口摘要原子提交。
		var seq int64
		var p int
		err = s.db.QueryRowContext(ctx, `SELECT seq, priority FROM log_events WHERE priority<=? ORDER BY priority, seq LIMIT 1`, maxPriority).Scan(&seq, &p)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			p = maxPriority + 1
		}
		chosen := -1
		// At equal priority the journal's own records go first. Chart history
		// (metrics.db) shares the metrics priority with the journal's metrics
		// records; trimming it first emptied the charts on 裸金属 while
		// gigabytes of journal metrics records were never trimmed.
		for i, a := range s.archives {
			if !exhausted[a.Name] && a.Priority <= maxPriority && a.Priority < p {
				chosen, p = i, a.Priority
			}
		}
		if chosen >= 0 {
			a := s.archives[chosen]
			// An archive (metrics.db, recent.db, recordings, audit) serializes
			// its own writers; the journal gate only orders this store's
			// capacity accounting. One trim's delete, WAL checkpoint and
			// incremental vacuum take seconds on a busy disk (LA-001: 3 s for
			// the checkpoint alone), so the background cleanup runs it with the
			// gate released and returns, letting queued journal writes in
			// before the next step. A writer past the hard line still trims
			// under its gate hold, bounded by its own context.
			if !stop.IsZero() {
				<-s.gate
				changed, err := a.Trim(ctx)
				s.gate <- struct{}{}
				if err != nil {
					return err
				}
				if s.closed {
					return sql.ErrConnDone
				}
				if !changed {
					exhausted[a.Name] = true
					continue
				}
				if err := s.archiveTrimmed(ctx, a.Name); err != nil {
					return err
				}
				return errStepEnded
			}
			changed, err := a.Trim(ctx)
			if errors.Is(err, ErrArchiveBusy) {
				return err // background cleanup: release the gate, retry later
			}
			if err != nil {
				return err
			}
			if !changed {
				exhausted[a.Name] = true
			} else if err := s.archiveTrimmed(ctx, a.Name); err != nil {
				return err
			}
			continue
		}
		if seq == 0 {
			return ErrCapacity
		}
		// One batch of the oldest records at this priority (log_prune index), with
		// the gap envelope per category in the same transaction. Deleting one row
		// per transaction made a large cleanup take minutes under the write lock.
		batch := pruneBatch
		if !stop.IsZero() {
			batch = s.batchFor(time.Until(stop))
		}
		began := time.Now()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS prune_batch(seq INTEGER PRIMARY KEY, category TEXT NOT NULL)`)
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM prune_batch`)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO prune_batch SELECT seq, category FROM log_events WHERE priority=? ORDER BY seq LIMIT ?`, p, batch)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO log_pruned(category,first_seq,last_seq,count) SELECT category,min(seq),max(seq),count(*) FROM prune_batch GROUP BY category
				ON CONFLICT(category) DO UPDATE SET first_seq=min(first_seq,excluded.first_seq), last_seq=max(last_seq,excluded.last_seq), count=count+excluded.count`)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM log_events WHERE seq IN (SELECT seq FROM prune_batch)`)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		// No checkpoint per batch: the automatic one writes the WAL back.
		// A TRUNCATE after every 512 rows wrote each freed page twice and
		// made cleanup the largest disk writer on 裸金属 (iSCSI).
		if err := tx.Commit(); err != nil {
			return err
		}
		if !stop.IsZero() {
			// The background cleanup writes the batch back now, while it is
			// small and counted in pruneRate. Left to the automatic
			// checkpoint, the WAL grows to walPages and then one commit
			// writes all of it back under the gate: 2.8 s on LA-001's disk.
			// PASSIVE does not truncate, so freed pages are not written twice.
			_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
		}
		s.trimWAL(ctx)
		s.pruneRate.Store(int64(time.Since(began)) / int64(batch))
	}
}

// batchFor sizes a journal prune batch to take about half of left, from the
// time per record the last batch took; the step may still run over by one
// small batch. A cold store starts at minPruneBatch.
func (s *Store) batchFor(left time.Duration) int {
	rate := s.pruneRate.Load()
	if rate <= 0 {
		return minPruneBatch
	}
	return int(min(pruneBatch, max(minPruneBatch, int64(left/2)/rate)))
}

// archiveTrimmed counts one trimmed batch of an archive (State.Archives).
func (s *Store) archiveTrimmed(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO log_meta(key,value) VALUES (?, '1') ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1`, "archive_pruned:"+name)
	return err
}

func (s *Store) compact(ctx context.Context) error {
	return CompactHistory(ctx, s.db)
}

// CompactHistory incrementally reclaims a history-only SQLite database without
// creating a second full-size copy. Its owner must serialize writers.
// For the background cleanup (see BackgroundTrim) one call reclaims for at most
// compactStep and does not wait for readers to checkpoint; later calls reclaim
// the rest, so the journal lock it runs under is held for a bounded time.
func CompactHistory(ctx context.Context, d Conn) error {
	previous := int(^uint(0) >> 1)
	background := BackgroundTrim(ctx)
	checkpoint := func() error {
		if background {
			return checkpointNoWait(ctx, d)
		}
		_, err := d.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		return err
	}
	stop := time.Now().Add(compactStep)
	if end, ok := stepEnd(ctx); ok {
		stop = end
	}
	// The background cleanup always reclaims one round, so a step whose time
	// went to deleting still makes progress on the freed pages.
	for first := true; !background || first || time.Now().Before(stop); first = false {
		var free int
		if err := d.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
			return err
		}
		if free == 0 {
			break
		}
		if free >= previous {
			return fmt.Errorf("日志库增量空间回收未推进")
		}
		previous = free
		if _, err := d.ExecContext(ctx, `PRAGMA incremental_vacuum(128)`); err != nil {
			return err
		}
		if err := checkpoint(); err != nil {
			return err
		}
	}
	return checkpoint()
}

// checkpointNoWait truncates the WAL if no reader is in the way. A chart read
// on its own connection keeps a snapshot; a TRUNCATE checkpoint would wait out
// busy_timeout (seconds) for it while the background cleanup holds the journal
// lock. When readers are active the WAL is left for a later call to truncate.
func checkpointNoWait(ctx context.Context, d Conn) error {
	conn := d
	if db, ok := d.(*sql.DB); ok {
		c, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		conn = c
	}
	var timeout int
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	_, restore := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA busy_timeout=%d`, timeout))
	return errors.Join(err, restore)
}

// Conn is a database handle CompactHistory runs on: a *sql.DB, or a *sql.Conn
// the caller already holds.
type Conn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// compactStep bounds one CompactHistory call of the background cleanup. Inside
// a cleanup step, reclaiming shares that step's end instead.
const compactStep = 100 * time.Millisecond

func (s *Store) diskBytes() (int64, error) {
	size, err := FileBytes(s.path)
	if err != nil {
		return 0, err
	}
	for _, a := range s.archives {
		n, err := a.Size()
		if err != nil {
			return 0, err
		}
		size += n
	}
	return size, nil
}

// Query first waits (bounded by ctx) for records already queued by Report, so
// a caller sees its own earlier reports. Paged readers do not wait.
func (s *Store) Query(ctx context.Context, f Filter) ([]Event, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = s.Flush(wait)
	cancel()
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.gate }()
	return s.query(ctx, f)
}

func (s *Store) query(ctx context.Context, f Filter) ([]Event, error) {
	if f.After < 0 || f.Limit < 0 || f.Limit > 1000 || (!f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To)) {
		return nil, fmt.Errorf("无效日志查询范围")
	}
	if f.Limit == 0 {
		f.Limit = 100
	}
	// seq is the column cursors and bounds apply to: with the project index
	// it is log_projects' (equal to the record's), so the walk uses its key order.
	from, seq := "log_events e", "seq"
	if f.Project != "" {
		indexed, err := s.projectsIndexed(ctx)
		if err != nil {
			return nil, err
		}
		if indexed {
			// Walk the project's records in seq order on log_projects instead
			// of every record of the window (see log_projects).
			from, seq = "log_projects p CROSS JOIN log_events e ON e.seq=p.seq", "p.seq"
		}
	}
	where, args := []string{seq + " > ?"}, []any{f.After}
	order := seq
	if f.NewestFirst {
		order = seq + " DESC"
		where, args = []string{"1=1"}, nil
		if f.After > 0 {
			where, args = []string{seq + " < ?"}, []any{f.After}
		}
	}
	if seq != "seq" {
		where, args = append(where, "p.project=?"), append(args, f.Project)
		if f.Category != "" {
			where, args = append(where, "p.category=?"), append(args, f.Category)
		}
	}
	for _, v := range []struct{ col, value string }{{"category", f.Category}, {"project", f.Project}, {"object", f.Object}} {
		if v.value != "" {
			where, args = append(where, "e."+v.col+"=?"), append(args, v.value)
		}
	}
	if !f.From.IsZero() {
		where, args = append(where, "e.time_ns>=?"), append(args, f.From.UnixNano())
	}
	if !f.To.IsZero() {
		where, args = append(where, "e.time_ns<?"), append(args, f.To.UnixNano())
	}
	if f.Search != "" {
		where = append(where, "instr(lower(e.kind || ' ' || e.project || ' ' || e.object || ' ' || CAST(e.data AS TEXT)),lower(?))>0")
		args = append(args, f.Search)
		if gapSearch(f) {
			where = append(where, seq+" IN (SELECT seq FROM log_gaps)")
		}
	}
	if f.KindPrefix != "" {
		where = append(where, "substr(e.kind,1,length(?))=?")
		args = append(args, f.KindPrefix, f.KindPrefix)
	}
	if f.Live {
		where = append(where, seq+" NOT IN (SELECT seq FROM log_imported)")
	}
	if f.through > 0 {
		where, args = append(where, seq+" <= ?"), append(args, f.through)
	}
	lo, hi, empty, err := s.timeSeqs(ctx, f)
	if err != nil || empty {
		return []Event{}, err
	}
	if lo > 0 {
		where, args = append(where, seq+" >= ?"), append(args, lo)
	}
	if hi > 0 {
		where, args = append(where, seq+" <= ?"), append(args, hi)
	}
	args = append(args, f.Limit)
	rows, err := s.db.QueryContext(ctx, `SELECT e.seq,e.time_ns,e.received_ns,e.category,e.kind,e.project,e.object,e.data FROM `+from+` WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		e := Event{Source: s.source}
		var ts, received int64
		var data []byte
		if err := rows.Scan(&e.Seq, &ts, &received, &e.Category, &e.Kind, &e.Project, &e.Object, &data); err != nil {
			return nil, err
		}
		e.Time, e.Received, e.Data = time.Unix(0, ts).UTC(), time.Unix(0, received).UTC(), json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

// timeSkip is how many records outside a query's time window the query may
// walk past before timeSeqs bounds it on the time index instead.
const timeSkip = 10000

// timeSeqs bounds a time-filtered query to the sequence numbers that can hold
// records in its window, found on the time index: lo is the first record at or
// after From, hi the last one before To (0 when not needed). Event times are
// not ordered by seq, so the query still filters by time. Without the bounds a
// window far from the newest records, or one where nothing matches, read every
// record of the category under the gate: 13 to 34 s on a 3 GB store with a cold
// cache. A bound is only looked up when more than timeSkip records lie outside
// that side of the window, so a recent window costs one short index probe;
// finding a bound walks the time index on that side (under a second there).
func (s *Store) timeSeqs(ctx context.Context, f Filter) (lo, hi int64, empty bool, err error) {
	if f.Search != "" && gapSearch(f) {
		return 0, 0, false, nil // log_gaps already narrows it to a few records
	}
	bound := func(outside, inside, edge string, at time.Time) (int64, bool, error) {
		var n int64
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM log_events INDEXED BY log_time WHERE `+outside+` LIMIT ?)`, at.UnixNano(), timeSkip).Scan(&n); err != nil || n < timeSkip {
			return 0, false, err
		}
		var seq sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT `+edge+`(seq) FROM log_events INDEXED BY log_time WHERE `+inside, at.UnixNano()).Scan(&seq); err != nil {
			return 0, false, err
		}
		return seq.Int64, !seq.Valid, nil
	}
	// A cursor already on the side a bound would cut (a later page, or a caller
	// that started at FirstSeqSince) makes that bound redundant: skip the lookup.
	if !f.From.IsZero() && (f.NewestFirst || f.After == 0) {
		if lo, empty, err = bound("time_ns<?", "time_ns>=?", "min", f.From); err != nil || empty {
			return 0, 0, empty, err
		}
	}
	if !f.To.IsZero() && (!f.NewestFirst || f.After == 0) {
		if hi, empty, err = bound("time_ns>=?", "time_ns<?", "max", f.To); err != nil || empty {
			return 0, 0, empty, err
		}
	}
	return lo, hi, false, nil
}

// FirstSeqSince returns a cursor just below the oldest record whose event time
// is at or after since, found on the time index. A reader of a short recent
// window can start there instead of walking its category from the beginning;
// event times are not ordered by seq, so the reader still filters by time.
func (s *Store) FirstSeqSince(ctx context.Context, since time.Time) (int64, error) {
	if err := s.lock(ctx); err != nil {
		return 0, err
	}
	defer func() { <-s.gate }()
	var seq int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce((SELECT min(seq) FROM log_events INDEXED BY log_time WHERE time_ns>=?)-1,
 (SELECT seq FROM sqlite_sequence WHERE name='log_events'), 0)`, since.UnixNano()).Scan(&seq)
	return seq, err
}

func (s *Store) State(ctx context.Context) (State, error) {
	if err := s.lock(ctx); err != nil {
		return State{}, err
	}
	defer func() { <-s.gate }()
	return s.state(ctx)
}

func (s *Store) state(ctx context.Context) (State, error) {
	st := State{Source: s.source, BudgetBytes: s.budget, WriteErrors: s.errors.Load(), Failures: s.WriteFailures(), Pruned: []Pruned{}}
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='log_events'),0)`).Scan(&st.Last); err != nil {
		return st, err
	}
	var err error
	if st.DiskBytes, err = s.diskBytes(); err != nil {
		return st, err
	}
	for _, a := range s.archives {
		n, err := a.Size()
		if err != nil {
			return st, err
		}
		u := ArchiveUsage{Name: a.Name, DiskBytes: n}
		if err := s.db.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM log_meta WHERE key=?`, "archive_pruned:"+a.Name).Scan(&u.PrunedBatches); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return st, err
		}
		st.Archives = append(st.Archives, u)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT category,first_seq,last_seq,count FROM log_pruned ORDER BY category`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var p Pruned
		if err := rows.Scan(&p.Category, &p.First, &p.Last, &p.Count); err != nil {
			return st, err
		}
		st.Pruned = append(st.Pruned, p)
	}
	return st, rows.Err()
}

func (s *Store) lock(ctx context.Context) error {
	select {
	case s.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.gate
			return fmt.Errorf("%w: %w", ErrBusy, err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrBusy, ctx.Err())
	}
}

// Directory is the machine-local history directory, outside role snapshots.
func (s *Store) Directory() string { return filepath.Dir(s.path) }

// OpenLocal 只打开本机的配置和日志库；面板的角色变化不应重建它。
func OpenLocal(ctx context.Context, dir string) (*Store, Config, error) {
	c, err := LoadConfig(dir)
	if err != nil {
		return nil, c, err
	}
	s, err := open(ctx, filepath.Join(dir, "logs.db"), int64(c.CapacityGiB*float64(GiB)), true, c.autoCapacity)
	if err == nil {
		c.CapacityGiB = float64(s.budget) / float64(GiB)
		go s.watchSpace(ctx)
	}
	return s, c, err
}

// cleanupStep is how long the background cleanup keeps starting new batches
// before it releases the journal gate to queued writers; reclaiming the freed
// pages then gets compactStep. A batch already started runs to completion, so
// one step can exceed this by one batch. Together they stay well under the
// 500 ms deadline of position-keeping writes (container output, Docker
// events, alert state), which queue behind one step: v0.37.4 held the gate
// for a second or more and these writes timed out in bulk on 裸金属.
const cleanupStep = 150 * time.Millisecond

// reclaimPercent is the share of the limit the files may reach before the
// background cleanup gives free pages back to the disk. Cleanup starts at 90%
// of the limit in use and stops at 80%, so the files normally settle near 90%
// with the difference as free pages that new records fill again.
const reclaimPercent = 95

// kickCleanup wakes the background cleanup. The caller holds the gate.
func (s *Store) kickCleanup() {
	s.cleanupOnce.Do(func() { go s.cleanupLoop() })
	select {
	case s.cleanup <- struct{}{}:
	default:
	}
}

// cleanupLoop reclaims space down to 80% of the limit in short steps under
// the gate. prepare only frees what one write needs; without this, a store
// sitting at its line would make every write pay for cleanup.
func (s *Store) cleanupLoop() {
	for range s.cleanup {
		// Archives with nothing left to trim this round; a step ends after
		// each archive trim, so the round remembers them across steps.
		exhausted := map[string]bool{}
		for {
			done, err := s.cleanupOnceStep(exhausted)
			if errors.Is(err, ErrArchiveBusy) {
				time.Sleep(cleanupStep)
				continue
			}
			if done || err != nil {
				break
			}
			// The gate is a channel, not a fair lock: without a pause this
			// loop could take it again before the writers queued behind the
			// step, and a long round would starve them (LA-001: alert and
			// position writes stalled for the whole 20-minute round).
			time.Sleep(cleanupPause)
		}
	}
}

// cleanupPause is how long the background cleanup leaves the gate to queued
// writers between steps. Writers then wait at most one step.
const cleanupPause = 20 * time.Millisecond

func (s *Store) cleanupOnceStep(exhausted map[string]bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // only for a stuck disk
	defer cancel()
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	if s.closed {
		return true, nil
	}
	live, err := s.liveBytes(ctx)
	if err != nil {
		return true, err
	}
	start := time.Now()
	// Freed pages stay in the file for new records to reuse; they are given
	// back to the disk only while the files are near the hard limit. Giving
	// them back after every cleanup made the file shrink and grow again each
	// cycle and rewrote every moved page (about 0.5 GB per cycle on 裸金属).
	reclaim := func() (bool, error) {
		physical, err := s.diskBytes()
		if err != nil || physical <= s.dbLimit*reclaimPercent/100 {
			return false, err
		}
		var free int
		if err := s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free == 0 {
			return false, err
		}
		return true, s.compact(context.WithValue(ctx, backgroundTrim{}, time.Now().Add(compactStep)))
	}
	if live <= s.dbLimit*8/10 {
		more, err := reclaim()
		return !more || err != nil, err
	}
	err = s.prune(context.WithValue(ctx, backgroundTrim{}, start.Add(cleanupStep)), s.dbLimit*8/10, 3, start.Add(cleanupStep), exhausted)
	if err == nil || errors.Is(err, errStepEnded) || errors.Is(err, ErrArchiveBusy) {
		if _, err := reclaim(); err != nil {
			return true, err
		}
	}
	if err == nil {
		return false, nil // under the line now; the next step reclaims if still needed
	}
	if errors.Is(err, errStepEnded) {
		return false, nil // continue after queued writers
	}
	if errors.Is(err, ErrArchiveBusy) {
		return false, err // cleanupLoop waits a step, without the gate
	}
	return true, err
}
