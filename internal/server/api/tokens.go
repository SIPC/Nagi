package api

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/oauth"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 访问令牌和 OAuth 授权页（见 docs/mcp.md#登录）。

func validateMCPRate(limit uint32) error {
	const max = 600
	if limit > max {
		return connect.NewError(connect.CodeInvalidArgument, i18n.Errorf("MCP 调用限额须为每分钟 1 至 %d 次，或使用默认值", max))
	}
	return nil
}

func accessTokenInfo(t store.AccessToken) *nagiv1.AccessToken {
	out := &nagiv1.AccessToken{
		Id: t.ID, Name: t.Name, Source: t.Source, AllowWrite: t.AllowWrite, AllowExec: t.AllowExec, AllowNodeExec: t.AllowNodeExec, AllowPanel: t.AllowPanel,
		CreatedAt: timestamppb.New(time.Unix(t.CreatedAt, 0)), LastIp: t.LastIP, LastClient: t.LastClient,
		McpCallsPerMinute: t.MCPCallsPerMinute,
	}
	if t.Networks != "" {
		out.Networks = strings.Split(t.Networks, "\n")
	}
	// OAuth 的访问令牌 1 小时就换，显示的是整个授权的有效期。
	expires := t.ExpiresAt
	if t.Source == auth.TokenSourceOAuth {
		expires = t.RefreshExpiresAt
	}
	if expires > 0 {
		out.ExpiresAt = timestamppb.New(time.Unix(expires, 0))
	}
	if t.LastUsedAt > 0 {
		out.LastUsedAt = timestamppb.New(time.Unix(t.LastUsedAt, 0))
	}
	return out
}

// tokenOwner 返回要查看的令牌属于谁：0 是自己；看别人的只有管理员可以。
func tokenOwner(ctx context.Context, id int64) (int64, error) {
	u := auth.CurrentUser(ctx)
	if id == 0 || id == u.ID {
		return u.ID, nil
	}
	if u.Role != auth.RoleAdmin {
		return 0, permissionDenied()
	}
	return id, nil
}

func (s *settingsService) ListAccessTokens(ctx context.Context, req *connect.Request[nagiv1.ListAccessTokensRequest]) (*connect.Response[nagiv1.ListAccessTokensResponse], error) {
	owner, err := tokenOwner(ctx, req.Msg.GetUserId())
	if err != nil {
		return nil, err
	}
	rows, err := s.Q.ListAccessTokens(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := &nagiv1.ListAccessTokensResponse{}
	for _, t := range rows {
		out.Tokens = append(out.Tokens, accessTokenInfo(t))
	}
	return connect.NewResponse(out), nil
}

func (s *settingsService) CreateAccessToken(ctx context.Context, req *connect.Request[nagiv1.CreateAccessTokenRequest]) (*connect.Response[nagiv1.CreateAccessTokenResponse], error) {
	u := auth.CurrentUser(ctx)
	m := req.Msg
	name := strings.TrimSpace(m.GetName())
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("令牌名称不能为空，且不超过 64 个字符"))
	}
	if m.GetDays() > 3650 {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("有效期不能超过 10 年"))
	}
	if err := validateMCPRate(m.GetMcpCallsPerMinute()); err != nil {
		return nil, err
	}
	if n, err := s.Q.CountAccessTokens(ctx, u.ID); err != nil {
		return nil, err
	} else if n >= oauth.MaxTokens {
		return nil, connect.NewError(connect.CodeFailedPrecondition, i18n.Errorf("访问令牌已达上限（%d 个），请先吊销不再使用的令牌", oauth.MaxTokens))
	}
	now := time.Now()
	secret := auth.NewSecret()
	// 令牌的选项不能超过成员的权限（见 docs/mcp.md#权限）：执行命令要终端权限。
	t := store.AccessToken{
		UserID: u.ID, Name: name, Source: auth.TokenSourcePersonal, TokenHash: auth.HashToken(secret),
		AllowWrite: m.GetAllowWrite(), AllowExec: m.GetAllowExec() && u.Can(auth.PermTerminal), CreatedAt: now.Unix(),
		MCPCallsPerMinute: m.GetMcpCallsPerMinute(),
	}
	// 节点终端等于节点的 root：要「节点终端和文件」权限（创建令牌本身已经要求确认过身份）。
	if m.GetAllowNodeExec() {
		if !u.Can(auth.PermNodeRoot) {
			return nil, connect.NewError(connect.CodePermissionDenied, i18n.New("没有「节点终端和文件」权限，不能创建可在节点上执行命令的令牌"))
		}
		if !t.AllowExec {
			return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("允许节点终端时须同时允许执行命令"))
		}
		t.AllowNodeExec = true
	}
	// 管理面板：要有面板的权限（生成令牌本身已经要求确认过身份）。
	if m.GetAllowPanel() {
		if u.EffectivePerms()&auth.PanelPerms == 0 {
			return nil, connect.NewError(connect.CodePermissionDenied, i18n.New("没有面板的权限，不能创建可以管理面板的令牌"))
		}
		t.AllowPanel = true
	}
	if m.GetDays() > 0 {
		t.ExpiresAt = now.Add(time.Duration(m.GetDays()) * 24 * time.Hour).Unix()
	}
	// 允许使用的网段（见 docs/mcp.md#网段）。
	networks, err := auth.TokenNetworks(m.GetNetworks())
	if err != nil {
		return nil, err
	}
	t.Networks = networks
	id, err := s.Q.InsertAccessToken(ctx, t)
	if err != nil {
		return nil, err
	}
	t.ID = id
	return connect.NewResponse(&nagiv1.CreateAccessTokenResponse{Token: accessTokenInfo(t), Secret: secret}), nil
}

func (s *settingsService) UpdateAccessTokenRate(ctx context.Context, req *connect.Request[nagiv1.UpdateAccessTokenRateRequest]) (*connect.Response[nagiv1.UpdateAccessTokenRateResponse], error) {
	limit := req.Msg.GetMcpCallsPerMinute()
	if err := validateMCPRate(limit); err != nil {
		return nil, err
	}
	u := auth.CurrentUser(ctx)
	owner := u.ID
	if u.Role == auth.RoleAdmin {
		owner = 0
	}
	n, err := s.Q.UpdateAccessTokenRate(ctx, req.Msg.GetId(), owner, limit)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, connect.NewError(connect.CodeNotFound, i18n.New("令牌不存在"))
	}
	return connect.NewResponse(&nagiv1.UpdateAccessTokenRateResponse{}), nil
}

func (s *settingsService) RevokeAccessToken(ctx context.Context, req *connect.Request[nagiv1.RevokeAccessTokenRequest]) (*connect.Response[nagiv1.RevokeAccessTokenResponse], error) {
	u := auth.CurrentUser(ctx)
	// 先确认令牌属于自己，或者当前是管理员；别人的令牌对非管理员当作不存在。
	owned := false
	if rows, err := s.Q.ListAccessTokens(ctx, u.ID); err == nil {
		for _, t := range rows {
			owned = owned || t.ID == req.Msg.GetId()
		}
	}
	if !owned && u.Role != auth.RoleAdmin {
		return nil, connect.NewError(connect.CodeNotFound, i18n.New("令牌不存在"))
	}
	n, err := s.Q.DeleteAccessToken(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, connect.NewError(connect.CodeNotFound, i18n.New("令牌不存在"))
	}
	s.revokeDirectLinks()
	return connect.NewResponse(&nagiv1.RevokeAccessTokenResponse{}), nil
}

// ---- OAuth 授权页 ----

func (s *authService) GetOAuthRequest(ctx context.Context, req *connect.Request[nagiv1.OAuthRequest]) (*connect.Response[nagiv1.GetOAuthRequestResponse], error) {
	c, err := s.OAuth.Check(ctx, req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&nagiv1.GetOAuthRequestResponse{
		ClientName: c.Name, RedirectHost: oauth.RedirectHost(req.Msg.GetRedirectUri()), Role: auth.CurrentUser(ctx).Role,
	}), nil
}

func (s *authService) ApproveOAuth(ctx context.Context, req *connect.Request[nagiv1.ApproveOAuthRequest]) (*connect.Response[nagiv1.ApproveOAuthResponse], error) {
	m := req.Msg
	if m.GetDays() > 3650 {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("有效期不能超过 10 年"))
	}
	// 授权签发的和个人令牌一样是长期有效的凭据，同样要先做高权限确认（见 docs/mcp.md#个人访问令牌）。拒绝不用。
	// 和生成个人令牌一样只认密码或验证码做的确认，手机上的确认不算（见 docs/android.md#高权限确认和重新验证）。
	if u := auth.CurrentUser(ctx); m.GetAllow() && !(u.Elevated() && u.ElevatedBy == auth.ElevatedByPassword) {
		return nil, elevationError()
	}
	if m.GetAllow() {
		if err := validateMCPRate(m.GetMcpCallsPerMinute()); err != nil {
			return nil, err
		}
	}
	redirect, err := s.OAuth.Approve(ctx, auth.CurrentUser(ctx), m.GetRequest(), s.Auth.IssuerOf(ctx), m.GetAllow(), m.GetDays(),
		oauth.Grant{Write: m.GetAllowWrite(), Exec: m.GetAllowExec(), Node: m.GetAllowNodeExec(), Panel: m.GetAllowPanel(), MCPCallsPerMinute: m.GetMcpCallsPerMinute()})
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&nagiv1.ApproveOAuthResponse{RedirectUrl: redirect}), nil
}
