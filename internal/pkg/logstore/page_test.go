package logstore_test

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/logstore"
)

func TestByteBoundedPagesDoNotSkipRecords(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "logs.db"), 8<<20)
	for range 28 {
		record(t, s, logstore.Event{Category: logstore.Access, Kind: "request", Data: map[string]any{"message": strings.Repeat("x", 48<<10)}})
	}
	first, err := s.ReadPage(t.Context(), logstore.Filter{Limit: 1000})
	if err != nil || !first.More || first.Next == 0 || first.Next >= 28 || first.State.Last != 28 {
		t.Fatalf("首屏没有按字节分页: %+v %v", first, err)
	}
	second, err := s.ReadPage(t.Context(), logstore.Filter{After: first.Next, Limit: 1000})
	if err != nil || second.More || second.Next != 28 || len(first.Events)+len(second.Events) != 28 {
		t.Fatalf("分页漏读: first=%d second=%d next=%d more=%v err=%v", len(first.Events), len(second.Events), second.Next, second.More, err)
	}
	all := append(first.Events, second.Events...)
	for i, e := range all {
		if e.Seq != int64(i+1) {
			t.Fatalf("序号不连续: %d %d", i, e.Seq)
		}
	}
	empty, err := s.ReadPage(t.Context(), logstore.Filter{Category: logstore.Metrics})
	if err != nil || len(empty.Events) != 0 || empty.Next != 28 {
		t.Fatalf("筛选空屏没有返回可安全追上的位置: %+v %v", empty, err)
	}
	if _, err := s.ReadPage(t.Context(), logstore.Filter{After: 29}); err == nil {
		t.Fatal("超过来源末尾的游标被当成没有日志")
	}
	first, err = s.ReadPage(t.Context(), logstore.Filter{NewestFirst: true, Limit: 1000})
	if err != nil || !first.More {
		t.Fatalf("倒序首屏没有按字节分页: %+v %v", first, err)
	}
	// A new arrival between pages must neither repeat nor shift older entries.
	record(t, s, logstore.Event{Category: logstore.Access, Kind: "new arrival", Data: "later"})
	second, err = s.ReadPage(t.Context(), logstore.Filter{NewestFirst: true, After: first.Next, Limit: 1000})
	if err != nil || second.More || len(first.Events)+len(second.Events) != 28 {
		t.Fatalf("倒序分页漏读: first=%d second=%d err=%v", len(first.Events), len(second.Events), err)
	}
	for i, e := range append(first.Events, second.Events...) {
		if e.Seq != int64(28-i) {
			t.Fatalf("倒序序号不连续: %d %d", i, e.Seq)
		}
	}
}

// A Live page skips imported history in bounded scans and never skips a live
// record: callers resume at Next until they reach the live tail.
func TestLivePagesSkipLargeImportedHistoryInBoundedSteps(t *testing.T) {
	ctx := t.Context()
	t.Cleanup(logstore.SetLiveScan(1000))
	s := openStore(t, filepath.Join(t.TempDir(), "logs.db"), 32<<20)
	record(t, s, logstore.Event{Category: logstore.Audit, Kind: "live.before"})
	const imported = 2500 // more than two scan bounds
	for i := 0; i < imported; i += 500 {
		var batch []logstore.Event
		for j := i; j < i+500; j++ {
			batch = append(batch, logstore.Event{Time: time.Unix(1700000000+int64(j), 0), Category: logstore.Audit, Kind: "node.Imported", Data: j})
		}
		if err := s.ImportBatch(ctx, batch, "legacy", i+500); err != nil {
			t.Fatal(err)
		}
	}
	record(t, s, logstore.Event{Category: logstore.Audit, Kind: "live.after"})
	var kinds []string
	after, pages := int64(0), 0
	for {
		p, err := s.ReadPage(ctx, logstore.Filter{Category: logstore.Audit, After: after, Limit: 128, Live: true})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, e := range p.Events {
			kinds = append(kinds, e.Kind)
		}
		if p.Next <= after || pages > 10 {
			t.Fatalf("live pages did not advance: next=%d after=%d pages=%d", p.Next, after, pages)
		}
		after = p.Next
		if !p.More {
			if after != p.State.Last {
				t.Fatalf("last page stopped short of the tail: %d < %d", after, p.State.Last)
			}
			break
		}
	}
	if got := strings.Join(kinds, ","); got != "live.before,live.after" || pages < 3 {
		t.Fatalf("live pages: %s in %d pages", got, pages)
	}
	// The log page itself still shows imported history.
	all, err := s.ReadPage(ctx, logstore.Filter{Category: logstore.Audit, Limit: 10})
	if err != nil || len(all.Events) != 10 || all.Events[1].Kind != "node.Imported" {
		t.Fatalf("ordinary read lost imported history: %+v %v", all.Events, err)
	}
}

func TestLogSearchFiltersBeforePaginationIncludingCopies(t *testing.T) {
	s := openStore(t, filepath.Join(t.TempDir(), "logs.db"), 32<<20)
	c, err := s.OpenCopies(t.Context(), logstore.Config{RecentCapacityMiB: 16, RecentHours: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for i, e := range []logstore.Event{
		{Category: logstore.Runtime, Kind: "program", Project: "p1", Data: "disk 20%"},
		{Category: logstore.Runtime, Kind: "host.journal", Project: "p2", Data: "disk 20%"},
		{Category: logstore.Runtime, Kind: "host.journal", Project: "p1", Data: "disk 200"},
		{Category: logstore.Runtime, Kind: "host.journal", Project: "p1", Data: "DISK 20%"},
		{Category: logstore.Runtime, Kind: "host.journal", Project: "p1", Data: "disk 20% second"},
	} {
		e.Time = time.Now()
		record(t, s, e)
		e.Seq = int64(i + 1)
		if _, err := c.Receive(t.Context(), "n", logstore.CopyBatch{Source: "remote", Category: logstore.Runtime, After: int64(i), Through: int64(i + 1), Events: []logstore.Event{e}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, copy := range []bool{false, true} {
		for _, newest := range []bool{false, true} {
			f := logstore.Filter{NewestFirst: newest, Category: logstore.Runtime, Project: "p1", Search: "disk 20%", KindPrefix: "host.", Limit: 1}
			wantSeqs := []int64{4, 5}
			if newest {
				wantSeqs = []int64{5, 4}
			}
			for _, want := range wantSeqs {
				var p logstore.Page
				if copy {
					p, _, err = c.Read(t.Context(), "n", "remote", f)
				} else {
					p, err = s.ReadPage(t.Context(), f)
				}
				if err != nil || len(p.Events) != 1 || p.Events[0].Seq != want {
					t.Fatalf("copy=%v want=%d got=%+v err=%v", copy, want, p, err)
				}
				f.After = p.Next
			}
		}
	}
}

// The logs page keeps one gap-evidence search per category mounted. Its matches
// are sparse, so evaluating the search on every record of the category reads
// that category's whole history: seconds on a large store with a cold page
// cache, all of it under the journal gate.
func TestGapEvidenceSearchDoesNotReadWholeCategory(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "logs.db")
	s := openStore(t, path, 256<<20)
	const marker = `"history_complete":false`
	gap := func(category, kind, object string, data any) {
		record(t, s, logstore.Event{Category: category, Kind: "gap." + kind, Object: object, Data: data})
	}
	fill := func(n int) {
		for range n / 100 {
			batch := make([]logstore.Event, 100)
			for i := range batch {
				batch[i] = logstore.Event{Category: logstore.Runtime, Kind: "program", Data: map[string]any{"msg": strings.Repeat("program output ", 256), "history_complete": true}}
			}
			s.ReportBatch(batch)
			if err := s.Flush(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	gap(logstore.Runtime, "first", "", map[string]any{"history_complete": false})
	fill(500)
	gap(logstore.Runtime, "mixed-case", "", json.RawMessage(`{"History_Complete":false}`))
	fill(500)
	gap(logstore.Access, "access", "", map[string]any{"history_complete": false})
	gap(logstore.Runtime, "expired", "expire-me", map[string]any{"history_complete": false})
	gap(logstore.System, "logstore", "", map[string]any{"history_complete": false})

	seqs := func(events []logstore.Event) []int64 {
		out := []int64{}
		for _, e := range events {
			out = append(out, e.Seq)
		}
		return out
	}
	// Ground truth without a text search: every gap.* record carries the marker.
	truth := func(category string) []int64 {
		return seqs(query(t, s, logstore.Filter{Category: category, KindPrefix: "gap.", Limit: 1000}))
	}
	read := func(f logstore.Filter) []int64 {
		t.Helper()
		p, err := s.ReadPage(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return seqs(p.Events)
	}
	check := func(stage string) {
		t.Helper()
		for _, category := range []string{logstore.Runtime, logstore.System, logstore.Access, ""} {
			want := truth(category)
			if len(want) == 0 {
				t.Fatalf("%s: fixture has no %q gaps", stage, category)
			}
			for _, search := range []string{marker, `"HISTORY_COMPLETE":FALSE`} {
				if got := read(logstore.Filter{Category: category, Search: search, Limit: 10}); !slices.Equal(got, want) {
					t.Fatalf("%s: %q search %q got %v want %v", stage, category, search, got, want)
				}
			}
			if got := read(logstore.Filter{Category: category, Search: marker, NewestFirst: true, Limit: 10}); !slices.Equal(got, reversed(want)) {
				t.Fatalf("%s: %q newest-first got %v want reversed %v", stage, category, got, want)
			}
			var walked []int64
			for f := (logstore.Filter{Category: category, Search: marker, Limit: 1}); ; {
				p, err := s.ReadPage(ctx, f)
				if err != nil {
					t.Fatal(err)
				}
				walked = append(walked, seqs(p.Events)...)
				if !p.More {
					break
				}
				f.After = p.Next
			}
			if !slices.Equal(walked, want) {
				t.Fatalf("%s: %q cursor pages got %v want %v", stage, category, walked, want)
			}
		}
		if got := read(logstore.Filter{Category: logstore.Runtime, Search: marker + " reason", Limit: 10}); len(got) != 0 {
			t.Fatalf("%s: search text beyond the marker was not applied: %v", stage, got)
		}
	}
	check("fresh")
	if err := s.ExpireObject(ctx, logstore.Runtime, "expire-me", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check("after expiring a gap record")

	// History written by a binary that did not maintain gap evidence.
	s.Close()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.ExecContext(ctx, `DROP TRIGGER IF EXISTS log_gaps_insert; DROP TRIGGER IF EXISTS log_gaps_delete; DROP TABLE IF EXISTS log_gaps;
		INSERT INTO log_events(time_ns,received_ns,category,priority,kind,project,object,data) VALUES (1,1,'runtime',0,'gap.legacy','','','{"history_complete":false}')`)
	if err := errors.Join(err, d.Close()); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path, 256<<20)
	check("history from an older binary")

	fastest := func(search string) time.Duration {
		best := time.Hour
		for range 3 {
			began := time.Now()
			read(logstore.Filter{Category: logstore.Runtime, Search: search, Limit: 10})
			best = min(best, time.Since(began))
		}
		return best
	}
	scan, gaps := fastest("text that no record contains"), fastest(marker)
	t.Logf("full category search %v, gap evidence search %v", scan, gaps)
	if gaps*5 > scan {
		t.Fatalf("gap evidence search reads the whole category: %v vs full search %v", gaps, scan)
	}
}

func reversed(s []int64) []int64 {
	out := slices.Clone(s)
	slices.Reverse(out)
	return out
}

// A time window reads exactly the records whose event time is in it, in both
// directions and across pages, even when event times are out of sequence
// order (imported history, skewed remote clocks) and the window lies far from
// either end of a long history.
func TestTimeWindowPagesMatchEveryRecordInWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	s := openStore(t, path, 64<<20)
	s.Close()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// 60000 records: seq i has event time second i, except every 97th record,
	// which is 30000 s late (it arrived late), and every 89th, 30000 s early.
	_, err = d.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 60000)
		INSERT INTO log_events(time_ns,received_ns,category,priority,kind,project,object,data)
		SELECT (CASE WHEN i%97=0 THEN i-30000 WHEN i%89=0 THEN i+30000 ELSE i END)*1000000000, i*1000000000,
		CASE WHEN i%3=0 THEN 'runtime' ELSE 'task' END, 0, 'k', '', '', '{}' FROM n`)
	if err = errors.Join(err, d.Close()); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path, 64<<20)
	sec := func(n int64) time.Time { return time.Unix(n, 0) }
	eventTime := func(i int64) int64 {
		switch {
		case i%97 == 0:
			return i - 30000
		case i%89 == 0:
			return i + 30000
		}
		return i
	}
	for _, c := range []struct {
		name     string
		from, to int64 // 0 means unset
		category string
	}{
		{"middle", 25000, 26000, ""},
		{"middle runtime", 25000, 26000, logstore.Runtime},
		{"to only", 0, 15000, ""},
		{"from only", 45000, 0, ""},
		{"from only runtime", 45000, 0, logstore.Runtime},
		{"nothing in window", 70000, 80000, ""},
		{"only late records", -29000, -28000, ""},
	} {
		var want []int64
		for i := int64(1); i <= 60000; i++ {
			at := eventTime(i)
			if (c.from == 0 || at >= c.from) && (c.to == 0 || at < c.to) && (c.category == "" || (i%3 == 0) == (c.category == logstore.Runtime)) {
				want = append(want, i)
			}
		}
		for _, newest := range []bool{false, true} {
			f := logstore.Filter{Category: c.category, NewestFirst: newest, Limit: 1000}
			if c.from != 0 {
				f.From = sec(c.from)
			}
			if c.to != 0 {
				f.To = sec(c.to)
			}
			var got []int64
			for pages := 0; ; pages++ {
				p, err := s.ReadPage(t.Context(), f)
				if err != nil || pages > 100 {
					t.Fatalf("%s: %v after %d pages", c.name, err, pages)
				}
				for _, e := range p.Events {
					got = append(got, e.Seq)
				}
				if !p.More {
					break
				}
				f.After = p.Next
			}
			if newest {
				slices.Reverse(got)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%s newest=%v: got %d records, want %d", c.name, newest, len(got), len(want))
			}
		}
	}
}

// A project filter returns exactly the project's records before, during and
// after the background backfill of log_projects, in both directions and
// across pages; records written meanwhile are found too.
func TestProjectFilterMatchesBeforeDuringAndAfterBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	s := openStore(t, path, 64<<20)
	s.Close()
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// 60000 records from before the index existed, every one in project
	// p<i%7> except every 11th (no project), so every backfill batch edge holds
	// a project record; drop the index so it is rebuilt on open.
	_, err = d.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 60000)
		INSERT INTO log_events(time_ns,received_ns,category,priority,kind,project,object,data)
		SELECT i*1000000000, i*1000000000, CASE WHEN i%2=0 THEN 'runtime' ELSE 'task' END, 0, 'k',
		CASE WHEN i%11!=0 THEN 'p' || (i%7) ELSE '' END, '', '{}' FROM n;
		DROP TABLE log_projects; DELETE FROM log_meta WHERE key='projects_from'`)
	if err = errors.Join(err, d.Close()); err != nil {
		t.Fatal(err)
	}
	want := func(project, category string, from, to int64) []int64 {
		var out []int64
		for i := int64(1); i <= 60000; i++ {
			if i%11 != 0 && "p"+strconv.FormatInt(i%7, 10) == project && (category == "" || (i%2 == 0) == (category == logstore.Runtime)) && (from == 0 || i >= from) && (to == 0 || i < to) {
				out = append(out, i)
			}
		}
		return out
	}
	check := func(s *logstore.Store, extra []int64) {
		t.Helper()
		for _, c := range []struct {
			project, category string
			from, to          int64
		}{{"p3", "", 0, 0}, {"p3", logstore.Runtime, 0, 0}, {"p5", "", 20000, 21000}, {"p0", "", 0, 9000}, {"nope", "", 0, 0}} {
			w := want(c.project, c.category, c.from, c.to)
			if c == (struct {
				project, category string
				from, to          int64
			}{project: "p3"}) {
				w = append(w, extra...) // the new records are p3 task records with today's time
			}
			for _, newest := range []bool{false, true} {
				f := logstore.Filter{Project: c.project, Category: c.category, NewestFirst: newest, Limit: 1000}
				if c.from != 0 {
					f.From = time.Unix(c.from, 0)
				}
				if c.to != 0 {
					f.To = time.Unix(c.to, 0)
				}
				var got []int64
				for pages := 0; ; pages++ {
					p, err := s.ReadPage(t.Context(), f)
					if err != nil || pages > 100 {
						t.Fatalf("%+v: %v", c, err)
					}
					for _, e := range p.Events {
						if e.Project != c.project {
							t.Fatalf("%+v: got project %q", c, e.Project)
						}
						got = append(got, e.Seq)
					}
					if !p.More {
						break
					}
					f.After = p.Next
				}
				if newest {
					slices.Reverse(got)
				}
				if !slices.Equal(got, w) {
					t.Fatalf("%+v newest=%v: got %d records, want %d", c, newest, len(got), len(w))
				}
			}
		}
	}
	s = openStore(t, path, 64<<20)
	check(s, nil) // the backfill may be anywhere here
	// New records are indexed by the trigger; deletions leave the index.
	var extra []int64
	for range 3 {
		record(t, s, logstore.Event{Category: logstore.Task, Kind: "k", Project: "p3"})
	}
	last := query(t, s, logstore.Filter{NewestFirst: true, Limit: 3})
	for _, e := range last {
		extra = append([]int64{e.Seq}, extra...)
	}
	check(s, extra)
	deadline := time.Now().Add(10 * time.Second)
	for !logstore.ProjectsIndexed(t, s) {
		if time.Now().After(deadline) {
			t.Fatal("backfill did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	check(s, extra)
	// An interrupted backfill resumes after reopening.
	s.Close()
	s = openStore(t, path, 64<<20)
	check(s, extra)
}

// Records an older version writes or deletes after this version created
// log_projects (it keeps the table and its triggers) are still found by a
// project filter when this version opens the store again.
func TestProjectIndexFollowsOlderVersionWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	s := openStore(t, path, 64<<20)
	for i := range 30 {
		record(t, s, logstore.Event{Category: logstore.Task, Kind: "new", Project: "p" + strconv.Itoa(i%3), Data: "x"})
	}
	for !logstore.ProjectsIndexed(t, s) {
		time.Sleep(5 * time.Millisecond)
	}
	s.Close()
	// What pre.4 does on its own connection: plain inserts and deletes on
	// log_events, no knowledge of log_projects.
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Exec(`INSERT INTO log_events(time_ns,received_ns,category,priority,kind,project,object,data)
		VALUES (1,1,'task',3,'old','p1','','{}'), (2,2,'task',3,'old','p2','','{}');
		DELETE FROM log_events WHERE seq IN (2, 5)`)
	if err = errors.Join(err, d.Close()); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, path, 64<<20)
	all := query(t, s, logstore.Filter{Limit: 1000})
	for _, p := range []string{"p0", "p1", "p2"} {
		var want []int64
		for _, e := range all {
			if e.Project == p {
				want = append(want, e.Seq)
			}
		}
		var got []int64
		for _, e := range query(t, s, logstore.Filter{Project: p, Limit: 1000}) {
			got = append(got, e.Seq)
		}
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Fatalf("%s: got %v, want %v", p, got, want)
		}
	}
}
