package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/invite"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/projects"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type handoverAgent struct {
	nagiv1.AgentServiceClient
	added, removed int
	onAdd          func()
}

func (a *handoverAgent) AddPanel(context.Context, *nagiv1.AddPanelRequest, ...grpc.CallOption) (*nagiv1.AddPanelResponse, error) {
	a.added++
	if a.onAdd != nil {
		a.onAdd()
	}
	return &nagiv1.AddPanelResponse{}, nil
}

func (a *handoverAgent) RemovePanel(context.Context, *nagiv1.RemovePanelRequest, ...grpc.CallOption) (*nagiv1.RemovePanelResponse, error) {
	a.removed++
	return &nagiv1.RemovePanelResponse{}, nil
}

func TestHandoverChecksSourceBeforeChangingTrust(t *testing.T) {
	for _, tc := range []struct {
		name, drift string
		legacy      bool
		prepare     bool
	}{
		{name: "unchanged manifest"},
		{name: "wrong selection", drift: "nodes"},
		{name: "added container", drift: "container"},
		{name: "tightened egress fails before backup preparation", drift: "egress", prepare: true},
		{name: "drift during node RPC retains source trust", drift: "during"},
		{name: "ordinary invite still works", drift: "container", legacy: true},
		{name: "batch waits for backup preparation", prepare: true},
		{name: "ordinary invite waits for backup preparation", legacy: true, prepare: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newAuditHarness(t)
			h.a.Panel.Fingerprint = "source"
			h.a.Nodes = nodes.NewRegistry(h.a.Q, h.a.Log, nil, nil)
			h.a.Projects = &projects.Service{Q: h.a.Q, Nodes: h.a.Nodes, Sealer: h.a.Sealer, Log: h.a.Log}
			source := &nodeService{h.a}
			for i, id := range []string{"n1", "n2"} {
				key := make([]byte, 32)
				key[0] = byte(9 + i)
				if err := h.a.Q.CreateNode(ctx, store.CreateNodeParams{ID: id, Name: id, MeshKey: key}); err != nil {
					t.Fatal(err)
				}
			}
			project, err := h.a.Projects.Create(ctx, projects.CreateRequest{Name: "Source", NetworkName: "source", Settings: &nagiv1.ProjectSettings{Egress: &nagiv1.Egress{Mode: spec.EgressLog}}})
			if err != nil {
				t.Fatal(err)
			}
			pid := project.GetId()
			seal := func(data, aad string) []byte {
				t.Helper()
				out, err := h.a.Sealer.Seal([]byte(data), []byte(aad))
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			add := func(name string, position int64) {
				t.Helper()
				secrets := seal("{}", "container/"+pid+"/"+name+"/secrets")
				if err := h.a.Q.InsertContainer(ctx, store.InsertContainerParams{ProjectID: pid, NodeID: "n1", Name: name, Position: position, WebhookHash: name, Secrets: secrets}); err != nil {
					t.Fatal(err)
				}
			}
			add("web", 1)
			if tc.prepare {
				// The trust RPCs use a fake agent, but preparation uses the actual
				// registry, where the primary's cache write cannot reach the node.
				version := "version/" + pid + "/web/1"
				if err := h.a.Q.InsertVersion(ctx, store.InsertVersionParams{ProjectID: pid, Container: "web", Version: 1, Config: seal("", version+"/config"), SharedEnv: seal("", version+"/shared-env")}); err != nil {
					t.Fatal(err)
				}
				if err := h.a.Q.SetContainerDeployed(ctx, store.SetContainerDeployedParams{ProjectID: pid, Name: "web", DeployedVersion: 1}); err != nil {
					t.Fatal(err)
				}
				if err := h.a.Q.SetContainerBackupNode(ctx, store.SetContainerBackupNodeParams{ProjectID: pid, Name: "web", BackupNodeID: "n2"}); err != nil {
					t.Fatal(err)
				}
			}
			exported, err := source.ExportHandoverManifest(ctx, connect.NewRequest(&nagiv1.ExportHandoverManifestRequest{NodeIds: []string{"n1", "n2"}}))
			if err != nil {
				t.Fatal(err)
			}
			// Exercise the JSON import and clean-up, and don't rely on export order.
			raw, err := protojson.Marshal(exported.Msg)
			if err != nil {
				t.Fatal(err)
			}
			manifest := &nagiv1.HandoverManifest{}
			if err := protojson.Unmarshal(raw, manifest); err != nil {
				t.Fatal(err)
			}
			slices.Reverse(manifest.Items)
			manifest.Items[0].Status = "verified"
			manifest.Items[0].Effective = &nagiv1.HandoverValue{Summary: "not trusted"}
			destination := newAuditHarness(t)
			destination.a.Panel.Fingerprint = "destination"
			destination.a.Panel.Port = 18443
			prepared, err := (&nodeService{destination.a}).PrepareHandover(ctx, connect.NewRequest(&nagiv1.PrepareHandoverRequest{Manifest: manifest}))
			if err != nil {
				t.Fatal(err)
			}
			code := prepared.Msg.GetInvite()
			ids := []string{"n2", "n1"}
			switch tc.drift {
			case "nodes":
				ids = []string{"n1"} // Still covers the project, but not the batch.
			case "container":
				add("worker", 2)
			case "egress":
				raw, err := proto.Marshal(&nagiv1.ProjectSettings{Egress: &nagiv1.Egress{Mode: spec.EgressBlock}})
				if err != nil {
					t.Fatal(err)
				}
				sealed, err := h.a.Sealer.Seal(raw, []byte("project/"+pid+"/settings"))
				if err != nil {
					t.Fatal(err)
				}
				if err := h.a.Q.SetProjectSettings(ctx, store.SetProjectSettingsParams{ID: pid, Settings: sealed}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.legacy {
				code = invite.Encode(invite.Invite{Address: "127.0.0.1:18443", Fingerprint: "destination", Token: "ordinary-token"})
			}
			agent := &handoverAgent{}
			if tc.drift == "during" {
				agent.onAdd = func() {
					if _, err := h.a.Q.RenameNode(ctx, store.RenameNodeParams{ID: "n1", Name: "renamed"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			resp, err := source.handoverNodes(ctx, &nagiv1.HandoverNodesRequest{NodeIds: ids, Invite: code}, func(string) (nagiv1.AgentServiceClient, error) { return agent, nil })
			_, projectErr := h.a.Q.GetProject(ctx, pid)
			if !tc.prepare && (tc.drift == "" || tc.legacy) {
				if err != nil || len(resp.Msg.GetResults()) != 2 || agent.added != 2 || agent.removed != 2 || !errors.Is(projectErr, sql.ErrNoRows) {
					t.Fatalf("expected a completed transfer, got response %v, error %v, add/remove %d/%d, source project error %v", resp, err, agent.added, agent.removed, projectErr)
				}
				return
			}
			wantAdds := 0
			if tc.drift == "during" {
				wantAdds = 1
			}
			wantCode := connect.CodeFailedPrecondition
			if tc.prepare && tc.drift == "" {
				wantCode = connect.CodeUnavailable
				if !errors.Is(err, nodes.ErrOffline) || !strings.Contains(err.Error(), "保存移交所需的备份设置") {
					t.Fatalf("expected a failed backup cache refresh, got %v", err)
				}
			}
			if connect.CodeOf(err) != wantCode || agent.added != wantAdds || agent.removed != 0 || projectErr != nil {
				t.Fatalf("expected handover rejection before removing source trust, got %v, add/remove %d/%d, source project error %v", err, agent.added, agent.removed, projectErr)
			}
			for _, id := range []string{"n1", "n2"} {
				if n, err := h.a.Q.GetNode(ctx, id); err != nil || n.Revoked != 0 {
					t.Fatalf("source node %s was removed or revoked: %v", id, err)
				}
			}
			if _, err := h.a.Q.GetContainer(ctx, store.GetContainerParams{ProjectID: pid, Name: "web"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHandoverPrepareAuditOnlySummary(t *testing.T) {
	req := &nagiv1.PrepareHandoverRequest{Manifest: &nagiv1.HandoverManifest{
		SourcePanel: "private-source-panel",
		Nodes:       []*nagiv1.HandoverManifestNode{{Id: "private-node-id", Name: "private-node-name"}},
		Items:       []*nagiv1.HandoverItem{{Label: "private-route-hostname"}},
	}}
	res := &nagiv1.PrepareHandoverResponse{BatchId: "batch-123", Invite: "private-invite"}
	for _, audited := range []string{withExtraParams(req, nil), withExtraParams(req, batchSummary(req, res))} {
		if strings.Contains(audited, "private-") {
			t.Fatalf("audit stored private handover values: %s", audited)
		}
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(withExtraParams(req, batchSummary(req, res))), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["batch_id"] != "batch-123" || fields["node_count"] != float64(1) || fields["item_count"] != float64(1) {
		t.Fatalf("missing handover audit summary: %v", fields)
	}
}

func TestHandoverNodeLimitMatchesInvite(t *testing.T) {
	m := &nagiv1.HandoverManifest{Version: 1, SourcePanel: "old", CapturedAt: timestamppb.Now()}
	for i := range inviteMaxUses + 1 {
		// Curve25519 basepoint in wire format; these are fixture identities, not live nodes.
		key := make([]byte, 32)
		key[0] = 9
		m.Nodes = append(m.Nodes, &nagiv1.HandoverManifestNode{Id: fmt.Sprintf("node-%d", i), MeshKey: key})
	}
	if err := validateHandoverManifest(m, false, "new"); err == nil {
		t.Fatal("active batch accepted more nodes than one invite admits")
	}
	if err := validateHandoverManifest(m, true, "new"); err != nil {
		t.Fatalf("historical batch incorrectly shares the invite limit: %v", err)
	}
	m.Nodes = m.Nodes[:inviteMaxUses]
	if err := validateHandoverManifest(m, false, "new"); err != nil {
		t.Fatalf("active batch at invite limit was rejected: %v", err)
	}
}
