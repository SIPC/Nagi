package projects

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// 旧版本的节点不认识存放位置：面板不把它发过去，直接提示升级（看节点上次上报的 NodeInfo.replica_dirs）。
func TestCheckReplicaDirs(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	s.Nodes = nodes.NewRegistry(s.Q, slog.Default(), nil, nil)
	info, _ := proto.Marshal(&nagiv1.NodeInfo{ReplicaDirs: true})
	old, _ := proto.Marshal(&nagiv1.NodeInfo{MultiBackup: true})
	if err := s.Q.UpdateNodeSeen(ctx, store.UpdateNodeSeenParams{Info: info, ID: "n2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Q.UpdateNodeSeen(ctx, store.UpdateNodeSeenParams{Info: old, ID: "n3"}); err != nil {
		t.Fatal(err)
	}
	if !s.SupportsReplicaDirs(ctx, "n2") || s.SupportsReplicaDirs(ctx, "n3") {
		t.Fatal("按节点上报的 replica_dirs 判断")
	}

	got, err := s.checkReplicaDirs(ctx, []string{"n2", "n3"}, map[string]string{"n2": " /mnt/big/ ", "n3": ""})
	if err != nil || len(got) != 1 || got["n2"] != "/mnt/big" {
		t.Fatalf("应该接受新节点上的位置、忽略留空的：%v %v", got, err)
	}
	for desc, c := range map[string]struct {
		added []string
		dirs  map[string]string
		want  string
	}{
		"旧版本的节点":    {[]string{"n3"}, map[string]string{"n3": "/mnt/big"}, "版本过低"},
		"不是新加的备份节点": {[]string{"n3"}, map[string]string{"n2": "/mnt/big"}, "新加的备份节点"},
		"相对路径":      {[]string{"n2"}, map[string]string{"n2": "mnt/big"}, "绝对路径"},
		"包含 ..":     {[]string{"n2"}, map[string]string{"n2": "/mnt/../etc"}, "绝对路径"},
	} {
		if _, err := s.checkReplicaDirs(ctx, c.added, c.dirs); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s：应该拒绝（%s），实际 %v", desc, c.want, err)
		}
	}
}

// 面板记下单独指定的位置，只显示现在的备份节点上的。
func TestBackupReplicaDirsShown(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	if err := s.Q.SetBackupReplicaDir(ctx, "aaaaaaaaaaaaaaaa", "web", "n2", "/mnt/big"); err != nil {
		t.Fatal(err)
	}
	if err := s.Q.SetBackupReplicaDir(ctx, "aaaaaaaaaaaaaaaa", "web", "n3", "/mnt/old"); err != nil {
		t.Fatal(err)
	}
	c, err := s.container(ctx, "aaaaaaaaaaaaaaaa", "web")
	if err != nil {
		t.Fatal(err)
	}
	got := s.backupReplicaDirs(ctx, c, []string{"n2"})
	if len(got) != 1 || got["n2"] != "/mnt/big" {
		t.Fatalf("只显示现在的备份节点：%v", got)
	}
	// 改回默认目录时删掉记录。
	if err := s.Q.SetBackupReplicaDir(ctx, "aaaaaaaaaaaaaaaa", "web", "n2", ""); err != nil {
		t.Fatal(err)
	}
	if got := s.backupReplicaDirs(ctx, c, []string{"n2"}); len(got) != 0 {
		t.Fatalf("改回默认目录后不再显示：%v", got)
	}
	// 删除容器时一起删掉。
	if _, err := s.Q.ListBackupReplicaDirs(ctx, "aaaaaaaaaaaaaaaa", "web"); err != nil {
		t.Fatal(err)
	}
	if err := s.Q.DeleteContainer(ctx, store.DeleteContainerParams{ProjectID: "aaaaaaaaaaaaaaaa", Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if m, err := s.Q.ListBackupReplicaDirs(ctx, "aaaaaaaaaaaaaaaa", "web"); err != nil || len(m) != 0 {
		t.Fatalf("删除容器后记录应该一起删掉：%v %v", m, err)
	}
}

// 指定存放位置时，备份节点必须是这个容器的备份节点。
func TestSetBackupReplicaDirNotBackup(t *testing.T) {
	s := haTestService(t)
	s.Nodes = nodes.NewRegistry(s.Q, slog.Default(), nil, nil)
	err := s.SetBackupReplicaDir(context.Background(), "aaaaaaaaaaaaaaaa", "web", "n2", "/mnt/big", func(string) {})
	if err == nil || !strings.Contains(err.Error(), "不是容器") {
		t.Fatalf("应该拒绝：%v", err)
	}
	if err := s.SetBackupReplicaDir(context.Background(), "aaaaaaaaaaaaaaaa", "web", "n2", "mnt", func(string) {}); err == nil || !strings.Contains(err.Error(), "绝对路径") {
		t.Fatalf("应该拒绝相对路径：%v", err)
	}
}

// 新的健康检查写法要所在节点支持（NodeInfo.health_modes）：旧版本的节点只认 health_command，会按另一种健康检查运行。
// 旧写法（只有命令和间隔）在旧节点上照常保存、部署。
func TestCheckHealthModes(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	s.Nodes = nodes.NewRegistry(s.Q, slog.Default(), nil, nil)
	info, _ := proto.Marshal(&nagiv1.NodeInfo{HealthModes: true})
	if err := s.Q.UpdateNodeSeen(ctx, store.UpdateNodeSeenParams{Info: info, ID: "n2"}); err != nil {
		t.Fatal(err)
	}
	cmd := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD, HealthArgs: []string{"/probe"}}}
	legacy := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "x", HealthCommand: "true", HealthIntervalSeconds: 5}}
	if err := s.checkHealthModes(ctx, store.Container{NodeID: "n2"}, cmd); err != nil {
		t.Fatalf("新节点应该接受：%v", err)
	}
	if err := s.checkHealthModes(ctx, store.Container{NodeID: "n3"}, cmd); err == nil || !strings.Contains(err.Error(), "版本过低") {
		t.Fatalf("旧节点（不在线，按存下的信息）应该拒绝：%v", err)
	}
	if err := s.checkHealthModes(ctx, store.Container{NodeID: "n3"}, legacy); err != nil {
		t.Fatalf("旧写法在旧节点上照常：%v", err)
	}
}

// checkAgent 记下面板有没有让节点检查放置（CheckContainer），检查通过才会接着把配置发给节点。
type checkAgent struct {
	nagiv1.AgentServiceClient
	calls int
}

func (a *checkAgent) CheckContainer(context.Context, *nagiv1.PutContainerRequest, ...grpc.CallOption) (*nagiv1.CheckContainerResponse, error) {
	a.calls++
	return &nagiv1.CheckContainerResponse{}, nil
}

// 迁移、设置顶替、从备份恢复、重新部署到别的节点都先经 checkPlacement：已部署的配置用了 CMD 方式的健康检查时，
// 目标节点没有上报 health_modes 就拒绝，不把配置发给只认 health_command 的旧节点。旧写法照常放行。
func TestCheckPlacementHealthModes(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	key, err := sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{Q: store.New(d), Sealer: key, Log: slog.Default()}
	s.Nodes = nodes.NewRegistry(s.Q, slog.Default(), nil, nil)
	const project, name = "aaaaaaaaaaaaaaaa", "web"
	settings, _ := s.seal(&nagiv1.ProjectSettings{}, settingsCtx(project))
	secrets, _ := key.Seal([]byte("{}"), []byte(secretsCtx(project, name)))
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects (id, name, network_name, revision, created_at, settings) VALUES (?, 'a', 'a', 1, 0, ?)`, []any{project, settings}},
		{`INSERT INTO containers (project_id, name, position, node_id, dir, revision, created_at, webhook_hash, secrets, deploy_key_pub)
		 VALUES (?, ?, 1, 'n1', '/srv/a', 1, 0, 'h1', ?, '')`, []any{project, name, secrets}},
		{`INSERT INTO nodes (id, name, created_at, mesh_key) VALUES ('n1', 'n1', 0, x'01'), ('n2', 'n2', 0, x'02'), ('n3', 'n3', 0, x'03')`, nil},
	} {
		if _, err := d.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	newInfo, _ := proto.Marshal(&nagiv1.NodeInfo{HealthModes: true})
	if err := s.Q.UpdateNodeSeen(ctx, store.UpdateNodeSeenParams{Info: newInfo, ID: "n2"}); err != nil {
		t.Fatal(err)
	}
	place := func(v int64, cfg *nagiv1.ContainerConfig, node string) (int, error) {
		t.Helper()
		config, _ := s.seal(cfg, versionCtx(project, name, v)+"/config")
		env, _ := s.seal(&nagiv1.EnvList{}, versionCtx(project, name, v)+"/shared-env")
		if err := s.Q.InsertVersion(ctx, store.InsertVersionParams{ProjectID: project, Container: name, Version: v, Config: config, SharedEnv: env}); err != nil {
			t.Fatal(err)
		}
		if err := s.Q.SetContainerDeployed(ctx, store.SetContainerDeployedParams{DeployedVersion: v, ProjectID: project, Name: name}); err != nil {
			t.Fatal(err)
		}
		p, _ := s.project(ctx, project)
		c, _ := s.container(ctx, project, name)
		agent := &checkAgent{}
		_, err := s.checkPlacement(ctx, &nodes.Conn{NodeID: node, Agent: agent}, p, c, "/srv/b")
		return agent.calls, err
	}
	cmd := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD, HealthArgs: []string{"/probe"}}}
	if calls, err := place(1, cmd, "n3"); err == nil || !strings.Contains(err.Error(), "版本过低") || calls != 0 {
		t.Fatalf("CMD 方式放到旧节点应该在联系节点之前拒绝：err=%v calls=%d", err, calls)
	}
	if calls, err := place(2, cmd, "n2"); err != nil || calls != 1 {
		t.Fatalf("新节点应该接受：err=%v calls=%d", err, calls)
	}
	legacy := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "x", HealthCommand: "true"}}
	if _, err := place(3, legacy, "n3"); err != nil {
		t.Fatalf("旧写法放到旧节点照常：%v", err)
	}
}
