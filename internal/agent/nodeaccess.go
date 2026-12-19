package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SIPC/nagi/internal/agent/auditlog"
	"github.com/SIPC/nagi/internal/agent/nodefiles"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/recording"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 节点访问：节点的终端和文件（见 docs/node-access.md）。

const (
	// maxNodeShells 是一个节点同时打开的终端数。
	maxNodeShells = 8
	// nodeShellMaxAge 是终端最长的使用时间。面板还会按没有输入输出的时长断开。
	nodeShellMaxAge = 12 * time.Hour
)

var activeNodeShells atomic.Int32

func nodeAccessFile(dataDir string) string {
	return filepath.Join(dataDir, "identity", "node-access-disabled")
}

// NodeAccessDisabled 判断节点是否在本地关闭了节点访问。每次都读文件：本地命令执行后立即生效。
func NodeAccessDisabled(dataDir string) bool {
	_, err := os.Stat(nodeAccessFile(dataDir))
	return err == nil
}

// SetNodeAccess 打开或关闭节点访问。只有节点本地命令调用：面板没有接口能改它，所以面板被攻破也打不开。
func SetNodeAccess(dataDir string, enabled bool) error {
	file := nodeAccessFile(dataDir)
	if enabled {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, nil, 0o600)
}

// nodeAccessSupported：只在 Linux 上提供。
func nodeAccessSupported() bool { return runtime.GOOS == "linux" }

func inContainer() bool {
	for _, f := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return false
}

// checkNodeAccess 是所有节点访问接口的第一步。
func (a *agent) checkNodeAccess() error {
	if !nodeAccessSupported() {
		return status.Error(codes.Unimplemented, "此节点的系统不支持节点访问")
	}
	if NodeAccessDisabled(a.cfg.DataDir) {
		return status.Error(codes.FailedPrecondition, "节点访问已关闭。请在节点上执行 nagi node access enable 开启")
	}
	return nil
}

// newNodeFiles 建节点文件的服务。Nagi 的数据目录禁止访问；面板自带的节点，面板的数据目录在上一层，也算。
func (a *agent) newNodeFiles() *nodefiles.Service {
	dirs := []string{a.cfg.DataDir}
	if a.cfg.Embedded {
		dirs = append(dirs, filepath.Dir(a.cfg.DataDir))
	}
	return &nodefiles.Service{
		Denied:  dirs,
		Managed: func() []string { return a.projects.Dirs(context.Background()) },
		// 副本可能不在数据目录里（见 replica_dirs.go），照样禁止访问：整个存放位置（还没有副本的也算）、
		// 正在移入的位置，移动用的临时目录在它们里面。存放位置被删掉或换成符号链接，之后的副本就会写到别处。
		DeniedFunc: func() []string {
			if a.replicas == nil {
				return nil
			}
			return append(a.replicas.bases(), a.replicas.roots()...)
		},
		BackupDir:  filepath.Join(a.cfg.DataDir, "file-backups"),
		StagingDir: filepath.Join(a.cfg.DataDir, "node-files-staging"),
	}
}

// nodeExecMax 是节点命令最长的执行时间，面板给的超时不会超过它。
const nodeExecMax = 10 * time.Minute

// streamWriter 把命令的输出按块发给面板。
type streamWriter struct {
	mu   sync.Mutex
	send func(*nagiv1.ExecOutput) error
	rec  *recording.Recorder
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rec.Output([]byte(strings.ReplaceAll(strings.ReplaceAll(string(p), "\r\n", "\n"), "\n", "\r\n")))
	if err := w.send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_Stdout{Stdout: append([]byte(nil), p...)}}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// NodeExec 在节点上执行一条命令（MCP 的 node_exec）。和终端共用节点访问的开关和数量上限，也记一条本地日志。
func (s *agentService) NodeExec(req *nagiv1.NodeExecRequest, stream nagiv1.AgentService_NodeExecServer) error {
	if err := s.node.checkNodeAccess(); err != nil {
		return err
	}
	if req.GetCommand() == "" {
		return status.Error(codes.InvalidArgument, "命令不能为空")
	}
	if activeNodeShells.Add(1) > maxNodeShells {
		activeNodeShells.Add(-1)
		return status.Errorf(codes.ResourceExhausted, "终端数量已达上限（%d 个），请关闭不用的终端", maxNodeShells)
	}
	defer activeNodeShells.Add(-1)
	timeout := min(time.Duration(req.GetTimeoutSeconds())*time.Second, nodeExecMax)
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(stream.Context(), timeout)
	defer cancel()
	rec, finishRecording := s.startRecording(stream, 200, 50, "", "", "node.exec")
	defer finishRecording()
	if req.GetCwd() != "" {
		rec.Output([]byte("\x1b[2m# " + req.GetCwd() + "\x1b[0m\r\n"))
	}
	rec.Output([]byte("\x1b[2m$\x1b[0m " + strings.ReplaceAll(req.GetCommand(), "\n", "\r\n") + "\r\n"))
	// 面板的记录被篡改时还能在节点上查。命令本身也记下。
	log := s.node.log.With("panel", s.panel, "user", req.GetActor())
	log.Info("在节点上执行命令", "command", req.GetCommand())
	code := runNodeCommand(ctx, req.GetCwd(), req.GetCommand(), &streamWriter{send: stream.Send, rec: rec})
	log.Info("节点命令结束", "exit_code", code)
	result := "ok"
	if code != 0 {
		result = "failed"
	}
	s.node.audit.Record(auditlog.Event{Panel: s.panel, Actor: req.GetActor(), IP: req.GetIp(), Action: "node_exec", Target: req.GetCwd(),
		Detail: fmt.Sprintf("%s（退出码 %d）", req.GetCommand(), code), Result: result})
	rec.Output([]byte(fmt.Sprintf("\r\n\x1b[2m[退出码 %d]\x1b[0m\r\n", code)))
	finishRecording()
	return stream.Send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_ExitCode{ExitCode: int32(code)}})
}

func (s *agentService) NodeShell(stream nagiv1.AgentService_NodeShellServer) error {
	if err := s.node.checkNodeAccess(); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "第一条消息必须是 start")
	}
	if activeNodeShells.Add(1) > maxNodeShells {
		activeNodeShells.Add(-1)
		return status.Errorf(codes.ResourceExhausted, "终端数量已达上限（%d 个），请关闭不用的终端", maxNodeShells)
	}
	defer activeNodeShells.Add(-1)

	size := start.GetSize()
	// 登录的用户记进审计：面板说的成员以哪个用户登录了节点。用户名不合规时原样记下（审计按字段截断），能看出有人在试。
	login := start.GetUser()
	if login == "" {
		login = "root"
	}
	ev := auditlog.Event{Panel: s.panel, Actor: start.GetActor(), IP: start.GetIp(), Target: start.GetCwd()}
	sh, err := startShell(start.GetCwd(), start.GetUser(), uint16(size.GetCols()), uint16(size.GetRows()))
	if err != nil {
		failed := ev
		failed.Action, failed.Detail, failed.Result, failed.Error = "node_shell_open", "用户 "+strconv.Quote(login), "failed", err.Error()
		s.node.audit.Record(failed)
		var unsupported errShellUserUnsupported
		var bad badShellUser
		switch {
		case errors.As(err, &unsupported):
			return status.Error(codes.FailedPrecondition, err.Error())
		case errors.As(err, &bad):
			return status.Error(codes.InvalidArgument, err.Error())
		}
		return status.Errorf(codes.Internal, "无法启动终端：%v", err)
	}
	// 面板的记录被篡改时还能在节点上查。用户名是面板说的，指纹是控制连接确认过的。
	log := s.node.log.With("panel", s.panel, "user", start.GetActor(), "login", login)
	log.Info("打开了节点终端")
	open := ev
	open.Action, open.Detail = "node_shell_open", "用户 "+login
	s.node.audit.Record(open)
	began := time.Now()
	defer func() {
		d := time.Since(began).Round(time.Second).String()
		log.Info("关闭了节点终端", "duration", d)
		ev.Action, ev.Detail = "node_shell_close", "用户 "+login+"，时长 "+d
		s.node.audit.Record(ev)
	}()
	defer sh.Close()
	rec, finishRecording := s.startRecording(stream, int(size.GetCols()), int(size.GetRows()), "", "", "node.shell")
	defer finishRecording()

	ctx, cancel := context.WithTimeout(stream.Context(), nodeShellMaxAge)
	defer cancel()
	// 对方走了、时间到了：关掉 PTY，下面的读就结束了。
	go func() {
		<-ctx.Done()
		sh.Close()
	}()
	go func() {
		defer cancel()
		for {
			in, err := stream.Recv()
			if err != nil {
				return
			}
			switch v := in.Input.(type) {
			case *nagiv1.NodeShellInput_Stdin:
				n, err := sh.Write(v.Stdin)
				rec.Input(v.Stdin[:n])
				if err != nil {
					return
				}
			case *nagiv1.NodeShellInput_Resize:
				rec.Resize(v.Resize.GetCols(), v.Resize.GetRows())
				sh.Resize(uint16(v.Resize.GetCols()), uint16(v.Resize.GetRows()))
			}
		}
	}()

	buf := make([]byte, 32*1024)
	for {
		n, err := sh.Read(buf)
		if n > 0 {
			rec.Output(buf[:n])
			if err := stream.Send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_Stdout{Stdout: append([]byte(nil), buf[:n]...)}}); err != nil {
				return err
			}
		}
		if err != nil {
			break
		}
	}
	finishRecording()
	return stream.Send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_ExitCode{ExitCode: int32(sh.Wait())}})
}

func (s *agentService) ListNodeDir(_ context.Context, req *nagiv1.NodeFileRef) (*nagiv1.ListNodeDirResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	return s.node.files.List(req.GetPath())
}

func (s *agentService) ReadNodeFile(_ context.Context, req *nagiv1.NodeFileRef) (*nagiv1.ReadNodeFileResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	return s.node.files.Read(req.GetPath())
}

func (s *agentService) WriteNodeFile(_ context.Context, req *nagiv1.WriteNodeFileRequest) (*nagiv1.WriteNodeFileResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	return s.node.files.Write(req)
}

func (s *agentService) DeleteNodeFile(ctx context.Context, req *nagiv1.DeleteNodeFileRequest) (*nagiv1.NodeFileOpResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	if req.GetRetainedIdentity() != "" {
		if err := s.checkRetained(ctx, req); err != nil {
			return nil, err
		}
	}
	if err := s.node.files.Delete(req); err != nil {
		return nil, err
	}
	return &nagiv1.NodeFileOpResponse{}, nil
}

func (s *agentService) CreateNodeDir(_ context.Context, req *nagiv1.NodeFileRef) (*nagiv1.NodeFileOpResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	if err := s.node.files.Mkdir(req.GetPath()); err != nil {
		return nil, err
	}
	return &nagiv1.NodeFileOpResponse{}, nil
}

func (s *agentService) ListNodeFileBackups(_ context.Context, req *nagiv1.NodeFileRef) (*nagiv1.ListNodeFileBackupsResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	return s.node.files.Backups(req.GetPath())
}

func (s *agentService) RestoreNodeFileBackup(_ context.Context, req *nagiv1.RestoreNodeFileBackupRequest) (*nagiv1.WriteNodeFileResponse, error) {
	if err := s.node.checkNodeAccess(); err != nil {
		return nil, err
	}
	return s.node.files.Restore(req)
}

// panelOf 返回 mesh 公钥属于哪个面板。
func (n *meshNode) panelOf(k mesh.Key) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for fp, pk := range n.panelKeys {
		if pk == k {
			return fp, true
		}
	}
	return "", false
}

// checkMeshNodeAccess 检查 mesh 上传来的节点文件请求：mesh 上有别的节点，只接受主面板。primaryGuard 只挂在控制连接上，这里要自己查。
func (s *meshService) checkMeshNodeAccess(ctx context.Context, method string) error {
	if err := s.checkMeshPanel(ctx, method); err != nil {
		return err
	}
	return s.a.checkNodeAccess()
}

// NodeFileDownload 把节点上的文件发给面板。
func (s *meshService) NodeFileDownload(req *nagiv1.NodeFileRef, stream nagiv1.MeshService_NodeFileDownloadServer) error {
	if err := s.checkMeshNodeAccess(stream.Context(), nagiv1.MeshService_NodeFileDownload_FullMethodName); err != nil {
		return err
	}
	return s.a.files.Download(stream.Context(), req.GetPath(), req.GetOffset(), req.GetLength(), stream.Send)
}

// NodeFileUpload 把面板传来的文件写到节点上。
func (s *meshService) NodeFileUpload(stream nagiv1.MeshService_NodeFileUploadServer) error {
	if err := s.checkMeshNodeAccess(stream.Context(), nagiv1.MeshService_NodeFileUpload_FullMethodName); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	ref := first.GetRef()
	if err := s.a.files.CheckUpload(ref.GetPath(), first.GetConfirmed()); err != nil {
		return err
	}
	release, err := acquireUpload()
	if err != nil {
		return err
	}
	defer release()
	pr, pw := io.Pipe()
	go func() {
		for {
			c, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				pw.CloseWithError(err)
				return
			}
			if _, err := pw.Write(c.GetData()); err != nil {
				return
			}
		}
	}()
	n, err := s.a.files.Upload(ref.GetPath(), first.GetConfirmed(), pr)
	pr.Close()
	if err != nil {
		return err
	}
	return stream.SendAndClose(&nagiv1.VolumeUploadResponse{Size: n})
}
