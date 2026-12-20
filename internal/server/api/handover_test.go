package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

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
