package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/release"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type nodeLogService struct{ *API }

func (s *nodeLogService) QueryNodeLogs(ctx context.Context, req *connect.Request[nagiv1.NodeLogQuery]) (*connect.Response[nagiv1.LogPage], error) {
	if !auth.CurrentUser(ctx).IsAdmin() {
		return nil, permissionDenied()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if req.Msg.GetPanelLocal() {
		if req.Msg.GetNodeId() != "" || req.Msg.GetRecentCopy() {
			return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("请选择节点"))
		}
		return s.storedLogs(ctx, req.Msg)
	}
	if req.Msg.GetNodeId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("请选择节点"))
	}
	if req.Msg.GetRecentCopy() {
		return s.storedLogs(ctx, req.Msg)
	}
	cc, err := s.logConnection(req.Msg.GetNodeId())
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	q := req.Msg.GetQuery()
	if q == nil {
		q = &nagiv1.LogQuery{}
	}
	out, err := nagiv1.NewLogServiceClient(cc).QueryLogs(ctx, q)
	if err != nil {
		return nil, s.logError(req.Msg.GetNodeId(), err)
	}
	return connect.NewResponse(out), nil
}

func (s *nodeLogService) storedLogs(ctx context.Context, req *nagiv1.NodeLogQuery) (*connect.Response[nagiv1.LogPage], error) {
	if req.GetPanelLocal() && s.Logs == nil {
		return nil, connect.NewError(connect.CodeUnavailable, i18n.New("本机日志库没有启动"))
	}
	if req.GetRecentCopy() && s.Nodes.LogCopies == nil {
		return nil, connect.NewError(connect.CodeUnavailable, i18n.New("面板近期副本没有启动"))
	}
	q := req.GetQuery()
	if q.GetAfter() > 0 && q.GetSource() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("无效的日志游标或分页大小"))
	}
	var migrations []*nagiv1.LogMigration
	if req.GetPanelLocal() {
		for _, m := range s.Logs.Migrations() {
			migrations = append(migrations, &nagiv1.LogMigration{Id: m.ID, Phase: m.Phase, Completed: m.Completed, Total: m.Total, Error: m.Error})
		}
	}
	if q.GetMigrationsOnly() {
		return connect.NewResponse(&nagiv1.LogPage{RecentCopy: req.GetRecentCopy(), Migrations: migrations}), nil
	}
	f := logstore.Filter{After: q.GetAfter(), NewestFirst: q.GetNewestFirst(), Limit: int(q.GetLimit()), Category: q.GetCategory(), Project: q.GetProject(), Object: q.GetObject(), Search: q.GetSearch(), KindPrefix: q.GetKindPrefix()}
	for _, v := range []struct {
		in  *timestamppb.Timestamp
		out *time.Time
	}{{q.GetFrom(), &f.From}, {q.GetTo(), &f.To}} {
		if v.in != nil {
			if v.in.CheckValid() != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("无效的日志时间"))
			}
			t := v.in.AsTime()
			if !time.Unix(0, t.UnixNano()).Equal(t) {
				return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("日志时间超出支持范围"))
			}
			*v.out = t
		}
	}
	var p logstore.Page
	var sourcePruned []logstore.Pruned
	var err error
	if req.GetPanelLocal() {
		p, err = s.Logs.ReadPage(ctx, f)
		if q.GetSource() != "" && p.State.Source != "" && p.State.Source != q.GetSource() {
			return nil, connect.NewError(connect.CodeFailedPrecondition, i18n.New("日志来源已变化，请从头查询；不能沿用旧游标"))
		}
	} else {
		p, sourcePruned, err = s.Nodes.LogCopies.Read(ctx, req.GetNodeId(), q.GetSource(), f)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, i18n.New("尚未收到该节点此类别的近期副本"))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	out := &nagiv1.LogPage{Source: p.State.Source, LatestSeq: p.State.Last, NextAfter: p.Next, More: p.More, RecentCopy: req.GetRecentCopy(), WriteErrors: p.State.WriteErrors, DiskBytes: p.State.DiskBytes, BudgetBytes: p.State.BudgetBytes, Migrations: migrations}
	for _, w := range p.State.Failures {
		out.WriteFailures = append(out.WriteFailures, &nagiv1.LogWriteFailure{Category: w.Category, Failed: w.Failed, Lost: w.Lost, LastError: w.LastError, LastTime: timestamppb.New(w.LastTime)})
	}
	for _, e := range p.Events {
		data, err := json.Marshal(e.Data)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		out.Entries = append(out.Entries, &nagiv1.LogEntry{Seq: e.Seq, Time: timestamppb.New(e.Time), Received: timestamppb.New(e.Received), Category: e.Category, Kind: e.Kind, Project: e.Project, Object: e.Object, DataJson: data})
	}
	for _, p := range p.State.Pruned {
		out.Pruned = append(out.Pruned, &nagiv1.LogPruned{Category: p.Category, First: p.First, Last: p.Last, Count: p.Count})
	}
	for _, p := range sourcePruned {
		out.SourcePruned = append(out.SourcePruned, &nagiv1.LogPruned{Category: p.Category, First: p.First, Last: p.Last, Count: p.Count})
	}
	return connect.NewResponse(out), nil
}

// logServiceMinVersion 是在 mesh 上提供 LogService（统一日志、图表历史、节点录制）的最低节点版本。
const logServiceMinVersion = "v0.37.0"

// outdatedNode 是旧节点没有 LogService 时的说明：面板不改走旧接口，如实提示升级。
func (a *API) outdatedNode(nodeID string) error {
	return connect.NewError(connect.CodeFailedPrecondition, i18n.Errorf("节点 %s 版本过旧，不支持此项，请升级节点", a.nodeRef(context.Background(), nodeID)))
}

// logError 把 LogService 调用的错误转给浏览器。只有节点明确不认识这个服务（Unimplemented）才说是版本过旧，
// 其他 mesh 错误原样返回，不当成旧节点。
func (a *API) logError(nodeID string, err error) error {
	if status.Code(err) == codes.Unimplemented {
		return a.outdatedNode(nodeID)
	}
	return toConnect(err)
}

// Log and metric history use each panel's authenticated mesh identity and never
// fall back to the control connection. Nodes allow trusted standbys these reads.
// Nodes that report a version without LogService fail with an explicit upgrade hint.
func (a *API) logConnection(nodeID string) (*grpc.ClientConn, error) {
	if release.Before(a.nodeVersion(nodeID), logServiceMinVersion) {
		return nil, a.outdatedNode(nodeID)
	}
	m := a.Nodes.Mesh()
	if m == nil {
		return nil, connect.NewError(connect.CodeUnavailable, i18n.New("面板 mesh 没有启动，无法查询节点日志"))
	}
	k, err := a.Nodes.NodeMeshKey(nodeID)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	cc, err := mesh.Client(m, k)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return cc, nil
}

// copiedNodeMetrics answers a chart query for an offline node from the metric
// samples in the panel's recent copy of its logs (at most 24 hours, one point
// per metrics_every_seconds), so its history before going offline stays
// visible. ok is false when the panel has no copy of this node's metrics.
func (a *API) copiedNodeMetrics(ctx context.Context, nodeID string, q *nagiv1.QueryMetricsRequest) (out *nagiv1.QueryMetricsResponse, ok bool, err error) {
	for _, ts := range []*timestamppb.Timestamp{q.GetFrom(), q.GetTo()} {
		if ts != nil && ts.CheckValid() != nil {
			return nil, true, connect.NewError(connect.CodeInvalidArgument, i18n.New("无效的统计时间范围或聚合步长"))
		}
	}
	to := time.Now()
	if q.GetTo() != nil {
		to = q.GetTo().AsTime()
	}
	from := to.Add(-time.Hour)
	if q.GetFrom() != nil {
		from = q.GetFrom().AsTime()
	}
	if !from.Before(to) || q.GetStep() < 0 || q.GetStep() > int64((30*24*time.Hour)/time.Second) {
		return nil, true, connect.NewError(connect.CodeInvalidArgument, i18n.New("无效的统计时间范围或聚合步长"))
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data := map[string][]metrics.Point{}
	res := metrics.Interval
	source := ""
	// Search skips chunks without any series under the prefix before they are decoded.
	f := logstore.Filter{Category: logstore.Metrics, KindPrefix: "sample", Search: q.GetPrefix(), From: from, To: to, Limit: 1000}
	for {
		// One page per lock: a long read must not hold up copies arriving from online nodes.
		p, _, err := a.Nodes.LogCopies.Read(ctx, nodeID, source, f)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		if err != nil {
			return nil, true, connect.NewError(connect.CodeUnavailable, err)
		}
		source = p.State.Source
		for _, e := range p.Events {
			if e.Kind != "sample" {
				continue
			}
			var s struct {
				Interval int `json:"interval_seconds"`
				Values   []struct {
					Series string  `json:"series"`
					Value  float64 `json:"value"`
				} `json:"values"`
			}
			if raw, _ := e.Data.(json.RawMessage); json.Unmarshal(raw, &s) != nil {
				continue
			}
			res = max(res, time.Duration(s.Interval)*time.Second)
			for _, v := range s.Values {
				if strings.HasPrefix(v.Series, q.GetPrefix()) && (len(q.GetNames()) == 0 || slices.Contains(q.GetNames(), v.Series)) {
					data[v.Series] = append(data[v.Series], metrics.Point{Time: e.Time.Truncate(time.Second), Value: v.Value})
				}
			}
		}
		if !p.More || len(p.Events) == 0 {
			break
		}
		f.After = p.Next
	}
	for _, points := range data {
		sort.SliceStable(points, func(i, j int) bool { return points[i].Time.Before(points[j].Time) })
	}
	data = metrics.Aggregate(data, time.Duration(q.GetStep())*time.Second, metrics.Window{Res: res, From: from, To: to})
	out = &nagiv1.QueryMetricsResponse{}
	for name, points := range data {
		ser := &nagiv1.MetricSeries{Name: name}
		for _, p := range points {
			ser.Times = append(ser.Times, p.Time.Unix())
			ser.Values = append(ser.Values, p.Value)
		}
		out.Series = append(out.Series, ser)
	}
	sort.Slice(out.Series, func(i, j int) bool { return out.Series[i].Name < out.Series[j].Name })
	return out, true, nil
}

func (a *API) queryNodeMetrics(ctx context.Context, nodeID string, q *nagiv1.QueryMetricsRequest) (*nagiv1.QueryMetricsResponse, error) {
	cc, err := a.logConnection(nodeID)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := nagiv1.NewLogServiceClient(cc).QueryMetrics(ctx, q)
	if err != nil {
		return nil, a.logError(nodeID, err)
	}
	// Nodes before names was added return the whole prefix; keep the reply the same.
	if len(q.GetNames()) > 0 {
		out.Series = slices.DeleteFunc(out.Series, func(s *nagiv1.MetricSeries) bool { return !slices.Contains(q.GetNames(), s.GetName()) })
	}
	return out, nil
}
