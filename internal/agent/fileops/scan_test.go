package fileops

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"testing"
)

func TestScanBounds(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for i := range 513 {
		if err := root.WriteFile(strconv.Itoa(i), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, limit := range []int{256, 257, 513} {
		n := 0
		err := Scan(t.Context(), root, limit, func(string, fs.DirEntry) error { n++; return nil })
		if n != limit || (err == nil) != (limit == 513) {
			t.Fatalf("limit=%d n=%d err=%v", limit, n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	err = Scan(ctx, root, 513, func(string, fs.DirEntry) error { n++; cancel(); return nil })
	if n != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("n=%d err=%v", n, err)
	}
}
