package snapshot

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/snapshot"
)

func TestSnapshotOutOfSpaceDuringUpload(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	r, err := Open(ctx, "low", filepath.Join(dir, "backups"), "password", filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(ctx)
	data := filepath.Join(dir, "data")
	write(t, filepath.Join(data, "file"), "changing data")
	r.CheckWrite = func(n int) error {
		if n > 0 {
			return syscall.ENOSPC
		}
		return nil
	}
	id, err := r.Create(ctx, PreDeploy, []Dir{{Name: "data", Path: data}}, nil, nil)
	if id != "" || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("snapshot %q: %v", id, err)
	}
	if list, err := r.List(ctx); err != nil || len(list) != 0 {
		t.Fatalf("incomplete snapshot: %v %v", list, err)
	}
}

func TestRetentionProtectsRecoveryPoints(t *testing.T) {
	ctx, base := t.Context(), t.TempDir()
	r, err := Open(ctx, "owner", filepath.Join(base, "repo"), "pw", filepath.Join(base, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(ctx)
	data := filepath.Join(base, "data")
	write(t, filepath.Join(data, "app"), "business data")
	create := func(kind Kind) string {
		t.Helper()
		id, err := r.Create(ctx, kind, []Dir{{Name: "data", Path: data}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := create(Manual)
	m, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		t.Fatal(err)
	}
	m.Pins = []string{"keep"}
	var pin manifest.ID
	err = repo.WriteSession(ctx, r.rep, repo.WriteSessionOptions{Purpose: "pin test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		var err error
		pin, err = snapshot.SaveSnapshot(ctx, w, m)
		if err != nil {
			return err
		}
		return w.DeleteManifest(ctx, manifest.ID(id))
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Limit = 3
	target := create(PreDeploy)
	r.RestoreID = target
	create(PreDeploy)
	create(PreDeploy)
	if _, err := r.Tags(ctx, string(pin)); err != nil {
		t.Errorf("lost pinned manifest: %v", err)
	}
	create(PreDeploy)
	if _, err := r.Tags(ctx, target); err != nil {
		t.Errorf("lost rollback target: %v", err)
	}
	if metrics.CheckDisk("/dev", 0) != nil {
		var low *metrics.LowDiskError
		if err := r.CheckRestore(ctx, target, []Dir{{Name: "data", Path: filepath.Join(base, "restore")}, {Name: "data", Path: "/dev/missing/restore"}}); !errors.As(err, &low) {
			t.Fatalf("missed second target: %v", err)
		}
	}
	demand := make(RestoreSpace)
	for _, id := range []string{target, string(pin)} {
		if err := demand.Add(ctx, r, id, []Dir{{Name: "data", Path: data}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(demand) != 1 {
		t.Fatal(demand)
	}
	for _, n := range demand {
		if n.bytes != 26 || n.entries < 2 {
			t.Fatalf("same-device demand: %+v", n)
		}
	}
	r.Limit = 0
	for range 17 {
		create(PreDeploy)
	}
	if _, err := r.Tags(ctx, target); err != nil {
		t.Fatalf("per-kind retention lost target: %v", err)
	}
	r.RestoreID = ""
	create(PreDeploy)
	if _, err := r.Tags(ctx, target); err == nil {
		t.Fatal("protection outlived rollback")
	}
}

func TestScheduledStorageBudget(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	r, err := Open(ctx, "budget", filepath.Join(dir, "backups"), "password", filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(ctx)
	data := filepath.Join(dir, "data")
	create := func(kind Kind, n int) string {
		t.Helper()
		b := make([]byte, n)
		rand.Read(b)
		write(t, filepath.Join(data, "file"), string(b))
		id, err := r.Create(ctx, kind, []Dir{{Name: "data", Path: data}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	create(Manual, 120)
	create(PreDeploy, 130)
	create(Version, 140)
	latest := create(Scheduled, 1<<20)
	// 复制同一棵树的清单，模拟不同小时的定时快照，避免小时保留规则合并它们。
	copyAt := func(id string, age time.Duration) string {
		t.Helper()
		m, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
		if err != nil {
			t.Fatal(err)
		}
		m.Source = r.source(Scheduled)
		m.StartTime = m.StartTime.Add(-age)
		var saved manifest.ID
		err = repo.WriteSession(ctx, r.rep, repo.WriteSessionOptions{Purpose: "test"}, func(ctx context.Context, w repo.RepositoryWriter) error {
			var err error
			saved, err = snapshot.SaveSnapshot(ctx, w, m)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(saved)
	}
	for i := 1; i <= 3; i++ {
		copyAt(latest, time.Duration(i)*time.Hour)
	}
	check := func(budget int64, want string) {
		t.Helper()
		if id, err := r.TrimScheduled(ctx, budget); err != nil || id != want {
			t.Fatalf("budget %d: deleted %q, want %q: %v", budget, id, want, err)
		}
	}
	check(1, "") // 受保护的快照引用了全部数据。
	other := create(Manual, 1<<20+1)
	oldest := copyAt(other, 5*time.Hour)
	list, usage, err := r.Analyze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 9 || usage.Total < 2<<20 || usage.Total > 3<<20 || usage.Exclusive[oldest] != 0 || usage.Exclusive[other] != 0 || usage.ByKind["manual"] > 1024 || usage.ByKind["scheduled"] < 1<<20 || usage.ByKind["scheduled"] > 1500000 || usage.ByKind["predeploy"] == 0 {
		t.Fatalf("cross-kind sharing: %d snapshots, %+v", len(list), usage)
	}
	copyAt(latest, 6*time.Hour) // 更老，但和最新快照共享所有内容。
	if err := r.Delete(ctx, other); err != nil {
		t.Fatal(err)
	}
	check(0, "")
	check(3<<20, "") // 逻辑合计超过 5 MiB，实际只有约 2 MiB。
	shared := copyAt(oldest, 4*time.Hour)
	check(1, "") // 两个候选互相引用同一批块，单删任何一个都无收益。
	if err := r.Delete(ctx, shared); err != nil {
		t.Fatal(err)
	}
	_, usage, err = r.Analyze(ctx)
	if err != nil || usage.Exclusive[oldest] < 1<<20 || usage.Exclusive[latest] != 0 || usage.ByKind["scheduled"] < 2<<20 {
		t.Fatalf("single remaining owner: %+v, %v", usage, err)
	}
	check(1<<20, oldest)
	check(1, "")
	if list, err := r.List(ctx); err != nil || len(list) != 8 {
		t.Fatalf("remaining=%v err=%v", list, err)
	}
	if err := r.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}
