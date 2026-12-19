package logstore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiskPressureAdmission(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "logs.db"), GiB)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	free := int64(3 * GiB)
	s.statSpace = func(string) (int64, int64) { return 60 * GiB, free }
	s.lastDisk.Store(1000)
	if s.Reserve(ctx, 2, 1) != ErrCapacity || s.WriteArchive(ctx, 3, 1, func() error { t.Fatal("ordinary archive admitted"); return nil }) != ErrCapacity {
		t.Fatal("pressure bypass")
	}
	if err := s.InitArchive(ctx, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	audit := Event{Category: Audit, Kind: "test"}
	if err := s.Record(ctx, audit); err != nil {
		t.Fatal(err)
	}
	if err := s.ImportBatch(ctx, []Event{audit, {Category: Runtime, Kind: "test"}}, "mixed", 1); err != ErrCapacity {
		t.Fatalf("mixed batch: %v", err)
	}
	free = 256 << 20
	if err := s.Record(ctx, audit); err != ErrCapacity {
		t.Fatalf("emergency margin: %v", err)
	}
	free = 4 * GiB
	if err := s.Reserve(ctx, 2, 1); err != nil {
		t.Fatal(err)
	}
}

func TestLocalBudgetAcrossUpgrades(t *testing.T) {
	for total, want := range map[int64]int64{0: 5 * GiB, 4 * GiB: GiB / 2, 30 * GiB: 3 * GiB / 2, 500 * GiB: 10 * GiB} {
		if got := automaticBudget(total); got != want {
			t.Fatalf("disk %d: %d, want %d", total, got, want)
		}
	}
	ctx := t.Context()
	openLocal := func(dir string) Space {
		t.Helper()
		s, cfg, err := OpenLocal(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		u, err := s.Space(ctx)
		if err != nil || u.Total == 0 || u.Total != u.Journal || float64(u.Budget)/float64(GiB) != cfg.CapacityGiB {
			t.Fatalf("%+v: %v", u, err)
		}
		return u
	}
	dir := t.TempDir()
	first := openLocal(dir)
	if !first.Automatic || openLocal(dir).Budget != first.Budget {
		t.Fatal("new install lost automatic budget")
	}
	legacy := t.TempDir()
	s, err := Open(ctx, filepath.Join(legacy, "logs.db"), 5*GiB)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if old := openLocal(legacy); old.Automatic || old.Budget != 5*GiB {
		t.Fatalf("legacy budget changed: %+v", old)
	}
	for _, path := range []string{dir, legacy} {
		if err := os.WriteFile(filepath.Join(path, "config.json"), []byte(`{"capacity_gib":1.5}`), 0600); err != nil {
			t.Fatal(err)
		}
		if manual := openLocal(path); manual.Automatic || manual.Budget != 3*GiB/2 {
			t.Fatalf("override ignored: %+v", manual)
		}
	}
}

func TestPressureReturnsOnlyUnusedPages(t *testing.T) {
	if underPressure(100, 16, false) || !underPressure(100, 15, false) || !underPressure(100, 19, true) || underPressure(100, 20, true) || underPressure(0, 0, true) {
		t.Fatal("wrong pressure thresholds")
	}
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "logs.db"), GiB)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Record(ctx, Event{Category: Audit, Kind: "preserve"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TABLE scratch (data BLOB); INSERT INTO scratch VALUES(zeroblob(20000000)); DROP TABLE scratch`); err != nil {
		t.Fatal(err)
	}
	before, err := s.Space(ctx)
	if err != nil || before.Reusable < 16<<20 {
		t.Fatalf("%+v %v", before, err)
	}
	if err := s.reclaimSlack(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := s.Space(ctx)
	if err != nil || after.Reusable >= before.Reusable || after.Journal >= before.Journal {
		t.Fatalf("%+v -> %+v: %v", before, after, err)
	}
	var kind string
	if err := s.db.QueryRow(`SELECT kind FROM log_events`).Scan(&kind); err != nil || kind != "preserve" {
		t.Fatalf("audit lost: %q %v", kind, err)
	}
}
