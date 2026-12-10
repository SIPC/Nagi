package metrics

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/logstore"
)

// fillHistory writes series × points of table every step seconds ending at end.
func fillHistory(t *testing.T, history *sql.DB, table string, series, points int, end time.Time, step int64) {
	t.Helper()
	first := end.Unix() - int64(points-1)*step
	if _, err := history.Exec(`WITH RECURSIVE s(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM s WHERE i<?),
		p(j) AS (VALUES(0) UNION ALL SELECT j+1 FROM p WHERE j<?)
		INSERT OR REPLACE INTO `+table+` SELECT printf('c:p/c%03d:cpu',i), ?+j*?, i FROM s CROSS JOIN p`, series-1, points-1, first, step); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func span(t *testing.T, history *sql.DB, table string) (oldest, newest int64, n int64) {
	t.Helper()
	var o, w sql.NullInt64
	if err := history.QueryRow(`SELECT min(ts), max(ts), count(*) FROM `+table).Scan(&o, &w, &n); err != nil {
		t.Fatal(err)
	}
	return o.Int64, w.Int64, n
}

// openBudgeted opens a separated history; fill writes points before the
// budget opens, and budget(size of the history file) sizes the budget.
func openBudgeted(t *testing.T, fill func(*sql.DB), budget func(history int64) int64) (*Collector, *sql.DB, *logstore.Store, string) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	legacy, err := db.OpenMigrated(ctx, filepath.Join(dir, "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	path := filepath.Join(dir, "metrics.db")
	history, err := OpenHistory(ctx, path, legacy, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { history.Close() })
	if fill != nil {
		fill(history)
	}
	size, err := logstore.FileBytes(path)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := logstore.Open(ctx, filepath.Join(dir, "logs.db"), budget(size))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })
	c := New(history, nil, "", nil)
	t.Cleanup(c.CloseReader)
	if err := c.UseBudget(ctx, journal, path, true); err != nil {
		t.Fatal(err)
	}
	return c, history, journal, path
}

func expireAll(t *testing.T, c *Collector, now time.Time) int {
	t.Helper()
	steps := 0
	for {
		more, err := c.expire(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			return steps
		}
		steps++
	}
}

// Under the shared budget raw points are kept 24 hours and 5-minute points 30
// days, at the exact boundaries, as before the budget took over expiry.
func TestBudgetedHistoryExpiresRawAfter24HoursAndM5After30Days(t *testing.T) {
	c, history, _, _ := openBudgeted(t, nil, func(int64) int64 { return 64 << 20 })
	now := time.Unix(1_765_000_000, 0)
	// Raw: 48 hours every 10 s for 3 series. 5-minute: 40 days for 3 series.
	fillHistory(t, history, "metrics_raw", 3, 48*360, now, 10)
	fillHistory(t, history, "metrics_m5", 3, 40*288, now, 300)
	steps := expireAll(t, c, now)
	rawOld, rawNew, rawN := span(t, history, "metrics_raw")
	m5Old, m5New, m5N := span(t, history, "metrics_m5")
	t.Logf("steps=%d raw %d points from %v, 5-minute %d points from %v", steps, rawN, now.Sub(time.Unix(rawOld, 0)), m5N, now.Sub(time.Unix(m5Old, 0)))
	if rawOld != now.Add(-keepRaw).Unix() || rawNew != now.Unix() || rawN != 3*(24*360+1) {
		t.Fatalf("raw kept %v..%v (%d points), want exactly the last 24 hours", time.Unix(rawOld, 0), time.Unix(rawNew, 0), rawN)
	}
	if m5Old != now.Add(-keepM5).Unix() || m5New != now.Unix() || m5N != 3*(30*288+1) {
		t.Fatalf("5-minute kept %v..%v (%d points), want exactly the last 30 days", time.Unix(m5Old, 0), time.Unix(m5New, 0), m5N)
	}
	if more, err := c.expire(t.Context(), now); more || err != nil {
		t.Fatalf("expiry not idempotent: %v %v", more, err)
	}
}

// Capacity trimming takes downsampled raw points older than an hour before any
// 5-minute point, even when 5-minute points are older; before, the oldest point
// of either table went first.
func TestCapacityTrimTakesRawBeforeM5(t *testing.T) {
	c, history, _, path := openBudgeted(t, nil, func(int64) int64 { return 64 << 20 })
	now := time.Now().Truncate(bucket)
	fillHistory(t, history, "metrics_m5", 10, 20*288, now.Add(-bucket), 300)
	fillHistory(t, history, "metrics_raw", 10, 6*360, now, 10)
	m5Before, _, m5N := span(t, history, "metrics_m5")
	rawBefore, _, rawN := span(t, history, "metrics_raw")
	floor := time.Now().Add(-rawFloor).Unix()
	// A writer past the hard line deletes trimBatch (2048) oldest points per call.
	calls := 0
	for {
		rawOld, _, _ := span(t, history, "metrics_raw")
		_, _, m5Was := span(t, history, "metrics_m5")
		if rawOld >= floor {
			break
		}
		if _, err := c.trimOldest(t.Context(), path); err != nil {
			t.Fatal(err)
		}
		calls++
		if _, _, m5Now := span(t, history, "metrics_m5"); m5Now != m5Was {
			t.Fatalf("call %d trimmed 5-minute points (%d → %d) while raw points from %v remained", calls, m5Was, m5Now, now.Sub(time.Unix(rawOld, 0)))
		}
	}
	rawAfter, _, rawN2 := span(t, history, "metrics_raw")
	m5After, _, m5N2 := span(t, history, "metrics_m5")
	t.Logf("%d calls: raw %d → %d points, oldest %v → %v ago; 5-minute %d → %d, oldest %v ago", calls, rawN, rawN2,
		now.Sub(time.Unix(rawBefore, 0)), now.Sub(time.Unix(rawAfter, 0)), m5N, m5N2, now.Sub(time.Unix(m5After, 0)))
	// 5 hours × 10 series = 18,000 raw points past the floor: 9 calls of 2048,
	// the last reaching at most one batch into the final hour.
	if calls != 9 || m5After != m5Before || m5N2 != m5N || rawN2 != rawN-9*2048 {
		t.Fatalf("raw-first trim: %d calls, raw %d points left, 5-minute %d → %d", calls, rawN2, m5N, m5N2)
	}
	// Raw history down to the last hour: then the oldest point of either table
	// goes, here the 20-day-old 5-minute points, and the last hour of raw stays.
	if _, err := c.trimOldest(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	m5Final, _, m5N3 := span(t, history, "metrics_m5")
	_, _, rawN3 := span(t, history, "metrics_raw")
	if m5Final <= m5Before || m5N3 != m5N-2048 || rawN3 != rawN2 {
		t.Fatalf("at the raw floor: 5-minute %d → %d (oldest %v ago), raw %d → %d", m5N2, m5N3, now.Sub(time.Unix(m5Final, 0)), rawN2, rawN3)
	}
}

// An upgraded v0.37.6/v0.37.7 node holds days of raw points under a full
// budget (WRT-Pro: 5.3 GB, 3.4 days). The backlog goes in short steps; journal
// writes keeping a source position (500 ms deadline) and sample writes go on
// meanwhile, and the file shrinks.
func TestExpiryBacklogDoesNotBlockWrites(t *testing.T) {
	ctx := t.Context()
	now := time.Now().Truncate(Interval)
	// 50 series × 2 days every 10 s = 864k points, three quarters of the
	// write limit (budget*4/5), as on a node whose history filled the quota.
	c, history, journal, path := openBudgeted(t, func(h *sql.DB) {
		fillHistory(t, h, "metrics_raw", 50, 2*8640, now, 10)
	}, func(size int64) int64 { return size * 4 / 3 * 5 / 4 })
	before, err := logstore.FileBytes(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _, pointsBefore := span(t, history, "metrics_raw")
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	began := time.Now()
	go func() {
		defer close(done)
		for {
			more, err := c.expire(run, now)
			if err != nil || !more {
				return
			}
			select {
			case <-run.Done():
				return
			case <-time.After(expirePause):
			}
		}
	}()
	var slowJournal, slowSample time.Duration
	writes := 0
	for finished := false; !finished; {
		select {
		case <-done:
			finished = true
		default:
		}
		wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		t0 := time.Now()
		err := journal.RecordCheckpoint(wctx, logstore.Event{Category: logstore.Container, Kind: "container.output", Data: fmt.Sprint(writes)}, "docker.logs/c", writes)
		cancel()
		if err != nil {
			stop()
			<-done
			t.Fatalf("position write %d during expiry failed after %v: %v", writes, time.Since(t0), err)
		}
		slowJournal = max(slowJournal, time.Since(t0))
		t0 = time.Now()
		if err := c.storeBatch(ctx, []sample{{now.Add(time.Duration(writes) * time.Millisecond), map[string]float64{"node:cpu": 1}}}); err != nil {
			stop()
			<-done
			t.Fatalf("sample write %d during expiry: %v", writes, err)
		}
		slowSample = max(slowSample, time.Since(t0))
		writes++
		time.Sleep(50 * time.Millisecond)
		if time.Since(began) > 5*time.Minute {
			stop()
			<-done
			t.Fatal("backlog not expired in 5 minutes")
		}
	}
	stop()
	took := time.Since(began)
	oldest, _, pointsAfter := span(t, history, "metrics_raw")
	after, err := logstore.FileBytes(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("backlog %d → %d points, file %.1f → %.1f MiB in %v (%.0f points/s); %d writes, slowest journal %v, slowest sample %v",
		pointsBefore, pointsAfter, float64(before)/(1<<20), float64(after)/(1<<20), took.Round(time.Millisecond),
		float64(pointsBefore-pointsAfter)/took.Seconds(), writes, slowJournal, slowSample)
	if oldest < now.Add(-keepRaw).Unix() {
		t.Fatalf("raw points older than 24 hours left: %v", time.Unix(oldest, 0))
	}
	if after > before*6/10 {
		t.Fatalf("file did not shrink with half of the points gone: %d → %d", before, after)
	}
	if slowJournal > 300*time.Millisecond || slowSample > 300*time.Millisecond {
		t.Fatalf("writes waited too long behind expiry: journal %v, sample %v", slowJournal, slowSample)
	}
}

// After a rollback the older version keeps writing without expiry; upgraded
// again, expiry takes what it left. The cross-version run with the v0.37.6 and
// v0.37.7 binaries is in the release notes of this change.
func TestExpiryAfterRollbackTakesOlderVersionsBacklog(t *testing.T) {
	c, history, _, _ := openBudgeted(t, nil, func(int64) int64 { return 64 << 20 })
	now := time.Unix(1_765_000_000, 0)
	fillHistory(t, history, "metrics_raw", 2, 3*8640, now, 10)
	fillHistory(t, history, "metrics_m5", 2, 40*288, now, 300)
	expireAll(t, c, now)
	later := now.Add(48 * time.Hour)
	fillHistory(t, history, "metrics_raw", 2, 2*8640, later, 10)
	fillHistory(t, history, "metrics_m5", 2, 2*288, later, 300)
	expireAll(t, c, later)
	rawOld, _, rawN := span(t, history, "metrics_raw")
	m5Old, _, m5N := span(t, history, "metrics_m5")
	if rawOld != later.Add(-keepRaw).Unix() || rawN != 2*(8640+1) || m5Old != later.Add(-keepM5).Unix() || m5N != 2*(30*288+1) {
		t.Fatalf("after rollback and upgrade: raw from %v (%d), 5-minute from %v (%d)", later.Sub(time.Unix(rawOld, 0)), rawN, later.Sub(time.Unix(m5Old, 0)), m5N)
	}
}
