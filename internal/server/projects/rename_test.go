package projects

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc"
)

type renameAgent struct {
	nagiv1.AgentServiceClient
	entered chan *nagiv1.ContainerSpec
	release chan struct{}
}

func (a *renameAgent) RefreshContainerDisplayName(ctx context.Context, req *nagiv1.PutContainerRequest, _ ...grpc.CallOption) (*nagiv1.PutContainerResponse, error) {
	a.entered <- req.GetSpec()
	select {
	case <-a.release:
		return &nagiv1.PutContainerResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRenameWhileNodeCacheIsWaiting(t *testing.T) {
	ctx := context.Background()
	s := haTestService(t)
	var err error
	s.Sealer, err = sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	s.Nodes = nodes.NewRegistry(s.Q, s.Log, s.Sealer, nil)
	p, err := s.Create(ctx, CreateRequest{Name: "Relay"})
	if err != nil {
		t.Fatal(err)
	}
	const name = "relay"
	sec, err := s.Sealer.Seal([]byte("{}"), []byte(secretsCtx(p.Id, name)))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Q.InsertContainer(ctx, store.InsertContainerParams{ProjectID: p.Id, Name: name, NodeID: "n1", Dir: "/srv/relay", Secrets: sec, WebhookHash: "relay"}); err != nil {
		t.Fatal(err)
	}
	cfg := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "alpine"}}
	config, env, err := s.sealVersion(p.Id, name, 1, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Q.InsertVersion(ctx, store.InsertVersionParams{ProjectID: p.Id, Container: name, Version: 1, Config: config, SharedEnv: env}); err != nil {
		t.Fatal(err)
	}
	saved, err := s.SetDisplayName(ctx, p.Id, name, "la-relay")
	if err != nil || len(saved.GetContainers()) != 1 || saved.GetContainers()[0].GetDisplayName() != "la-relay" {
		t.Fatalf("first save: %v, %v", saved, err)
	}
	a := &renameAgent{entered: make(chan *nagiv1.ContainerSpec, 2), release: make(chan struct{})}
	defer func() { close(a.release) }()
	conn := &nodes.Conn{NodeID: "n1", Agent: a}
	report := &nagiv1.ReportRequest{Containers: []*nagiv1.ContainerStatus{{ProjectId: p.Id, Name: name, Revision: saved.Containers[0].Revision - 1, ProjectRevision: p.Revision}}}
	syncOnce := func() chan struct{} {
		done := make(chan struct{})
		go func() { defer close(done); s.Sync(conn, report) }()
		return done
	}
	readSpec := func() *nagiv1.ContainerSpec {
		t.Helper()
		select {
		case sp := <-a.entered:
			return sp
		case <-time.After(2 * time.Second):
			t.Fatal("node report did not trigger a cache update")
			return nil
		}
	}
	done := syncOnce()
	first := readSpec()
	if first.GetDisplayName() != "la-relay" || first.GetRevision() != saved.Containers[0].Revision {
		t.Fatalf("first cache update: %q / %d", first.GetDisplayName(), first.GetRevision())
	}
	result := make(chan error, 1)
	go func() {
		_, err := s.SetDisplayName(ctx, p.Id, name, "west-relay")
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rename waited for node cache RPC")
	}
	select {
	case <-done:
		// The fake never replies, so this report must stop at the request deadline.
	case <-time.After(reportPushTimeout + 2*time.Second):
		t.Fatal("node cache RPC did not time out")
	}
	done = syncOnce()
	next := readSpec()
	if next.GetDisplayName() != "west-relay" || next.GetRevision() != first.GetRevision()+1 {
		t.Fatalf("retry sent %q / %d, want west-relay / %d", next.GetDisplayName(), next.GetRevision(), first.GetRevision()+1)
	}
	a.release <- struct{}{}
	<-done
}
