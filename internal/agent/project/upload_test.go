package project

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/SIPC/nagi/internal/agent/metrics"
)

func TestEmptyArchiveEntryGuard(t *testing.T) {
	x := extractor{dst: t.TempDir(), guard: &metrics.DiskGuard{Bulk: true}, entries: maxUploadEntries - 2}
	if err := x.file("one/two/empty", 0600, bytes.NewReader(nil)); err == nil {
		t.Fatal("implicit parents bypassed limit")
	}
	if metrics.CheckBulk("/dev", 0) == nil {
		t.Skip("no small devtmpfs")
	}
	x.entries = 255
	x.guard.Dir = "/dev"
	var low *metrics.LowDiskError
	if err := x.dir("parent/empty"); !errors.As(err, &low) {
		t.Fatalf("no periodic check on implicit parent: %v", err)
	}
}

func TestVolumeUploadSecondCopy(t *testing.T) {
	dir := t.TempDir()
	total, _ := metrics.DiskSpace(dir)
	if total <= 0 {
		t.Skip("no disk statistics")
	}
	f, err := os.CreateTemp(dir, "stage")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = f.Truncate(total); err != nil {
		t.Skip(err)
	}
	if _, err = f.Seek(total, 0); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var low *metrics.LowDiskError
	if _, err = writeRootFile(root, "target", f, 0600, -1, -1); !errors.As(err, &low) {
		t.Fatalf("second copy: %v", err)
	}
	if _, err = root.Stat("target"); !os.IsNotExist(err) {
		t.Fatal("published rejected upload")
	}
}

func TestExtractZip(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"site/index.html":       "hi",
		"site/../../escape.txt": "nope",
		"/abs/x.txt":            "abs",
		"__MACOSX/site/._a":     "junk",
	} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	h := &zip.FileHeader{Name: "site/link"}
	h.SetMode(os.ModeSymlink | 0o777)
	w, _ := zw.CreateHeader(h)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = zw.Close()
	archive := filepath.Join(dir, "a.zip")
	_ = os.WriteFile(archive, buf.Bytes(), 0o600)

	out := filepath.Join(dir, "out")
	n, err := extract(archive, out, &metrics.DiskGuard{})
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("应该解出 3 个文件，实际 %d", n)
	}
	// ".." 在根目录处截止，绝对路径放到 out 下面，都不会跑出 out。
	for _, p := range []string{"site/index.html", "escape.txt", "abs/x.txt"} {
		if _, err := os.Stat(filepath.Join(out, p)); err != nil {
			t.Errorf("缺少 %s", p)
		}
	}
	if _, err := os.Lstat(filepath.Join(out, "site", "link")); err == nil {
		t.Error("符号链接应该跳过")
	}
	if _, err := os.Stat(filepath.Join(dir, "escape.txt")); err == nil {
		t.Error("文件跑到了解压目录外面")
	}
}

func TestExtractTarGz(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "dist/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dist/run.sh", Typeflag: tar.TypeReg, Mode: 0o755, Size: 2})
	_, _ = tw.Write([]byte("ok"))
	_ = tw.Close()
	_ = gz.Close()
	archive := filepath.Join(dir, "a.tgz")
	_ = os.WriteFile(archive, buf.Bytes(), 0o600)
	out := filepath.Join(dir, "out")
	if n, err := extract(archive, out, &metrics.DiskGuard{}); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(out, "dist", "run.sh")); err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(archive, []byte("not an archive"), 0o600)
	if _, err := extract(archive, filepath.Join(dir, "bad"), &metrics.DiskGuard{}); err == nil {
		t.Fatal("不认识的格式应该报错")
	}
}
