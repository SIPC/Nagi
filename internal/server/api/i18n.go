package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// langInterceptor 按请求头 Accept-Language 确定语言：放进 ctx（i18n.T 用），返回的错误换成这个语言的文字。
// 前端总是带上界面当前的语言。要放在拦截器的最外层，登录检查等拦截器返回的错误也要换。
type langInterceptor struct{}

func (langInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		lang := i18n.Parse(req.Header().Get("Accept-Language"))
		resp, err := next(i18n.WithLang(ctx, lang), req)
		if err == nil && lang != i18n.Zh {
			if m, ok := resp.Any().(proto.Message); ok && localizable(m.ProtoReflect(), nil) {
				localizeReply(lang, m)
			}
		}
		return resp, localizeError(lang, err)
	}
}

func (langInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (langInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		lang := i18n.Parse(conn.RequestHeader().Get("Accept-Language"))
		return localizeError(lang, next(i18n.WithLang(ctx, lang), &langConn{conn, lang}))
	}
}

// langConn 翻译流式接口发出的消息，同 WrapUnary。
type langConn struct {
	connect.StreamingHandlerConn
	lang i18n.Lang
}

func (c *langConn) Send(msg any) error {
	if m, ok := msg.(proto.Message); ok && c.lang != i18n.Zh && localizable(m.ProtoReflect(), nil) {
		localizeReply(c.lang, m)
	}
	return c.StreamingHandlerConn.Send(msg)
}

// localizedFields 是回复里由节点或面板写的说明，保存和上报的是中文，发给浏览器时翻译（见 i18n.Text）。
// 新增这类字段时在这里登记，译文登记在 i18n 的 en.go。
var localizedFields = map[protoreflect.FullName]bool{
	"nagi.v1.DeployEvent.output":          true,
	"nagi.v1.Deployment.error":            true,
	"nagi.v1.Exposure.error":              true,
	"nagi.v1.ContainerStatus.error":       true,
	"nagi.v1.NodeInfo.egress_error":       true,
	"nagi.v1.NodeInfo.shell_user_error":   true,
	"nagi.v1.NodeStorage.docker_error":    true,
	"nagi.v1.ImageDeleteResult.error":     true,
	"nagi.v1.DirectDownload.error":        true,
	"nagi.v1.DirectDownload.http_error":   true,
	"nagi.v1.DomainCert.error":            true,
	"nagi.v1.DomainEntryCheck.cert_error": true,
	"nagi.v1.TrustedPanel.last_error":     true,
	"nagi.v1.BackupStatus.last_error":     true,
	"nagi.v1.BackupStatus.retry_error":    true,
	"nagi.v1.FailoverStatus.last_error":   true,
	"nagi.v1.LogWriteFailure.last_error":  true,
	"nagi.v1.LogMigration.error":          true,
	"nagi.v1.Alert.title":                 true,
	"nagi.v1.Alert.message":               true,
	"nagi.v1.Alert.subject":               true,
	"nagi.v1.AlertBaseline.subject":       true,
	"nagi.v1.AuditEvent.error":            true,
	"nagi.v1.AuditEvent.params":           true, // 只翻译告警的标题
	"nagi.v1.ActivityEntry.detail":        true,
	"nagi.v1.AuditSink.last_error":        true,
	"nagi.v1.AuditChainStatus.reason":     true,
	"nagi.v1.HandoverItem.reason":         true,
	"nagi.v1.HandoverItem.label":          true, // 只有「告警策略」，其余是名称
	"nagi.v1.HandoverValue.summary":       true,
}

// handoverManifest 是移交清单：导出成文件、之后由新面板逐字核对，不翻译。
const handoverManifest protoreflect.FullName = "nagi.v1.HandoverManifest"

// localizable 判断 m 里有没有要翻译的字段。visit 不为 nil 时对每个这样的字段调用。
func localizable(m protoreflect.Message, visit func(protoreflect.Message, protoreflect.FieldDescriptor)) bool {
	if m.Descriptor().FullName() == handoverManifest {
		return false
	}
	found := false
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		child := func(v protoreflect.Value) { found = localizable(v.Message(), visit) || found }
		switch {
		case f.IsMap():
			if f.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool { child(v); return true })
			}
		case f.Message() != nil && f.IsList():
			for i := range v.List().Len() {
				child(v.List().Get(i))
			}
		case f.Message() != nil:
			child(v)
		case localizedFields[f.FullName()] && i18n.HasHan(v.String()):
			if found = true; visit != nil {
				visit(m, f)
			}
		}
		return visit != nil || !found
	})
	return found
}

// localizeReply 把 msg 里登记的字段换成 lang。回复里可能挂着别处共用的缓存（节点上报的状态），所以和 filterReply 一样
// 改一份副本再换回去。
func localizeReply(lang i18n.Lang, msg proto.Message) {
	c := proto.Clone(msg)
	localizable(c.ProtoReflect(), func(m protoreflect.Message, f protoreflect.FieldDescriptor) {
		m.Set(f, protoreflect.ValueOfString(localizeField(lang, m, f)))
	})
	proto.Reset(msg)
	proto.Merge(msg, c)
}

func localizeField(lang i18n.Lang, m protoreflect.Message, f protoreflect.FieldDescriptor) string {
	s := m.Get(f).String()
	switch x := m.Interface().(type) {
	case *nagiv1.DeployEvent:
		// 缩进的行是容器的日志、git 服务器的进度、路径这些别人写的内容，原样显示。
		if s[0] == ' ' || s[0] == '\t' {
			return s
		}
	case *nagiv1.HandoverItem:
		if f.Name() == "label" && x.GetKind() != "alert_policy" {
			return s
		}
	case *nagiv1.AuditEvent:
		if f.Name() != "params" {
			break
		}
		var p map[string]any
		if x.GetCategory() != audit.Alert || json.Unmarshal([]byte(s), &p) != nil {
			return s
		}
		title, _ := p["title"].(string)
		p["title"] = i18n.Text(lang, title)
		if b, err := json.Marshal(p); err == nil {
			return string(b)
		}
		return s
	}
	return i18n.Text(lang, s)
}

// requestLang 是普通 HTTP 请求（上传、终端、webhook……）的语言：查询参数 lang 优先
// （WebSocket 不能设请求头，前端打开终端时放在这里），其次是 Accept-Language。
func requestLang(r *http.Request) i18n.Lang {
	if l, ok := i18n.Match(r.URL.Query().Get("lang")); ok {
		return l
	}
	return i18n.Parse(r.Header.Get("Accept-Language"))
}

// errorText 返回给浏览器看的错误文字：节点返回的 gRPC 错误取其中的说明（节点的消息只有中文，按格式串翻译），
// Connect 错误不带错误码前缀，其余按 i18n.Localize。
func errorText(lang i18n.Lang, err error) string {
	if err == nil {
		return ""
	}
	if isStatus(err) {
		return i18n.Text(lang, status.Convert(err).Message())
	}
	if ce, ok := err.(*connect.Error); ok {
		if inner := ce.Unwrap(); inner != nil {
			return i18n.Localize(lang, inner)
		}
		return i18n.Text(lang, ce.Message())
	}
	return i18n.Localize(lang, err)
}

// localizeError 把错误的文字换成 lang，错误码、details 和 metadata 不变。
func localizeError(lang i18n.Lang, err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		msg := i18n.Localize(lang, err)
		if msg == err.Error() {
			return err
		}
		return connect.NewError(connect.CodeOf(err), errors.New(msg))
	}
	inner := ce.Unwrap()
	if inner == nil {
		return err
	}
	msg := i18n.Localize(lang, inner)
	if msg == ce.Message() {
		return err
	}
	out := connect.NewError(ce.Code(), errors.New(msg))
	for _, d := range ce.Details() {
		out.AddDetail(d)
	}
	for k, v := range ce.Meta() {
		out.Meta()[k] = v
	}
	return out
}
