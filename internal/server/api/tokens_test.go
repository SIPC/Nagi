package api

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
)

func TestManageMCPTokenRate(t *testing.T) {
	h := newAuditHarness(t)
	ctx := t.Context()
	if _, err := h.a.Auth.CreateUser(ctx, "admin", "admin-password-1", auth.AdminRoleID); err != nil {
		t.Fatal(err)
	}
	member, err := h.a.Auth.CreateUser(ctx, "member", "member-password-1", auth.ViewerRoleID)
	if err != nil {
		t.Fatal(err)
	}
	_, owner := h.loginElevated("member", "member-password-1")
	created, err := owner.CreateAccessToken(ctx, connect.NewRequest(&nagiv1.CreateAccessTokenRequest{Name: "MCP", McpCallsPerMinute: 150}))
	if err != nil || created.Msg.GetToken().GetMcpCallsPerMinute() != 150 {
		t.Fatalf("create MCP token with limit: %v %v", created, err)
	}
	update := func(limit uint32) *connect.Request[nagiv1.UpdateAccessTokenRateRequest] {
		return connect.NewRequest(&nagiv1.UpdateAccessTokenRateRequest{Id: created.Msg.GetToken().GetId(), McpCallsPerMinute: limit})
	}
	if _, err := owner.UpdateAccessTokenRate(ctx, update(601)); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "600") {
		t.Fatalf("out-of-range limit: %v", err)
	}
	if _, err := owner.UpdateAccessTokenRate(ctx, update(7)); err != nil {
		t.Fatalf("owner editing limit: %v", err)
	}
	_, admin := h.login("admin", "admin-password-1")
	if _, err := admin.UpdateAccessTokenRate(ctx, update(0)); !elevationDenied(err) {
		t.Fatalf("admin editing without elevation: %v", err)
	}
	_, admin = h.loginElevated("admin", "admin-password-1")
	if _, err := admin.UpdateAccessTokenRate(ctx, update(0)); err != nil {
		t.Fatalf("admin restoring default: %v", err)
	}
	listed, err := admin.ListAccessTokens(ctx, connect.NewRequest(&nagiv1.ListAccessTokensRequest{UserId: member}))
	if err != nil || len(listed.Msg.GetTokens()) != 1 || listed.Msg.GetTokens()[0].GetMcpCallsPerMinute() != 0 {
		t.Fatalf("list after restoring default: %v %v", listed, err)
	}
	other, err := admin.CreateAccessToken(ctx, connect.NewRequest(&nagiv1.CreateAccessTokenRequest{Name: "other"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.UpdateAccessTokenRate(ctx, connect.NewRequest(&nagiv1.UpdateAccessTokenRateRequest{Id: other.Msg.GetToken().GetId(), McpCallsPerMinute: 7})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("member editing someone else's token: %v", err)
	}
}
