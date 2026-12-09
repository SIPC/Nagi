package project

import (
	"context"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/compose-spec/compose-go/v2/types"
)

// 上报状态时缓存 compose 的服务列表：spec.Load 的任何输入变了都要重新解析，用了 extends、include 的 compose 每次都解析。
func TestSpecServicesCacheKey(t *testing.T) {
	loads := 0
	loadSpec = func(ctx context.Context, cfg *nagiv1.ContainerConfig, container string, shared []*nagiv1.EnvVar, dataDir, composeProject string) (*types.Project, error) {
		loads++
		return spec.Load(ctx, cfg, container, shared, dataDir, composeProject)
	}
	t.Cleanup(func() { loadSpec = spec.Load })
	m := &Manager{}
	ctx := context.Background()
	dir := t.TempDir()
	s := &nagiv1.ContainerSpec{ProjectId: "0123456789abcdef", Name: "web", Dir: dir,
		Config:    &nagiv1.ContainerConfig{Compose: "services:\n  app:\n    image: nginx:${TAG}\n  worker:\n    image: busybox\n"},
		SharedEnv: []*nagiv1.EnvVar{{Key: "TAG", Value: "1"}}}
	check := func(wantImage string, wantLoads int) {
		t.Helper()
		got := m.specServices(ctx, s)
		if len(got) != 2 || got[0] != (serviceImage{"app", wantImage}) || got[1] != (serviceImage{"worker", "busybox"}) || loads != wantLoads {
			t.Fatalf("services=%v loads=%d, want app=%s loads=%d", got, loads, wantImage, wantLoads)
		}
	}
	check("nginx:1", 1)
	check("nginx:1", 1) // 输入没变：用缓存
	s.SharedEnv[0].Value = "2"
	check("nginx:2", 2)
	s.Config.Env = []*nagiv1.EnvVar{{Key: "TAG", Value: "3"}}
	check("nginx:3", 3)
	s.Dir = t.TempDir()
	check("nginx:3", 4)
	s.Name = "api"
	check("nginx:3", 5)

	// extends 会读别的文件，不缓存。
	s.Config = &nagiv1.ContainerConfig{Compose: "services:\n  base:\n    image: busybox\n  app:\n    extends: base\n  worker:\n    image: busybox\n"}
	for i := range 2 {
		got := m.specServices(ctx, s)
		if len(got) != 3 || loads != 6+i {
			t.Fatalf("extends: services=%v loads=%d", got, loads)
		}
	}
}
