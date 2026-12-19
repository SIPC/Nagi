package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/SIPC/nagi/internal/agent/nodefiles"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

func TestRetainedStorage(t *testing.T) {
	base := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := func(name string) string {
		p := filepath.Join(base, "project", name)
		for _, sub := range []string{"data", "volumes", "backups"} {
			check(os.MkdirAll(filepath.Join(p, sub), 0700))
		}
		check(os.WriteFile(filepath.Join(p, "format"), []byte("1\n"), 0600))
		return p
	}
	old := dir("old")
	check(os.WriteFile(filepath.Join(old, "data", "file"), []byte("12345"), 0600))
	check(os.Link(filepath.Join(old, "data", "file"), filepath.Join(old, "volumes", "hardlink")))
	check(os.WriteFile(filepath.Join(old, "backups", "pack"), []byte("123"), 0600))
	check(os.Symlink(old, filepath.Join(base, "project", "alias")))
	check(os.Symlink(old, filepath.Join(old, "data", "loop")))
	check(os.Remove(filepath.Join(dir("other"), "format")))
	check(os.WriteFile(filepath.Join(dir("future"), "format"), []byte("42"), 0600))
	excluded := []string{dir("active"), dir("replica"), filepath.Join(dir("parent"), "nested")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := storageScan{ctx: ctx, links: make(map[[2]uint64]bool)}
	dirs, partial := s.retained(base, excluded)
	if partial || len(dirs) != 1 || dirs[0].Dir != old || dirs[0].DataBytes != 5 || dirs[0].VolumesBytes != 0 || dirs[0].BackupsBytes != 3 {
		t.Fatalf("dirs=%v partial=%v", dirs, partial)
	}
	cancel()
	if _, partial := s.retained(base, excluded); !partial {
		t.Fatal("cancelled scan reported a complete inventory")
	}
	if !retainedTarget(base, old, excluded) || retainedTarget(base, filepath.Join(base, "project", "alias"), nil) || retainedTarget(base, filepath.Join(base, "project", "future"), nil) {
		t.Fatal("wrong layout or symlink validation")
	}
	for _, ref := range []string{old, filepath.Dir(old), filepath.Join(old, "volumes"), filepath.Join(base, "project", "alias", "data")} {
		if retainedTarget(base, old, []string{ref}) {
			t.Fatalf("ignored reference %s", ref)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	files := &nodefiles.Service{}
	req := &nagiv1.DeleteNodeFileRequest{Path: old, ConfirmName: "old", RetainedIdentity: dirs[0].RetainedIdentity}
	if req.RetainedIdentity == "" || files.Delete(req) == nil {
		t.Fatal("basename confirmation accepted")
	}
	req.ConfirmName = old
	files.Managed = func() []string { return []string{old} }
	if files.Delete(req) == nil {
		t.Fatal("deleted re-registered directory")
	}
	files.Managed = nil
	newFile := filepath.Join(old, "data", "new")
	check(os.WriteFile(newFile, []byte("business data"), 0600))
	if files.Delete(req) == nil {
		t.Fatal("deleted data added after preview")
	}
	_, err := os.Stat(newFile)
	check(err)
	s.ctx = t.Context()
	dirs, partial = s.retained(base, excluded)
	if partial || len(dirs) != 1 {
		t.Fatal("rescan failed")
	}
	req.RetainedIdentity = dirs[0].RetainedIdentity
	check(os.WriteFile(newFile, []byte("changed contents"), 0600))
	if files.Delete(req) == nil {
		t.Fatal("deleted nested edits after preview")
	}
	dirs, partial = s.retained(base, excluded)
	if partial || len(dirs) != 1 {
		t.Fatal("rescan after edit failed")
	}
	req.RetainedIdentity = dirs[0].RetainedIdentity
	check(os.Rename(old, old+".saved"))
	dir("old")
	if files.Delete(req) == nil {
		t.Fatal("deleted replacement")
	}
	check(os.Rename(old, old+".replacement"))
	check(os.Rename(old+".saved", old))
	check(files.Delete(req))
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("target still present: %v", err)
	}
	_, err = os.Stat(old + ".replacement")
	check(err)
}
