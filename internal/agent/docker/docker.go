// Package docker 通过 Docker Engine API 读取容器状态、日志和事件。
// 部署本身走 docker compose 命令（见 compose 包），这里只做读取。
package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const (
	labelProject   = "com.docker.compose.project"
	labelService   = "com.docker.compose.service"
	labelContainer = "nagi.container"
)

// ComposeLabel 是选出某个 compose 项目所有容器的标签条件。
func ComposeLabel(composeProject string) string { return labelProject + "=" + composeProject }

// Client 包装 Docker Engine API 客户端。
type Client struct {
	c *client.Client
}

// New 按环境变量（DOCKER_HOST 等）连接 Docker，并自动协商 API 版本。
func New() (*Client, error) {
	c, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{c: c}, nil
}

// Close 关闭客户端。
func (d *Client) Close() error { return d.c.Close() }

// Version 返回 Docker 引擎版本。
func (d *Client) Version(ctx context.Context) (string, error) {
	v, err := d.c.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return "", err
	}
	return v.Version, nil
}

// NetworkSubnets 返回 Docker 里所有网络已占用的网段，分配项目网段时要避开。
func (d *Client) NetworkSubnets(ctx context.Context) ([]netip.Prefix, error) {
	list, err := d.c.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, n := range list.Items {
		for _, c := range n.IPAM.Config {
			if c.Subnet.IsValid() {
				out = append(out, c.Subnet)
			}
		}
	}
	return out, nil
}

// Instance 是 Docker 里实际运行的一个容器（compose 里一个服务的一个副本）。
type Instance struct {
	ID      string
	Service string
	Image   string
	State   string
	Status  string
	Health  string
	// IPs 是容器在各个网络里的地址，键是网络名。
	IPs map[string]netip.Addr
	// Project 是 Nagi 的项目 ID（nagi.project 标签）。
	Project string
	// Container 是 Nagi 的容器名（nagi.container 标签）：单个容器的名字，或者容器组的名字。
	Container string
	// Single 表示单个容器的容器（nagi.single 标签）。
	Single  bool
	ImageID string
	// Name 是容器名（不带开头的 /）。
	Name string
	// Ports 是容器声明的 TCP 端口（镜像的 EXPOSE、compose 的 ports、expose），从小到大。
	Ports []uint16
	// UDPPorts 是容器声明的 UDP 端口，从小到大。
	UDPPorts []uint16
	// Labels 是容器的全部标签。
	Labels map[string]string
}

// ManagedInstances 列出带有 labelKey 标签（Nagi 管理）的所有容器。
func (d *Client) ManagedInstances(ctx context.Context, labelKey string) ([]Instance, error) {
	return d.listInstances(ctx, make(client.Filters).Add("label", labelKey), labelKey)
}

// ProjectInstances 列出某个 compose 项目的全部容器（包括已停止的）。
func (d *Client) ProjectInstances(ctx context.Context, composeProject string) ([]Instance, error) {
	return d.Instances(ctx, ComposeLabel(composeProject))
}

// Containers 列出带某个标签（key=value）的全部容器（包括已停止的），例如 nagi.project=<项目 ID>。
func (d *Client) Instances(ctx context.Context, label string) ([]Instance, error) {
	return d.listInstances(ctx, make(client.Filters).Add("label", label), "nagi.project")
}

func (d *Client) listInstances(ctx context.Context, filters client.Filters, projectLabel string) ([]Instance, error) {
	list, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return nil, err
	}
	out := make([]Instance, 0, len(list.Items))
	for _, c := range list.Items {
		ips := map[string]netip.Addr{}
		if c.NetworkSettings != nil {
			for name, ep := range c.NetworkSettings.Networks {
				if ep != nil && ep.IPAddress.IsValid() {
					ips[name] = ep.IPAddress
				}
			}
		}
		var ports, udpPorts []uint16
		for _, pt := range c.Ports {
			if pt.PrivatePort == 0 {
				continue
			}
			switch pt.Type {
			case "tcp":
				if !slices.Contains(ports, pt.PrivatePort) {
					ports = append(ports, pt.PrivatePort)
				}
			case "udp":
				if !slices.Contains(udpPorts, pt.PrivatePort) {
					udpPorts = append(udpPorts, pt.PrivatePort)
				}
			}
		}
		slices.Sort(ports)
		slices.Sort(udpPorts)
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, Instance{
			ID:        c.ID,
			Name:      name,
			Container: c.Labels[labelContainer],
			Single:    c.Labels["nagi.single"] == "1",
			Service:   c.Labels[labelService],
			Image:     c.Image,
			State:     string(c.State),
			Status:    c.Status,
			Health:    health(c.Health),
			IPs:       ips,
			Project:   c.Labels[projectLabel],
			ImageID:   c.ImageID,
			Ports:     ports,
			UDPPorts:  udpPorts,
			Labels:    c.Labels,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Container != out[j].Container {
			return out[i].Container < out[j].Container
		}
		return out[i].Service < out[j].Service
	})
	return out, nil
}

// health 返回健康检查状态；没有健康检查时返回空字符串。
//
// Docker 停掉健康检查（例如快照时暂停容器）时会直接把状态置为 unhealthy，恢复后要等下一次检查
// （默认 30 秒）才变回来，快照暂停不到一秒也会被当成不健康、发出告警。真正检查失败时连续失败次数
// 至少是 1，所以连续失败 0 次的 unhealthy 按上一次检查的结果算，也就是 healthy。
func health(h *container.HealthSummary) string {
	if h == nil || h.Status == container.NoHealthcheck {
		return ""
	}
	if h.Status == container.Unhealthy && h.FailingStreak == 0 {
		return string(container.Healthy)
	}
	return string(h.Status)
}

// LogLine 是一行容器日志。
type LogLine struct {
	Container string
	Service   string
	Stream    string
	Text      string
	Time      time.Time
	Truncated bool
	Bytes     int64 // 原始行字节数（含 Docker 时间前缀，不含换行），不是脱敏后的长度。
}

// Logs 读取一个容器的日志，每一行调用一次 onLine，直到结束或 ctx 取消。
func (d *Client) Logs(ctx context.Context, c Instance, tail int, follow bool, onLine func(LogLine)) error {
	info, err := d.c.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	tailStr := "all"
	if tail > 0 {
		tailStr = strconv.Itoa(tail)
	}
	rc, err := d.c.ContainerLogs(ctx, c.ID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Tail:       tailStr,
		Timestamps: true,
	})
	if err != nil {
		return err
	}
	defer rc.Close()

	// 每个流一个读取协程，返回前等它们读完，不然最后几行可能在返回之后才送出。
	var wg sync.WaitGroup
	defer wg.Wait()
	emit := func(stream string) io.Writer {
		pr, pw := io.Pipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := bufio.NewScanner(pr)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			for sc.Scan() {
				ts, text := splitTimestamp(sc.Text())
				onLine(LogLine{Service: c.Service, Stream: stream, Text: text, Time: ts})
			}
			io.Copy(io.Discard, pr)
		}()
		return pw
	}

	if info.Container.Config != nil && info.Container.Config.Tty {
		w := emit("stdout")
		_, err = io.Copy(w, rc)
		w.(*io.PipeWriter).Close()
	} else {
		stdout, stderr := emit("stdout"), emit("stderr")
		_, err = stdcopy.StdCopy(stdout, stderr, rc)
		stdout.(*io.PipeWriter).Close()
		stderr.(*io.PipeWriter).Close()
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// 开启 Timestamps 后，每行以 RFC3339Nano 时间戳加一个空格开头。
func splitTimestamp(line string) (time.Time, string) {
	ts, rest, ok := strings.Cut(line, " ")
	if !ok {
		return time.Time{}, line
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, line
	}
	return t, rest
}

// WatchProjects 监听所有 Nagi 管理的容器的事件，有变化时调用 onChange。
// 出错（例如 Docker 重启）后会自动重连，直到 ctx 取消。onStream（可以为空）在事件流断开时收到 false，
// 重新订阅后收到 true；断开期间的变化收不到，所以重新订阅后再调用一次 onChange。
func (d *Client) WatchProjects(ctx context.Context, labelKey string, onChange func(), onStream func(up bool)) {
	for first := true; ctx.Err() == nil; first = false {
		res := d.c.Events(ctx, client.EventsListOptions{
			Filters: make(client.Filters).
				Add("type", string(events.ContainerEventType)).
				Add("label", labelKey),
		})
		msgs, errs := res.Messages, res.Err
		if !first {
			streamState(onStream, true)
			onChange()
		}
	loop:
		for {
			select {
			case <-ctx.Done():
				return
			case <-msgs:
				onChange()
			case <-errs:
				streamState(onStream, false)
				break loop
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// WatchNetworkConnects 在任何容器接入网络时（包括启动、重启换了地址）调用 onConnect，直到 ctx 结束。
// 不只是 Nagi 管理的容器：出站限制要知道网桥上所有容器的地址（见 agent/egress.go）。
// onStream 和重新订阅后的那次 onConnect 同 WatchProjects。
func (d *Client) WatchNetworkConnects(ctx context.Context, onConnect func(), onStream func(up bool)) {
	for first := true; ctx.Err() == nil; first = false {
		res := d.c.Events(ctx, client.EventsListOptions{
			Filters: make(client.Filters).
				Add("type", string(events.NetworkEventType)).
				Add("event", string(events.ActionConnect)),
		})
		msgs, errs := res.Messages, res.Err
		if !first {
			streamState(onStream, true)
			onConnect()
		}
	loop:
		for {
			select {
			case <-ctx.Done():
				return
			case <-msgs:
				onConnect()
			case <-errs:
				streamState(onStream, false)
				break loop
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func streamState(f func(bool), up bool) {
	if f != nil {
		f(up)
	}
}

// Exec 是容器里一个交互式终端会话。
type Exec struct {
	c    *client.Client
	id   string
	conn client.HijackedResponse
}

// StartExec 在容器里启动一个带 TTY 的进程。
func (d *Client) StartExec(ctx context.Context, containerID string, cmd []string, cols, rows uint) (*Exec, error) {
	created, err := d.c.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd:          cmd,
		TTY:          true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		ConsoleSize:  client.ConsoleSize{Height: rows, Width: cols},
		Env:          []string{"TERM=xterm-256color"},
	})
	if err != nil {
		return nil, err
	}
	att, err := d.c.ExecAttach(ctx, created.ID, client.ExecAttachOptions{
		TTY:         true,
		ConsoleSize: client.ConsoleSize{Height: rows, Width: cols},
	})
	if err != nil {
		return nil, err
	}
	return &Exec{c: d.c, id: created.ID, conn: att.HijackedResponse}, nil
}

// HasPath 查看容器里有没有这个路径（符号链接不跟随，只要链接本身在就算有）。容器不存在等其他错误照常返回。
func (d *Client) HasPath(ctx context.Context, containerID, path string) (bool, error) {
	_, err := d.c.ContainerStatPath(ctx, containerID, client.ContainerStatPathOptions{Path: path})
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// Read 读取终端输出。
func (e *Exec) Read(p []byte) (int, error) { return e.conn.Reader.Read(p) }

// Write 写入终端输入。
func (e *Exec) Write(p []byte) (int, error) { return e.conn.Conn.Write(p) }

// Resize 调整终端大小。
func (e *Exec) Resize(ctx context.Context, cols, rows uint) error {
	_, err := e.c.ExecResize(ctx, e.id, client.ExecResizeOptions{Width: cols, Height: rows})
	return err
}

// ExitCode 返回进程的退出码。
func (e *Exec) ExitCode(ctx context.Context) int {
	r, err := e.c.ExecInspect(ctx, e.id, client.ExecInspectOptions{})
	if err != nil {
		return -1
	}
	return r.ExitCode
}

// Close 关闭终端连接。
func (e *Exec) Close() { e.conn.Close() }

// Pause 暂停带某个标签的所有正在运行的容器，返回恢复函数。用于快照时保证数据一致。
// 恢复函数可以调用多次，只有第一次生效，之后返回同样的结果：快照到时间时先恢复，函数返回时再兜底调用一次。
func (d *Client) Pause(ctx context.Context, label string) (func() error, error) {
	containers, err := d.Instances(ctx, label)
	if err != nil {
		return nil, err
	}
	var paused []string
	var once sync.Once
	var resumeErr error
	resume := func() error {
		once.Do(func() { resumeErr = d.unpause(context.WithoutCancel(ctx), paused) })
		return resumeErr
	}
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		if _, err := d.c.ContainerPause(ctx, c.ID, client.ContainerPauseOptions{}); err != nil {
			return nil, errors.Join(err, resume())
		}
		paused = append(paused, c.ID)
	}
	return resume, nil
}

// unpause 恢复暂停的容器并确认：每个容器最多试 3 次，每次限时 20 秒；恢复不了的报错，不能当作已经恢复。
// ctx 不应随调用方取消（恢复一定要做）。
func (d *Client) unpause(ctx context.Context, ids []string) error {
	var errs []error
	for _, id := range ids {
		var err error
		for i := 0; i < 3; i++ {
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, err = d.c.ContainerUnpause(c, id, client.ContainerUnpauseOptions{})
			if err == nil || strings.Contains(err.Error(), "is not paused") {
				var st client.ContainerInspectResult
				if st, err = d.c.ContainerInspect(c, id, client.ContainerInspectOptions{}); err == nil && st.Container.State != nil && st.Container.State.Paused {
					err = errors.New("容器仍处于暂停状态")
				}
			}
			cancel()
			if err == nil {
				break
			}
			time.Sleep(time.Second)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("恢复容器 %.12s 失败：%w", id, err))
		}
	}
	return errors.Join(errs...)
}

// ProjectImages 返回项目每个服务正在使用的镜像，优先用带摘要的形式（repo@sha256:...），
// 没有摘要（本地构建的镜像）时用镜像 ID。
func (d *Client) ProjectImages(ctx context.Context, composeProject string) (map[string]string, error) {
	list, err := d.c.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", ComposeLabel(composeProject)),
	})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range list.Items {
		svc := c.Labels[labelService]
		img, err := d.c.ImageInspect(ctx, c.ImageID)
		if err != nil {
			out[svc] = c.ImageID
			continue
		}
		ref := img.ID
		if len(img.RepoDigests) > 0 {
			ref = img.RepoDigests[0]
		}
		out[svc] = ref
	}
	return out, nil
}

// Stats 是一个容器的一次资源采样。
type Stats struct {
	CPUTotal    uint64 // 容器累计 CPU 时间（纳秒）
	SystemTotal uint64 // 主机累计 CPU 时间
	OnlineCPUs  uint32
	MemUsed     uint64 // 字节，不含可回收的页缓存
	MemLimit    uint64
	NetRx       uint64 // 累计字节
	NetTx       uint64
	Details     map[string]float64 // 仅实际提供的实例细分数据，缺项不补零。
}

// ContainerStats 对容器做一次资源采样（不等待，不连续输出）。
func (d *Client) ContainerStats(ctx context.Context, id string) (Stats, error) {
	res, err := d.c.ContainerStats(ctx, id, client.ContainerStatsOptions{Stream: false})
	if err != nil {
		return Stats{}, err
	}
	defer res.Body.Close()
	var s container.StatsResponse
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil {
		return Stats{}, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return Stats{}, err
	}
	// Raw leaves distinguish an explicitly measured zero from an absent
	// cgroup feature. Keep existing aggregate behavior unchanged below.
	var detail struct {
		CPU struct {
			Usage    map[string]json.RawMessage `json:"cpu_usage"`
			Throttle map[string]json.RawMessage `json:"throttling_data"`
		} `json:"cpu_stats"`
		Memory   map[string]json.RawMessage            `json:"memory_stats"`
		Pids     map[string]json.RawMessage            `json:"pids_stats"`
		Networks map[string]map[string]json.RawMessage `json:"networks"`
	}
	if err := json.Unmarshal(raw, &detail); err != nil {
		return Stats{}, err
	}
	out := Stats{
		CPUTotal:    s.CPUStats.CPUUsage.TotalUsage,
		SystemTotal: s.CPUStats.SystemUsage,
		OnlineCPUs:  s.CPUStats.OnlineCPUs,
		MemUsed:     s.MemoryStats.Usage,
		MemLimit:    s.MemoryStats.Limit,
		Details:     map[string]float64{},
	}
	selected := map[string]json.RawMessage{}
	for field, name := range map[string]string{"total_usage": "cpu_nanoseconds_total", "usage_in_usermode": "cpu_user_nanoseconds_total", "usage_in_kernelmode": "cpu_kernel_nanoseconds_total"} {
		selected[name] = detail.CPU.Usage[field]
	}
	for field, name := range map[string]string{"periods": "cpu_periods_total", "throttled_periods": "cpu_throttled_periods_total", "throttled_time": "cpu_throttled_nanoseconds_total"} {
		selected[name] = detail.CPU.Throttle[field]
	}
	selected["pids"] = detail.Pids["current"]
	selected["pids_limit"] = detail.Pids["limit"]
	for field, name := range map[string]string{"usage": "memory_usage_bytes", "max_usage": "memory_peak_bytes", "limit": "memory_limit_bytes", "failcnt": "memory_limit_hits_total"} {
		selected[name] = detail.Memory[field]
	}
	for iface, values := range detail.Networks {
		for _, field := range []string{"rx_bytes", "tx_bytes", "rx_packets", "tx_packets", "rx_errors", "tx_errors", "rx_dropped", "tx_dropped"} {
			selected["interface@"+iface+":"+field+"_total"] = values[field]
		}
	}
	for name, raw := range selected {
		if len(raw) == 0 {
			continue
		}
		var n *uint64
		if err := json.Unmarshal(raw, &n); err != nil {
			return Stats{}, err
		}
		if n != nil {
			out.Details[name] = float64(*n)
		}
	}
	for name, entries := range map[string][]container.BlkioStatEntry{"io_bytes": s.BlkioStats.IoServiceBytesRecursive,
		"io_ops": s.BlkioStats.IoServicedRecursive, "io_service_nanoseconds": s.BlkioStats.IoServiceTimeRecursive,
		"io_wait_nanoseconds": s.BlkioStats.IoWaitTimeRecursive} {
		for _, entry := range entries {
			op := strings.ToLower(entry.Op)
			if op == "read" || op == "write" {
				out.Details[fmt.Sprintf("device@%d.%d:%s_%s_total", entry.Major, entry.Minor, name, op)] = float64(entry.Value)
			}
		}
	}
	// 页缓存可以被回收，不算作占用（cgroup v2 叫 inactive_file，v1 叫 cache）。
	if c, ok := s.MemoryStats.Stats["inactive_file"]; ok && c < out.MemUsed {
		out.MemUsed -= c
	} else if c, ok := s.MemoryStats.Stats["cache"]; ok && c < out.MemUsed {
		out.MemUsed -= c
	}
	for _, n := range s.Networks {
		out.NetRx += n.RxBytes
		out.NetTx += n.TxBytes
	}
	return out, nil
}

// StartInfo 是容器的运行状态，部署后观察容器有没有起来用。
type StartInfo struct {
	State        string
	ExitCode     int
	RestartCount int
}

// StartInfo 返回容器的状态、退出码和被 Docker 自动重启的次数。
func (d *Client) StartInfo(ctx context.Context, id string) (StartInfo, error) {
	info, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return StartInfo{}, err
	}
	out := StartInfo{RestartCount: info.Container.RestartCount}
	if st := info.Container.State; st != nil {
		out.State, out.ExitCode = string(st.Status), st.ExitCode
	}
	return out, nil
}

// Runtime 是容器被 Docker 自动重启的次数和设置的资源限制。
type Runtime struct {
	RestartCount int
	MemLimit     uint64  // 字节，0 表示没有限制
	CPULimit     float64 // 核数，0 表示没有限制
}

// Runtime 读取容器的重启次数和资源限制。
// CPU 限制来自 compose 的 cpus / deploy.resources.limits.cpus（NanoCpus），或者 cpu_quota / cpu_period。
func (d *Client) Runtime(ctx context.Context, id string) (Runtime, error) {
	info, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return Runtime{}, err
	}
	out := Runtime{RestartCount: info.Container.RestartCount}
	if hc := info.Container.HostConfig; hc != nil {
		if hc.Memory > 0 {
			out.MemLimit = uint64(hc.Memory)
		}
		switch {
		case hc.NanoCPUs > 0:
			out.CPULimit = float64(hc.NanoCPUs) / 1e9
		case hc.CPUQuota > 0 && hc.CPUPeriod > 0:
			out.CPULimit = float64(hc.CPUQuota) / float64(hc.CPUPeriod)
		}
	}
	return out, nil
}

// Kill 立即结束带某个标签的所有正在运行的容器（SIGKILL）。顶替时来不及优雅停止才用。
func (d *Client) Kill(ctx context.Context, label string) error {
	containers, err := d.Instances(ctx, label)
	if err != nil {
		return err
	}
	var firstErr error
	for _, c := range containers {
		if c.State != "running" && c.State != "paused" && c.State != "restarting" {
			continue
		}
		if _, err := d.c.ContainerKill(ctx, c.ID, client.ContainerKillOptions{Signal: "KILL"}); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Running 判断带某个标签的容器里有没有正在运行的。
func (d *Client) Running(ctx context.Context, label string) (bool, error) {
	containers, err := d.Instances(ctx, label)
	if err != nil {
		return false, err
	}
	for _, c := range containers {
		if c.State == "running" || c.State == "restarting" {
			return true, nil
		}
	}
	return false, nil
}

// SetRestartPolicy 修改容器的重启策略（不重启容器）。policy 是 no、always、unless-stopped 或 on-failure。
func (d *Client) SetRestartPolicy(ctx context.Context, id, policy string, maxRetry int) error {
	_, err := d.c.ContainerUpdate(ctx, id, client.ContainerUpdateOptions{
		RestartPolicy: &container.RestartPolicy{Name: container.RestartPolicyMode(policy), MaximumRetryCount: maxRetry},
	})
	return err
}

// ExitInfo 返回已退出容器的退出码和运行开始时间。
func (d *Client) ExitInfo(ctx context.Context, id string) (exitCode int, started time.Time, err error) {
	info, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return 0, time.Time{}, err
	}
	st := info.Container.State
	if st == nil {
		return 0, time.Time{}, nil
	}
	started, _ = time.Parse(time.RFC3339Nano, st.StartedAt)
	return st.ExitCode, started, nil
}

// StartContainer 启动一个已停止的容器。
func (d *Client) StartContainer(ctx context.Context, id string) error {
	_, err := d.c.ContainerStart(ctx, id, client.ContainerStartOptions{})
	return err
}

// RepoDigests 返回本地镜像的仓库摘要（repo@sha256:...），本地构建的镜像没有。
func (d *Client) RepoDigests(ctx context.Context, imageID string) ([]string, error) {
	info, err := d.c.ImageInspect(ctx, imageID)
	if err != nil {
		return nil, err
	}
	return info.RepoDigests, nil
}

// RemoteDigest 向仓库查询镜像标签当前的摘要。只查询清单，不下载镜像，也不计入 Docker Hub 的拉取次数。
// encodedAuth 是私有仓库的登录信息（base64url 编码的 JSON），公开镜像为空。
func (d *Client) RemoteDigest(ctx context.Context, ref, encodedAuth string) (string, error) {
	res, err := d.c.DistributionInspect(ctx, ref, client.DistributionInspectOptions{EncodedRegistryAuth: encodedAuth})
	if err != nil {
		return "", err
	}
	return res.Descriptor.Digest.String(), nil
}

// Mirrors 返回 Docker 当前生效的镜像加速地址。
func (d *Client) Mirrors(ctx context.Context) ([]string, error) {
	info, err := d.c.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, err
	}
	if info.Info.RegistryConfig == nil {
		return nil, nil
	}
	return info.Info.RegistryConfig.Mirrors, nil
}

// AnonymousVolumes 返回容器用到的匿名卷的挂载位置（镜像声明了 VOLUME、compose 里又没有挂载的目录，Docker 自动建的卷）。
// 这些卷不在容器目录里，快照、备份、迁移和顶替都不包含它们。
func (d *Client) AnonymousVolumes(ctx context.Context, id string) ([]string, error) {
	info, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range info.Container.Mounts {
		if string(m.Type) == "volume" && anonymousVolume.MatchString(m.Name) {
			out = append(out, m.Destination)
		}
	}
	return out, nil
}

// anonymousVolume 是匿名卷的名字：64 位十六进制。
var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

// DiskUsage 是 docker system df 的结果。
type DiskUsage = client.DiskUsageResult

// DiskUsage 返回镜像、容器、数据卷、构建缓存的磁盘占用。
func (d *Client) DiskUsage(ctx context.Context) (DiskUsage, error) {
	return d.c.DiskUsage(ctx, client.DiskUsageOptions{Containers: true, Images: true, Volumes: true, BuildCache: true, Verbose: true})
}
