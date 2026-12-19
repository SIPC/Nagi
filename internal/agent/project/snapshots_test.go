package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

func TestReplicaCopyGuard(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "packs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "packs", "one"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("packs", filepath.Join(src, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "packs", "one")); err != nil || string(b) != "payload" {
		t.Fatalf("pack: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "alias")); !os.IsNotExist(err) {
		t.Fatal("copied symlink")
	}
}

func TestBudgetScanBounds(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("pack"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for threshold, want := range map[int64]int64{0: 12, 4: 8, 1: 4} {
		if n, err := dirSize(t.Context(), dir, threshold); err != nil || n != want {
			t.Fatalf("threshold=%d size=%d err=%v", threshold, n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := dirSize(ctx, dir, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	d, err := db.OpenMigrated(t.Context(), filepath.Join(dir, "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := NewManager(d, nil, DefaultSubnetPool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.budgetScan <- struct{}{}
	s := &nagiv1.ContainerSpec{ProjectId: "0123456789abcdef", Name: "web", Dir: t.TempDir(), Version: 1, BackupPassword: "password", SnapshotBudgetMib: 1}
	if err := m.store(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	live, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	if err := m.maintain(live, s); err != nil {
		t.Fatal(err)
	}
	c, err := m.Get(live, s.ProjectId, s.Name)
	if err != nil || c.LastMaintain.Unix() <= 0 || len(m.budgetScan) != 1 {
		t.Fatalf("maintenance skipped or stole slot: %v %v", c, err)
	}
	if err := m.maintain(ctx, &nagiv1.ContainerSpec{SnapshotBudgetMib: 1}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
