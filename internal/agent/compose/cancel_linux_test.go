package compose

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPullStopsPlugin(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nsleep 5 &\necho ready\nwait\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := time.Now()
	err := Pull(ctx, Files{}, func(line string) {
		if line == "ready" {
			cancel()
		}
	})
	if err == nil || ctx.Err() == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("plugin did not stop with CLI: %v after %s", err, time.Since(start))
	}
}
