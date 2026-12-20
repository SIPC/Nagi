package projects

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

// haTestService：一个项目、容器 web（在 n1 上），登记了节点 n1、n2、n3，mesh 公钥分别是 1、2、3。
func haTestService(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	for _, stmt := range []string{
		`INSERT INTO projects (id, name, network_name, revision, created_at, settings) VALUES ('aaaaaaaaaaaaaaaa', 'a', 'a', 1, 0, x'')`,
		`INSERT INTO containers (project_id, name, position, node_id, dir, revision, created_at, webhook_hash, secrets, deploy_key_pub)
		 VALUES ('aaaaaaaaaaaaaaaa', 'web', 1, 'n1', '/srv/a', 1, 0, 'h1', x'', '')`,
		`INSERT INTO nodes (id, name, created_at, mesh_key) VALUES ('n1', 'n1', 0, x'01'), ('n2', 'n2', 0, x'02'), ('n3', 'n3', 0, x'03')`,
	} {
		if _, err := d.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	return &Service{Q: store.New(d), Log: slog.Default()}
}

func marshalPending(t *testing.T, p *nagiv1.PendingHA) []byte {
	t.Helper()
	b, err := proto.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 从节点缓存拼回的顶替设置和备份节点只记成待确认；核对不过的（节点没登记、公钥对不上、上报的节点不是其中一方）直接丢掉。
func TestRebuiltHAPending(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	cfg := func(a, b string, ka, kb byte) *nagiv1.FailoverStatus {
		return &nagiv1.FailoverStatus{Role: "holder", Epoch: 4, Config: &nagiv1.FailoverConfig{
			A: &nagiv1.FailoverParticipant{NodeId: a, Key: []byte{ka}}, B: &nagiv1.FailoverParticipant{NodeId: b, Key: []byte{kb}}, WitnessIsPanel: true,
		}}
	}
	sp := &nagiv1.ContainerSpec{ProjectId: "aaaaaaaaaaaaaaaa", Name: "web"}
	cases := []struct {
		desc     string
		backup   string
		fo       *nagiv1.FailoverStatus
		failover bool
		backupOK bool
	}{
		{"顶替设置核对通过", "", cfg("n1", "n2", 1, 2), true, false},
		{"公钥对不上", "", cfg("n1", "n2", 1, 9), false, false},
		{"上报的节点不在其中", "", cfg("n2", "n3", 2, 3), false, false},
		{"节点没登记", "", cfg("n1", "nx", 1, 2), false, false},
		{"备份节点登记过", "n2", nil, false, true},
		{"备份节点没登记", "nx", nil, false, false},
	}
	for _, c := range cases {
		sp.Backup = nil
		if c.backup != "" {
			sp.Backup = &nagiv1.BackupTarget{NodeId: c.backup}
		}
		p := s.rebuiltHA(ctx, "n1", sp, c.fo)
		if (p.GetFailover() != nil) != c.failover || (p.GetBackupNodeId() != "") != c.backupOK {
			t.Errorf("%s：得到 %v", c.desc, p)
		}
		if p != nil && p.GetFailover() != nil && p.GetFailoverEpoch() != 4 {
			t.Errorf("%s：轮次没带上", c.desc)
		}
	}
}

// 待确认的设置存进数据库，在容器上显示；放弃后清掉，顶替和备份都没有生效。
func TestPendingHADiscard(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	p := &nagiv1.PendingHA{BackupNodeId: "n2"}
	raw := marshalPending(t, p)
	if err := s.Q.SetContainerPendingHA(ctx, store.SetContainerPendingHAParams{PendingHa: raw, ProjectID: "aaaaaaaaaaaaaaaa", Name: "web"}); err != nil {
		t.Fatal(err)
	}
	c, err := s.container(ctx, "aaaaaaaaaaaaaaaa", "web")
	if err != nil || pendingHAOf(c).GetBackupNodeId() != "n2" || c.BackupNodeID != "" {
		t.Fatalf("待确认：%v %v", pendingHAOf(c), err)
	}
	if err := s.ConfirmPendingHA(ctx, "aaaaaaaaaaaaaaaa", "web", true, nil, nil); err != nil {
		t.Fatal(err)
	}
	c, _ = s.container(ctx, "aaaaaaaaaaaaaaaa", "web")
	if pendingHAOf(c) != nil || c.BackupNodeID != "" {
		t.Fatalf("放弃后：%v，备份节点 %q", pendingHAOf(c), c.BackupNodeID)
	}
	if err := s.ConfirmPendingHA(ctx, "aaaaaaaaaaaaaaaa", "web", false, nil, nil); err == nil {
		t.Fatal("没有待确认的设置时应该报错")
	}
}

// 拼回的顶替设置等确认期间（哪怕项目拼回已经超过 10 分钟），节点上的顶替设置要留着；放弃以后才让节点删掉。
func TestKeepNodeFailoverWhilePending(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	load := func() store.Container {
		c, err := s.container(ctx, "aaaaaaaaaaaaaaaa", "web")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if s.keepUnsetFailover(ctx, load()) {
		t.Fatal("没有待确认的设置、项目也不是刚拼回的：应该让节点删掉")
	}
	p := &nagiv1.PendingHA{FailoverEpoch: 3, Failover: &nagiv1.FailoverConfig{
		A: &nagiv1.FailoverParticipant{NodeId: "n1", Key: []byte{1}}, B: &nagiv1.FailoverParticipant{NodeId: "n2", Key: []byte{2}},
	}}
	if err := s.Q.SetContainerPendingHA(ctx, store.SetContainerPendingHAParams{PendingHa: marshalPending(t, p), ProjectID: "aaaaaaaaaaaaaaaa", Name: "web"}); err != nil {
		t.Fatal(err)
	}
	if !s.keepUnsetFailover(ctx, load()) {
		t.Fatal("等确认期间应该留着节点上的顶替设置")
	}
	if err := s.ConfirmPendingHA(ctx, "aaaaaaaaaaaaaaaa", "web", true, nil, nil); err != nil {
		t.Fatal(err)
	}
	if s.keepUnsetFailover(ctx, load()) {
		t.Fatal("放弃以后应该让节点删掉")
	}
}

// 缓存里有多个备份节点时都拼回成待确认，去掉上报的节点自己和没登记的；旧版本只有 backup 一个时也认。
func TestRebuiltHAMultipleBackups(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	target := func(id string) *nagiv1.BackupTarget { return &nagiv1.BackupTarget{NodeId: id} }
	sp := &nagiv1.ContainerSpec{ProjectId: "aaaaaaaaaaaaaaaa", Name: "web", Backup: target("n2"),
		Backups: []*nagiv1.BackupTarget{target("n2"), target("n1"), target("nx"), target("n3"), target("n3")}}
	p := s.rebuiltHA(ctx, "n1", sp, nil)
	if got := p.GetBackupNodeIds(); len(got) != 2 || got[0] != "n2" || got[1] != "n3" || p.GetBackupNodeId() != "n2" {
		t.Errorf("拼回的备份节点：%v", p)
	}
	sp.Backups = nil
	if got := s.rebuiltHA(ctx, "n1", sp, nil).GetBackupNodeIds(); len(got) != 1 || got[0] != "n2" {
		t.Errorf("只有 backup 时：%v", got)
	}
	if got := pendingBackups(&nagiv1.PendingHA{BackupNodeId: "n3"}); len(got) != 1 || got[0] != "n3" {
		t.Errorf("旧版本面板记的待确认备份节点：%v", got)
	}
}

func TestRebuiltHABackupLocations(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	sp := &nagiv1.ContainerSpec{Backups: []*nagiv1.BackupTarget{
		{NodeId: "n2", Key: []byte{2}, ReplicaDir: proto.String("/mnt/wrt/")},
		{NodeId: "n3", Key: []byte{3}, ReplicaDir: proto.String("")},
	}}
	p := pendingHAOf(store.Container{PendingHa: marshalPending(t, s.rebuiltHA(ctx, "n1", sp, nil))})
	if dir, ok := p.GetBackupReplicaDirs()["n2"]; !ok || dir != "/mnt/wrt" {
		t.Fatalf("custom location = %q, present = %v", dir, ok)
	}
	if dir, ok := p.GetBackupReplicaDirs()["n3"]; !ok || dir != "" {
		t.Fatalf("explicit default = %q, present = %v", dir, ok)
	}
	sp.Backups[1].ReplicaDir = nil
	if _, ok := s.rebuiltHA(ctx, "n1", sp, nil).GetBackupReplicaDirs()["n3"]; ok {
		t.Fatal("旧缓存没有路径时不能当成默认目录")
	}
}

func TestConfirmedBackupLocationsInNextCache(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	const pid = "aaaaaaaaaaaaaaaa"
	c, err := s.container(ctx, pid, "web")
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{"n2": "/mnt/wrt", "n3": "/srv/backup-lobby"}
	if err := s.Q.ConfirmRestoredHA(ctx, c, nil, 0, []string{"n2", "n3"}, dirs); err != nil {
		t.Fatal(err)
	}
	c, err = s.container(ctx, pid, "web")
	if err != nil || strings.Join(store.BackupNodes(c), ",") != "n2,n3" {
		t.Fatalf("备份节点没有按原顺序保存：%v, %v", store.BackupNodes(c), err)
	}
	s.Sealer, err = sealer.Load(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	c.Secrets, err = s.Sealer.Seal([]byte(`{}`), []byte(secretsCtx(pid, c.Name)))
	if err != nil {
		t.Fatal(err)
	}
	config, env, err := s.sealVersion(pid, c.Name, 1, &nagiv1.ContainerConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Q.InsertVersion(ctx, store.InsertVersionParams{ProjectID: pid, Container: c.Name, Version: 1, Config: config, SharedEnv: env}); err != nil {
		t.Fatal(err)
	}
	p, err := s.project(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	p.Settings, err = s.seal(&nagiv1.ProjectSettings{}, settingsCtx(pid))
	if err != nil {
		t.Fatal(err)
	}
	sp, err := s.specFor(ctx, p, c, 1)
	if err != nil || len(sp.GetBackups()) != 2 {
		t.Fatalf("配置里的备份节点：%v, %v", sp.GetBackups(), err)
	}
	for i, id := range []string{"n2", "n3"} {
		got := sp.GetBackups()[i]
		if got.GetNodeId() != id || got.GetReplicaDir() != dirs[id] {
			t.Errorf("备份节点 %s 的配置位置：%v", id, got)
		}
	}
}

func TestLegacyPendingReplicaLocation(t *testing.T) {
	const pid = "aaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		source, root string
		custom       bool
		want         string
		known        bool
	}{
		{"n1", "/mnt/wrt/" + pid + "-web", true, "/mnt/wrt", true},
		{"n1", "/srv/replicas/" + pid + "-web", false, "", true},
		{"n1", "", false, "", false},
		{"n3", "/mnt/wrt/" + pid + "-web", true, "", false},
		{"n1", "/mnt/wrt/other-web", true, "", false},
	} {
		list := &nagiv1.ListReplicasResponse{Replicas: []*nagiv1.Replica{
			{ProjectId: pid, Container: "web", SourceNodeId: tc.source, Dir: tc.root, CustomDir: tc.custom},
		}}
		if got, known := pendingReplicaDir(list, pid, "web", "n1", &nagiv1.PendingHA{BackupNodeId: "n2"}); got != tc.want || known != tc.known {
			t.Errorf("%+v: got %q, known=%v", tc, got, known)
		}
	}
}

func TestConfirmPendingHALegacyBackupRequiresLocation(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	const pid = "aaaaaaaaaaaaaaaa"
	p := &nagiv1.PendingHA{BackupNodeId: "n3"}
	if err := s.Q.SetContainerPendingHA(ctx, store.SetContainerPendingHAParams{ProjectID: pid, Name: "web", PendingHa: marshalPending(t, p)}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dirs map[string]string
		want string
	}{
		{nil, "原副本位置未知"},
		{map[string]string{"n3": "/mnt/../srv"}, "绝对路径"},
		{map[string]string{"n2": "/mnt/other"}, "待确认的备份节点"},
	} {
		if err := s.ConfirmPendingHA(ctx, pid, "web", false, tc.dirs, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("confirm %v: got %v, want %s", tc.dirs, err, tc.want)
		}
	}
	c, err := s.container(ctx, pid, "web")
	if err != nil || c.BackupNodeID != "" || pendingHAOf(c).GetBackupNodeId() != "n3" {
		t.Fatalf("失败后应仍待确认：%+v, %v", c, err)
	}
	for _, dir := range []string{"", "/mnt/original/"} {
		checked := false
		stop := context.Canceled // 不连节点，只核对手动补填已经走到权限检查。
		err := s.ConfirmPendingHA(ctx, pid, "web", false, map[string]string{"n3": dir}, func(id string, custom bool) error {
			checked = id == "n3" && custom == (dir != "")
			return stop
		})
		if !checked || err != stop {
			t.Errorf("未能接收用户明确选择的路径 %q：%v", dir, err)
		}
	}
}
