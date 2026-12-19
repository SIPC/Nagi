package metrics

import (
	"slices"
	"testing"
	"time"
)

func TestCompactHistoryAcrossUpgrade(t *testing.T) {
	ctx := t.Context()
	c, d, _, _ := openBudgeted(t, nil, func(int64) int64 { return 64 << 20 })
	at := time.Now().Truncate(bucket).Add(-7 * time.Hour)
	if _, err := d.Exec(`INSERT INTO metrics_raw VALUES ('node:cpu',?,10),('node:cpu',?,99)`, at.Unix(), at.Unix()+10); err != nil {
		t.Fatal(err)
	}
	batch := make([]sample, 2050)
	for i := range batch {
		batch[i] = sample{at.Add(time.Duration(i+1) * Interval), map[string]float64{"node:cpu": float64(i + 1), "node:cpu2": float64(i + 11)}}
	}
	for chunk := range slices.Chunk(batch, 6) {
		if err := c.storeBatch(ctx, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.store(ctx, at.Add(Interval), map[string]float64{"node:cpu": 20}); err != nil {
		t.Fatal(err)
	}
	got, err := c.Query(ctx, "node:", at, at.Add(2050*Interval))
	if err != nil || len(got["node:cpu"]) != 2051 || len(got["node:cpu2"]) != 2050 {
		t.Fatalf("counts %d %d: %v", len(got["node:cpu"]), len(got["node:cpu2"]), err)
	}
	for i, p := range got["node:cpu"] {
		want := float64(i)
		if i == 0 {
			want = 10
		} else if i == 1 {
			want = 20
		}
		if p.Value != want || !p.Time.Equal(at.Add(time.Duration(i)*Interval)) {
			t.Fatalf("point %d: %v", i, p)
		}
	}
	c.lastDownsampledTo = at
	c.maintain(ctx, at.Add(bucket))
	got, _, err = c.QueryWindow(ctx, "node:", at.Add(-48*time.Hour), at, "node:cpu")
	if err != nil || len(got) != 1 || len(got["node:cpu"]) != 1 || got["node:cpu"][0].Value != float64(10+20+434)/30 {
		t.Fatalf("downsample: %v %v", got, err)
	}
	check := func(n int) {
		t.Helper()
		var count int
		if err := d.QueryRow(`SELECT count(*) FROM metric_series`).Scan(&count); err != nil || count != n {
			t.Fatalf("dictionary entries %d, want %d: %v", count, n, err)
		}
	}
	check(2)
	expireAll(t, c, at.Add(36*time.Hour))
	check(2) // 五分钟平均值仍引用两个序列。
	if _, _, n := span(t, d, "points_raw"); n != 0 {
		t.Fatalf("expired raw: %d", n)
	}
	expireAll(t, c, at.Add(31*24*time.Hour))
	check(0)
}

func TestCompactPointStorage(t *testing.T) {
	measure := func(table string) int64 {
		t.Helper()
		_, d, _, _ := openBudgeted(t, nil, func(int64) int64 { return 64 << 20 })
		var before, after int64
		bytes := `SELECT page_count*page_size FROM pragma_page_count, pragma_page_size`
		if err := d.QueryRow(bytes).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`WITH RECURSIVE s(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM s WHERE i<99),
			p(j) AS (VALUES(0) UNION ALL SELECT j+1 FROM p WHERE j<359)
			INSERT OR REPLACE INTO ` + table + ` SELECT printf('c:0123456789abcdef/api/service%03d:net_rx',i), 1700000000+j*10, i+j*0.25 FROM s CROSS JOIN p`); err != nil {
			t.Fatal(err)
		}
		if _, _, n := span(t, d, table); n != 36000 {
			t.Fatalf("%s: saved %d points", table, n)
		}
		if err := d.QueryRow(bytes).Scan(&after); err != nil {
			t.Fatal(err)
		}
		return after - before
	}
	old, compact := measure("metrics_raw"), measure("compact_raw")
	t.Logf("36000 samples, SQLite page growth: %d → %d bytes", old, compact)
	if compact >= old/2 {
		t.Fatalf("series names still dominate: %d → %d", old, compact)
	}
}
