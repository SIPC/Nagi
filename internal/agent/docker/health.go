package docker

import (
	"context"
	"path"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/types/known/timestamppb"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// 健康检查失败的原因（HealthCheckStatus.failure）。
const (
	// HealthProbe：探针没能执行（程序或 /bin/sh 不存在、没有执行权限），是健康检查的配置问题，不是应用故障。
	HealthProbe = "probe"
	// HealthTimeout：探针超时。
	HealthTimeout = "timeout"
	// HealthApp：探针执行了，返回非 0。
	HealthApp = "app"
)

// healthOutputMax 是上报的检查输出的上限（取末尾）。
const healthOutputMax = 512

// Docker 的健康检查默认值（compose 和镜像都没写时）。
const (
	defaultHealthInterval = 30 * time.Second
	defaultHealthTimeout  = 30 * time.Second
	defaultHealthRetries  = 3
)

// HealthFailure 判断一次检查失败的原因，成功时返回空字符串。
//
// Docker 执行不了探针时（exec 失败：程序或 /bin/sh 不存在、没有执行权限）退出码记为 -1，输出是 OCI 运行时的报错；
// 超时也是 -1，输出是「Health check exceeded timeout」。CMD-SHELL 里 Shell 找不到命令、不能执行时退出码是 127、126。
// 这些都说明探针本身没跑起来，和应用返回非 0 分开。
func HealthFailure(exitCode int, output string) string {
	switch {
	case exitCode == 0:
		return ""
	case exitCode == -1 && strings.Contains(output, "exceeded timeout"):
		return HealthTimeout
	case exitCode == -1 || exitCode == 126 || exitCode == 127:
		return HealthProbe
	default:
		return HealthApp
	}
}

func seconds(d time.Duration, def time.Duration) uint32 {
	if d <= 0 {
		d = def
	}
	return uint32(d / time.Second)
}

// healthStatus 把 Docker inspect 里的健康检查配置和最近一次结果整理成上报的样子。没有健康检查时返回 nil。
func healthStatus(cfg *container.HealthConfig, h *container.Health) *nagiv1.HealthCheckStatus {
	if cfg == nil || len(cfg.Test) == 0 || cfg.Test[0] == "NONE" {
		return nil
	}
	retries := cfg.Retries
	if retries <= 0 {
		retries = defaultHealthRetries
	}
	out := &nagiv1.HealthCheckStatus{
		Test:               append([]string(nil), cfg.Test...),
		IntervalSeconds:    seconds(cfg.Interval, defaultHealthInterval),
		TimeoutSeconds:     seconds(cfg.Timeout, defaultHealthTimeout),
		Retries:            uint32(retries),
		StartPeriodSeconds: seconds(cfg.StartPeriod, 0),
	}
	if h == nil {
		return out
	}
	out.FailingStreak = int32(h.FailingStreak)
	if n := len(h.Log); n > 0 && h.Log[n-1] != nil {
		last := h.Log[n-1]
		out.LastChecked = timestamppb.New(last.End)
		out.LastExitCode = int32(last.ExitCode)
		o := strings.TrimSpace(last.Output)
		if len(o) > healthOutputMax {
			o = strings.ToValidUTF8(o[len(o)-healthOutputMax:], "")
		}
		out.LastOutput = o
		out.Failure = HealthFailure(last.ExitCode, last.Output)
	}
	return out
}

// HealthCheck 返回容器实际生效的健康检查（镜像自带的和 compose 合并以后）和最近一次的结果，没有健康检查时返回 nil。
func (d *Client) HealthCheck(ctx context.Context, id string) (*nagiv1.HealthCheckStatus, error) {
	info, err := d.c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	var cfg *container.HealthConfig
	if info.Container.Config != nil {
		cfg = info.Container.Config.Healthcheck
	}
	var h *container.Health
	if info.Container.State != nil {
		h = info.Container.State.Health
	}
	return healthStatus(cfg, h), nil
}

// probeProgram 返回健康检查要在容器里执行的程序：CMD 是第一个参数，CMD-SHELL 是 /bin/sh（Docker 在 Linux 容器里固定用它）。
// 只返回绝对路径：相对的程序名按容器的 PATH 查找，不在这里判断。
func probeProgram(test []string) string {
	if len(test) < 2 {
		return ""
	}
	switch test[0] {
	case "CMD-SHELL":
		return "/bin/sh"
	case "CMD":
		if path.IsAbs(test[1]) {
			return test[1]
		}
	}
	return ""
}

// MissingProbe 检查健康检查要执行的程序在容器里存不存在，返回不存在的路径；存在、查不了（相对路径、容器没在运行）时返回空字符串。
// 部署后提醒用：Distroless、Scratch 镜像没有 /bin/sh，CMD-SHELL 会一直失败。
func (d *Client) MissingProbe(ctx context.Context, id string, test []string) (string, error) {
	prog := probeProgram(test)
	if prog == "" {
		return "", nil
	}
	_, err := d.c.ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: prog})
	if cerrdefs.IsNotFound(err) {
		return prog, nil
	}
	return "", err
}
