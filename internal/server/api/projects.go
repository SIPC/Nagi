package api

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/projects"
	"google.golang.org/grpc/status"
)

// projectService 是浏览器调用的项目接口，实现在 projects 包里。
type projectService struct{ *API }

// toConnect 把项目操作的错误转换成 Connect 错误码。
func toConnect(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	switch {
	case errors.As(err, &ce):
		return err
	case errors.Is(err, spec.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, projects.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, projects.ErrConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, nodes.ErrOffline):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, nodes.ErrPending):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if _, ok := status.FromError(err); ok {
		return fromGRPC(err)
	}
	return err
}

func reply[T any](m *T, err error) (*connect.Response[T], error) {
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(m), nil
}

// streamOp 执行一个会输出过程的操作，把输出和结果发给浏览器。参数错误、冲突这些直接作为错误返回。
// 结果里的错误按 ctx 里的语言显示（节点直接返回的错误除外）。
func streamOp(ctx context.Context, out *connect.ServerStream[nagiv1.DeployEvent], op func(projects.Output) (int64, error)) error {
	version, err := op(func(line string) {
		_ = out.Send(&nagiv1.DeployEvent{Event: &nagiv1.DeployEvent_Output{Output: line}})
	})
	if err != nil && (errors.Is(err, spec.ErrInvalid) || errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrConflict)) {
		return toConnect(err)
	}
	// 开始前的权限检查没通过（例如回滚到特权配置要先验证身份）：作为接口的错误返回，界面据此弹出验证框后重试。
	if ce := new(connect.Error); errors.As(err, &ce) && ce.Code() == connect.CodePermissionDenied {
		return err
	}
	res := &nagiv1.DeployResult{Success: err == nil, Version: version}
	if err != nil {
		res.Error = errorText(i18n.FromContext(ctx), err)
		noteStreamError(ctx, err)
	}
	return out.Send(&nagiv1.DeployEvent{Event: &nagiv1.DeployEvent_Result{Result: res}})
}

func (s *projectService) ListProjects(ctx context.Context, req *connect.Request[nagiv1.ListProjectsRequest]) (*connect.Response[nagiv1.ListProjectsResponse], error) {
	list, err := s.Projects.List(ctx)
	if err != nil {
		return nil, err
	}
	o, err := s.Q.GetProjectOrder(ctx, auth.CurrentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	if o.Sort == "name" {
		c := nameOrder(ctx, req.Header().Get("Nagi-Sort-Locale"))
		// 名称相同时同样保留原顺序。
		slices.SortStableFunc(list, func(a, b *nagiv1.ProjectSummary) int {
			return c.CompareString(a.GetProject().GetName(), b.GetProject().GetName())
		})
	} else {
		// 默认最近创建在前；同一秒创建的保持数据库原顺序。
		slices.SortStableFunc(list, func(a, b *nagiv1.ProjectSummary) int {
			return cmp.Compare(b.GetProject().GetCreatedAt().GetSeconds(), a.GetProject().GetCreatedAt().GetSeconds())
		})
		if o.Sort == "custom" {
			orderItems(list, o.Projects, func(p *nagiv1.ProjectSummary) string { return p.GetProject().GetId() }, true)
		}
	}
	groups := listGroups(ctx, req.Header().Get("Nagi-Sort-Locale"), list, func(p *nagiv1.ProjectSummary) string { return p.GetProject().GetGroup() }, o.Sort == "custom", o.Groups)
	return reply(&nagiv1.ListProjectsResponse{Projects: list, Groups: groups}, nil)
}

func (s *projectService) CreateProject(ctx context.Context, req *connect.Request[nagiv1.CreateProjectRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	// 新建项目时，没有相应权限的设置一律用默认值（和 UpdateProjectSettings 的规则一样）。
	if st := m.GetSettings(); st != nil {
		u := auth.CurrentUser(ctx)
		if !u.Can(auth.PermAlerts) {
			st.AlertRules = nil
		}
		if !u.Can(auth.PermSnapshots) {
			st.SnapshotIntervalMinutes, st.SnapshotLimit, st.SnapshotSchedule = 0, 0, nil
			st.SnapshotBudgetMib = nil
		}
		if !u.Can(auth.PermNetwork) {
			st.InternalPorts = nil
		}
	}
	// 出站限制：没有「网络和域名」权限时只能用默认值（拦截、不放行）。
	if e := m.GetSettings().GetEgress(); e != nil && !auth.CurrentUser(ctx).Can(auth.PermNetwork) {
		clean, err := spec.CleanEgress(e)
		if err != nil {
			return nil, toConnect(err)
		}
		if !spec.EgressEqual(clean, &nagiv1.Egress{Mode: spec.EgressBlock}) {
			return nil, connect.NewError(connect.CodePermissionDenied, i18n.New("没有「网络和域名」权限，不能修改出站限制"))
		}
	}
	cr := projects.CreateRequest{Name: m.GetName(), NetworkName: m.GetNetworkName(), Settings: m.GetSettings()}
	if m.GetContainer() != nil {
		if err := s.checkOperatorConfig(ctx, "", m.GetContainerName(), m.GetContainer()); err != nil {
			return nil, err
		}
		if err := s.checkOperatorDir(ctx, m.GetNodeId(), m.GetDir()); err != nil {
			return nil, err
		}
		cr.Container = &projects.AddRequest{Name: m.GetContainerName(), Config: m.GetContainer(), NodeID: m.GetNodeId(), Dir: m.GetDir()}
	}
	p, err := s.Projects.Create(ctx, cr)
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) GetProject(ctx context.Context, req *connect.Request[nagiv1.ProjectRef]) (*connect.Response[nagiv1.ProjectSummary], error) {
	p, err := s.Projects.Get(ctx, req.Msg.GetProjectId())
	if err != nil {
		return nil, toConnect(err)
	}
	if auth.CurrentUser(ctx).Can(auth.PermBackup) && slices.ContainsFunc(p.GetProject().GetContainers(), func(c *nagiv1.Container) bool { return c.GetPendingHa() != nil }) {
		if x, err := s.loadAccess(ctx, auth.CurrentUser(ctx)); err == nil {
			s.Projects.FillPendingReplicaDirs(ctx, p.GetProject(), x.node)
		}
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) UpdateProjectSettings(ctx context.Context, req *connect.Request[nagiv1.UpdateProjectSettingsRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	// 项目设置里没有相应权限的部分（告警规则、快照、内部端口和出站限制）保持原样：这些字段在回复里本来就去掉了，
	// 界面送回来的是空的，不能当作清空。
	// 请求里不带 settings 时也一样（不带等于全部回到默认值，没有权限的部分同样要保持原样，2026-11-19-87c02b5#13）。
	if u := auth.CurrentUser(ctx); !u.IsAdmin() {
		if m.Settings == nil {
			m.Settings = &nagiv1.ProjectSettings{}
		}
		cur, err := s.Projects.Get(ctx, m.GetProjectId())
		if err != nil {
			return nil, toConnect(err)
		}
		keepSettings(u, m.Settings, cur.GetProject().GetSettings())
	}
	p, err := s.Projects.UpdateSettings(ctx, m.GetProjectId(), m.GetBaseRevision(), m.GetName(), m.GetNetworkName(), m.GetSettings())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) SaveSharedEnv(ctx context.Context, req *connect.Request[nagiv1.SaveSharedEnvRequest]) (*connect.Response[nagiv1.SaveSharedEnvResponse], error) {
	if err := s.checkOperatorSharedEnv(ctx, req.Msg.GetProjectId(), req.Msg.GetVars()); err != nil {
		return nil, err
	}
	p, affected, err := s.Projects.SaveSharedEnv(ctx, req.Msg.GetProjectId(), req.Msg.GetBaseRevision(), req.Msg.GetVars())
	return reply(&nagiv1.SaveSharedEnvResponse{Project: p, Affected: affected}, err)
}

func (s *projectService) DiscardSharedEnv(ctx context.Context, req *connect.Request[nagiv1.ProjectRevisionRef]) (*connect.Response[nagiv1.Project], error) {
	p, err := s.Projects.DiscardSharedEnv(ctx, req.Msg.GetProjectId(), req.Msg.GetBaseRevision())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) DeleteProject(ctx context.Context, req *connect.Request[nagiv1.DeleteProjectRequest]) (*connect.Response[nagiv1.DeleteProjectResponse], error) {
	m := req.Msg
	err := s.Projects.Delete(ctx, m.GetProjectId(), m.GetBaseRevision(), m.GetDeleteDir(), m.GetConfirmName())
	return reply(&nagiv1.DeleteProjectResponse{}, err)
}

func (s *projectService) AddContainer(ctx context.Context, req *connect.Request[nagiv1.AddContainerRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	if err := s.checkOperatorConfig(ctx, "", m.GetName(), m.GetConfig()); err != nil {
		return nil, err
	}
	if err := s.checkOperatorDir(ctx, m.GetNodeId(), m.GetDir()); err != nil {
		return nil, err
	}
	p, err := s.Projects.AddContainer(ctx, projects.AddRequest{ProjectID: m.GetProjectId(), Name: m.GetName(), Config: m.GetConfig(), NodeID: m.GetNodeId(), Dir: m.GetDir()})
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) DeleteContainer(ctx context.Context, req *connect.Request[nagiv1.DeleteContainerApiRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	p, err := s.Projects.DeleteContainer(ctx, m.GetProjectId(), m.GetContainer(), m.GetBaseRevision(), m.GetDeleteDir())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) SaveDraft(ctx context.Context, req *connect.Request[nagiv1.SaveDraftRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	if err := s.checkOperatorConfig(ctx, m.GetProjectId(), m.GetContainer(), m.GetConfig()); err != nil {
		return nil, err
	}
	p, err := s.Projects.SaveDraft(ctx, m.GetProjectId(), m.GetContainer(), m.GetBaseRevision(), m.GetConfig())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) DiscardDraft(ctx context.Context, req *connect.Request[nagiv1.ContainerRevisionRef]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	p, err := s.Projects.DiscardDraft(ctx, m.GetProjectId(), m.GetContainer(), m.GetBaseRevision())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) Deploy(ctx context.Context, req *connect.Request[nagiv1.DeployRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	if err := s.checkPrivilegedDeploy(ctx, m.GetProjectId(), m.GetTargets()); err != nil {
		return err
	}
	targets := make([]projects.Target, 0, len(m.GetTargets()))
	for _, t := range m.GetTargets() {
		targets = append(targets, projects.Target{Container: t.GetContainer(), BaseRevision: t.GetBaseRevision()})
	}
	o := projects.DeployOptions{
		Pull: m.GetPull(), Upload: m.GetUseUpload(), PullImages: m.GetPullImages(),
		ApplySharedEnv: m.GetApplySharedEnv(), SettingsRevision: m.GetSettingsRevision(),
	}
	return streamOp(ctx, out, func(o2 projects.Output) (int64, error) {
		return s.Projects.Deploy(ctx, m.GetProjectId(), targets, o, o2)
	})
}

func (s *projectService) ListVersions(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.ListVersionsResponse], error) {
	list, err := s.Projects.Versions(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer())
	return reply(&nagiv1.ListVersionsResponse{Versions: list}, err)
}

func (s *projectService) Rollback(ctx context.Context, req *connect.Request[nagiv1.RollbackRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return s.Projects.Rollback(ctx, m.GetProjectId(), m.GetContainer(), m.GetVersion(), m.GetRestoreData(), rollbackCheck(ctx), o)
	})
}

func (s *projectService) ListDeployments(ctx context.Context, req *connect.Request[nagiv1.ProjectRef]) (*connect.Response[nagiv1.ListDeploymentsResponse], error) {
	list, err := s.Projects.Deployments(ctx, req.Msg.GetProjectId())
	return reply(&nagiv1.ListDeploymentsResponse{Deployments: list}, err)
}

func (s *projectService) RestoreDeployment(ctx context.Context, req *connect.Request[nagiv1.RestoreDeploymentRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return s.Projects.RestoreDeployment(ctx, m.GetProjectId(), m.GetDeploymentId(), rollbackCheck(ctx), o)
	})
}

// logStream 是从节点读日志的流。
type logStream interface {
	Recv() (*nagiv1.LogLine, error)
}

// logStreamFor 向容器所在的节点打开日志流。测试里换成假的节点。
var logStreamFor = func(s *projectService, ctx context.Context, m *nagiv1.StreamLogsApiRequest) (logStream, error) {
	return s.Projects.Logs(ctx, m.GetProjectId(), m.GetContainer(), m.GetService(), m.GetTail(), m.GetFollow())
}

func (s *projectService) StreamLogs(ctx context.Context, req *connect.Request[nagiv1.StreamLogsApiRequest], out *connect.ServerStream[nagiv1.LogLine]) error {
	m := req.Msg
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 浏览器和 App 打开的日志流定时重查：踢出登录、退出手机、降权、移出项目范围之后断开；App 的令牌过期时也断开，
	// App 换新令牌重新打开（见 watchSession）。MCP 在进程内调用，没有会话，只取一段就结束。
	var stopped atomic.Pointer[error]
	if u := auth.CurrentUser(ctx); auth.SessionToken(req.Header()) != "" || u.DeviceID != "" {
		procedure := req.Spec().Procedure
		go s.watchSession(ctx, u, req.Header(), appByToken, func(cur auth.User) error {
			if !auth.Allowed(cur, procedure) {
				return errRoleChanged
			}
			return s.containerAccess(ctx, cur, m.GetProjectId(), auth.PermLogs)
		}, func(err error) {
			stopped.Store(&err)
			cancel()
		})
	}
	stream, err := logStreamFor(s, ctx, m)
	if err != nil {
		return toConnect(err)
	}
	for {
		line, err := stream.Recv()
		if err != nil {
			if p := stopped.Load(); p != nil {
				// App 的令牌要重新换取：原样返回（带 Nagi-App-Retoken），App 换新令牌后重新打开。
				if ce := new(connect.Error); errors.As(*p, &ce) {
					return ce
				}
				return connect.NewError(connect.CodePermissionDenied, *p)
			}
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return fromGRPC(err)
		}
		if err := out.Send(line); err != nil {
			return err
		}
	}
}

func (s *projectService) SaveRoute(ctx context.Context, req *connect.Request[nagiv1.SaveRouteRequest]) (*connect.Response[nagiv1.Project], error) {
	p, err := s.Projects.SaveRoute(ctx, req.Msg.GetProjectId(), req.Msg.GetRoute())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) DeleteRoute(ctx context.Context, req *connect.Request[nagiv1.DeleteRouteRequest]) (*connect.Response[nagiv1.Project], error) {
	p, err := s.Projects.DeleteRoute(ctx, req.Msg.GetProjectId(), req.Msg.GetName())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(p), nil
}

func (s *projectService) SetBackupNodes(ctx context.Context, req *connect.Request[nagiv1.SetBackupNodesRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	// 指定副本的存放位置会在节点上建目录、写数据，只有管理员能做，而且要先做高权限确认（见 docs/snapshot.md#副本的存放位置）。
	if slices.ContainsFunc(slices.Collect(maps.Values(m.GetReplicaDirs())), func(d string) bool { return strings.TrimSpace(d) != "" }) {
		u := auth.CurrentUser(ctx)
		if !u.Can(auth.PermNodeRoot) {
			return nil, connect.NewError(connect.CodePermissionDenied, i18n.New("指定副本的存放位置需要「节点终端和文件」权限"))
		}
		// 和单独修改存放位置同一条规则（访问令牌见 auth.User.ElevatedFor）。
		if !u.ElevatedFor(nagiv1connect.ProjectServiceSetBackupReplicaDirProcedure) {
			return nil, elevationError()
		}
	}
	return reply(s.Projects.SetBackupNodes(ctx, m.GetProjectId(), m.GetContainer(), m.GetBackupNodeIds(), m.GetDeleteReplica(), m.GetReplicaDirs()))
}

// SetBackupReplicaDir 修改容器在一个备份节点上的副本存放位置，把副本移过去。只有管理员能用（auth.adminWrites），
// 要先做高权限确认（elevationRequired）。开始了就做完，浏览器断开也不中断。
func (s *projectService) SetBackupReplicaDir(ctx context.Context, req *connect.Request[nagiv1.SetBackupReplicaDirRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.SetBackupReplicaDir(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId(), m.GetDir(), o)
	})
}

func (s *projectService) SetContainerAlertRules(ctx context.Context, req *connect.Request[nagiv1.SetContainerAlertRulesRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	return reply(s.Projects.SetContainerAlertRules(ctx, m.GetProjectId(), m.GetContainer(), m.GetRules()))
}

func (s *projectService) SetContainerSnapshotSchedule(ctx context.Context, req *connect.Request[nagiv1.SetContainerSnapshotScheduleRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	return reply(s.Projects.SetContainerSnapshotSchedule(ctx, m.GetProjectId(), m.GetContainer(), m.GetSchedule()))
}

func (s *projectService) SetContainerDisplayName(ctx context.Context, req *connect.Request[nagiv1.SetContainerDisplayNameRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	return reply(s.Projects.SetDisplayName(ctx, m.GetProjectId(), m.GetContainer(), m.GetDisplayName()))
}

func (s *projectService) SyncBackup(ctx context.Context, req *connect.Request[nagiv1.BackupNodeRef]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	return reply(s.Projects.SyncBackup(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId()))
}

func (s *projectService) StopBackupSync(ctx context.Context, req *connect.Request[nagiv1.BackupNodeRef]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	return reply(s.Projects.StopBackupSync(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId()))
}

func (s *projectService) ListBackupSnapshots(ctx context.Context, req *connect.Request[nagiv1.BackupNodeRef]) (*connect.Response[nagiv1.ListSnapshotsResponse], error) {
	m := req.Msg
	list, err := s.Projects.BackupSnapshots(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId())
	return reply(&nagiv1.ListSnapshotsResponse{Snapshots: list}, err)
}

func (s *projectService) RestoreFromBackup(ctx context.Context, req *connect.Request[nagiv1.RestoreFromBackupRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	// 操作员指定的目录按恢复到的节点核对。没有指定节点时由面板选，目录要在每个备份节点上都合规。
	nodes := []string{m.GetNodeId()}
	if m.GetNodeId() == "" {
		nodes = s.backupNodes(ctx, m.GetProjectId(), m.GetContainer())
	}
	for _, id := range nodes {
		if err := s.checkOperatorDir(ctx, id, m.GetDir()); err != nil {
			return err
		}
	}
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.RestoreFromBackup(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId(), m.GetSnapshotId(), m.GetDir(), o)
	})
}

// backupNodes 返回容器的备份节点，从备份恢复时容器放在其中一个上。
func (s *projectService) backupNodes(ctx context.Context, projectID, container string) []string {
	c, err := s.findContainer(ctx, projectID, container)
	if err != nil || c == nil {
		return nil
	}
	return c.GetBackupNodeIds()
}

func (s *projectService) MigrateContainer(ctx context.Context, req *connect.Request[nagiv1.MoveContainerRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	if err := s.checkOperatorDir(ctx, m.GetNodeId(), m.GetDir()); err != nil {
		return err
	}
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.Migrate(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId(), m.GetDir(), o)
	})
}

func (s *projectService) RedeployElsewhere(ctx context.Context, req *connect.Request[nagiv1.MoveContainerRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	if err := s.checkOperatorDir(ctx, m.GetNodeId(), m.GetDir()); err != nil {
		return err
	}
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.RedeployElsewhere(ctx, m.GetProjectId(), m.GetContainer(), m.GetNodeId(), m.GetDir(), o)
	})
}

func (s *projectService) SetFailover(ctx context.Context, req *connect.Request[nagiv1.SetFailoverApiRequest]) (*connect.Response[nagiv1.Project], error) {
	m := req.Msg
	if err := s.checkOperatorDir(ctx, m.GetStandbyNodeId(), m.GetStandbyDir()); err != nil {
		return nil, err
	}
	return reply(s.Projects.SetFailover(ctx, projects.SetFailoverRequest{
		ProjectID: m.GetProjectId(), Container: m.GetContainer(), StandbyNodeID: m.GetStandbyNodeId(), StandbyDir: m.GetStandbyDir(),
		WitnessNodeID: m.GetWitnessNodeId(), LeaseSeconds: m.GetLeaseSeconds(), AutoStateful: m.GetAutoStateful(), AutoFailback: m.GetAutoFailback(),
	}))
}

func (s *projectService) ClearFailover(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.Project], error) {
	return reply(s.Projects.ClearFailover(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer()))
}

func (s *projectService) ChangeWitness(ctx context.Context, req *connect.Request[nagiv1.ChangeWitnessRequest]) (*connect.Response[nagiv1.Project], error) {
	return reply(s.Projects.ChangeWitness(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer(), req.Msg.GetWitnessNodeId()))
}

func (s *projectService) ConfirmTakeover(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.Project], error) {
	return reply(s.Projects.ConfirmTakeover(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer()))
}

func (s *projectService) ConnectProject(ctx context.Context, req *connect.Request[nagiv1.ConnectProjectRequest]) (*connect.Response[nagiv1.Project], error) {
	return reply(s.Projects.Connect(ctx, req.Msg.GetProjectId(), req.Msg.GetOtherProjectId()))
}

func (s *projectService) DisconnectProject(ctx context.Context, req *connect.Request[nagiv1.ConnectProjectRequest]) (*connect.Response[nagiv1.Project], error) {
	return reply(s.Projects.Disconnect(ctx, req.Msg.GetProjectId(), req.Msg.GetOtherProjectId()))
}

func (s *projectService) ListVolumes(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.ListVolumesResponse], error) {
	out, err := s.Projects.ListVolumes(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer())
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(out), nil
}

func (s *projectService) ListVolumeFiles(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.ListVolumeFilesResponse], error) {
	agent, err := s.Projects.ContainerAgent(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer())
	if err != nil {
		return nil, toConnect(err)
	}
	out, err := agent.ListVolumeFiles(ctx, req.Msg)
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(out), nil
}

// volumeFileOp 把卷的写操作转给容器所在的节点，先做和其他写接口一样的检查（见 checkVolumeWrite）。
func (s *projectService) volumeFileOp(ctx context.Context, ref *nagiv1.VolumeFileRef, op func(nagiv1.AgentServiceClient) (*nagiv1.VolumeFileOpResponse, error)) (*connect.Response[nagiv1.VolumeFileOpResponse], error) {
	agent, err := s.volumeWriteAgent(ctx, ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return nil, err
	}
	out, err := op(agent)
	if err != nil {
		return nil, toConnect(err)
	}
	return connect.NewResponse(out), nil
}

func (s *projectService) DeleteVolumeFile(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.VolumeFileOpResponse], error) {
	return s.volumeFileOp(ctx, req.Msg, func(a nagiv1.AgentServiceClient) (*nagiv1.VolumeFileOpResponse, error) {
		return a.DeleteVolumeFile(ctx, req.Msg)
	})
}

// DeleteUnusedVolume 删除配置里已经不再使用的卷，检查和删除文件一样。旧版本的节点没有这个接口。
func (s *projectService) DeleteUnusedVolume(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.VolumeFileOpResponse], error) {
	agent, err := s.volumeWriteAgent(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer())
	if err != nil {
		return nil, err
	}
	out, err := agent.DeleteUnusedVolume(ctx, req.Msg)
	if err != nil {
		return nil, fileOpError(err)
	}
	return connect.NewResponse(out), nil
}

func (s *projectService) CreateVolumeDir(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.VolumeFileOpResponse], error) {
	return s.volumeFileOp(ctx, req.Msg, func(a nagiv1.AgentServiceClient) (*nagiv1.VolumeFileOpResponse, error) {
		return a.CreateVolumeDir(ctx, req.Msg)
	})
}

func (s *projectService) RestoreVolumeFile(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.VolumeFileOpResponse], error) {
	return s.volumeFileOp(ctx, req.Msg, func(a nagiv1.AgentServiceClient) (*nagiv1.VolumeFileOpResponse, error) {
		return a.RestoreVolumeFile(ctx, req.Msg)
	})
}

func (s *projectService) ListSnapshots(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.ListSnapshotsResponse], error) {
	return reply(s.Projects.Snapshots(ctx, req.Msg))
}

func (s *projectService) CreateSnapshot(ctx context.Context, req *connect.Request[nagiv1.ContainerRef], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.CreateSnapshot(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer(), o)
	})
}

func (s *projectService) ControlContainer(ctx context.Context, req *connect.Request[nagiv1.ControlContainerRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.ControlContainer(ctx, m.GetProjectId(), m.GetContainer(), m.GetAction(), o)
	})
}

func (s *projectService) ControlService(ctx context.Context, req *connect.Request[nagiv1.ControlServiceRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.ControlService(ctx, m.GetProjectId(), m.GetContainer(), m.GetService(), m.GetAction(), o)
	})
}

func (s *projectService) RestoreSnapshot(ctx context.Context, req *connect.Request[nagiv1.RestoreSnapshotRequest], out *connect.ServerStream[nagiv1.DeployEvent]) error {
	m := req.Msg
	return streamOp(ctx, out, func(o projects.Output) (int64, error) {
		return 0, s.Projects.RestoreSnapshot(ctx, m.GetProjectId(), m.GetContainer(), m.GetSnapshotId(), o)
	})
}

func (s *projectService) DeleteSnapshot(ctx context.Context, req *connect.Request[nagiv1.RestoreSnapshotRequest]) (*connect.Response[nagiv1.ListSnapshotsResponse], error) {
	m := req.Msg
	list, err := s.Projects.DeleteSnapshot(ctx, m.GetProjectId(), m.GetContainer(), m.GetSnapshotId())
	return reply(&nagiv1.ListSnapshotsResponse{Snapshots: list}, err)
}

func (s *projectService) GetBackupKey(ctx context.Context, req *connect.Request[nagiv1.ContainerRef]) (*connect.Response[nagiv1.GetBackupKeyResponse], error) {
	key, err := s.Projects.BackupKey(ctx, req.Msg.GetProjectId(), req.Msg.GetContainer())
	return reply(&nagiv1.GetBackupKeyResponse{Key: key}, err)
}

func (s *projectService) ListRegistries(ctx context.Context, req *connect.Request[nagiv1.ProjectRef]) (*connect.Response[nagiv1.RegistriesResponse], error) {
	list, err := s.Projects.Registries(ctx, req.Msg.GetProjectId())
	return reply(&nagiv1.RegistriesResponse{Registries: list}, err)
}

func (s *projectService) LoginRegistry(ctx context.Context, req *connect.Request[nagiv1.LoginRegistryApiRequest]) (*connect.Response[nagiv1.RegistriesResponse], error) {
	m := req.Msg
	list, err := s.Projects.LoginRegistry(ctx, m.GetProjectId(), m.GetRegistry(), m.GetUsername(), m.GetPassword())
	return reply(&nagiv1.RegistriesResponse{Registries: list}, err)
}

func (s *projectService) LogoutRegistry(ctx context.Context, req *connect.Request[nagiv1.LogoutRegistryRequest]) (*connect.Response[nagiv1.RegistriesResponse], error) {
	list, err := s.Projects.LogoutRegistry(ctx, req.Msg.GetProjectId(), req.Msg.GetRegistry())
	return reply(&nagiv1.RegistriesResponse{Registries: list}, err)
}

func (s *projectService) CheckImages(ctx context.Context, req *connect.Request[nagiv1.ProjectRef]) (*connect.Response[nagiv1.CheckImagesResponse], error) {
	list, err := s.Projects.CheckImages(ctx, req.Msg.GetProjectId())
	return reply(&nagiv1.CheckImagesResponse{Updates: list}, err)
}

// keepSettings 把成员没有权限改的项目设置换回现在的值（见 UpdateProjectSettings）。
func keepSettings(u auth.User, next, cur *nagiv1.ProjectSettings) {
	if cur == nil {
		cur = &nagiv1.ProjectSettings{}
	}
	if !u.Can(auth.PermAlerts) {
		next.AlertRules = cur.GetAlertRules()
	}
	if !u.Can(auth.PermSnapshots) {
		next.SnapshotIntervalMinutes, next.SnapshotLimit, next.SnapshotSchedule = cur.GetSnapshotIntervalMinutes(), cur.GetSnapshotLimit(), cur.GetSnapshotSchedule()
		next.SnapshotBudgetMib = cur.SnapshotBudgetMib
	}
	if !u.Can(auth.PermNetwork) {
		next.InternalPorts, next.Egress = cur.GetInternalPorts(), cur.GetEgress()
	}
}
