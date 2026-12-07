package docker

import (
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

// 失败原因按 Docker 29 实测的检查记录分类（distroless 镜像跑 CMD-SHELL、CMD 指向不存在的程序、超时、应用返回 1）。
func TestHealthFailure(t *testing.T) {
	cases := []struct {
		code int
		out  string
		want string
	}{
		{0, "", ""},
		{-1, `OCI runtime exec failed: exec failed: unable to start container process: exec: "/bin/sh": stat /bin/sh: no such file or directory`, HealthProbe},
		{-1, `OCI runtime exec failed: exec failed: unable to start container process: exec: "/nonexistent-probe": stat /nonexistent-probe: no such file or directory`, HealthProbe},
		{-1, "Health check exceeded timeout (1s)", HealthTimeout},
		{127, "/bin/sh: curl: not found", HealthProbe},
		{126, "/bin/sh: /probe: Permission denied", HealthProbe},
		{1, "", HealthApp},
		{2, "connection refused", HealthApp},
	}
	for _, c := range cases {
		if got := HealthFailure(c.code, c.out); got != c.want {
			t.Errorf("HealthFailure(%d, %q) = %q，应为 %q", c.code, c.out, got, c.want)
		}
	}
}

// 生效的配置按 Docker 的默认值补全，最近一次结果取日志的最后一条，NONE（关闭）算没有健康检查。
func TestHealthStatus(t *testing.T) {
	if healthStatus(&container.HealthConfig{Test: []string{"NONE"}}, nil) != nil || healthStatus(nil, nil) != nil {
		t.Fatal("关闭或没有健康检查时应为 nil")
	}
	end := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	long := make([]byte, 600)
	for i := range long {
		long[i] = 'a'
	}
	long[599] = 'z'
	got := healthStatus(&container.HealthConfig{Test: []string{"CMD", "/probe"}, Interval: 7 * time.Second, Retries: 4},
		&container.Health{FailingStreak: 2, Log: []*container.HealthcheckResult{
			{End: end.Add(-time.Minute), ExitCode: 0},
			{End: end, ExitCode: 1, Output: string(long)},
		}})
	if got.GetIntervalSeconds() != 7 || got.GetTimeoutSeconds() != 30 || got.GetRetries() != 4 || got.GetStartPeriodSeconds() != 0 ||
		got.GetFailingStreak() != 2 || !got.GetLastChecked().AsTime().Equal(end) || got.GetLastExitCode() != 1 || got.GetFailure() != HealthApp ||
		len(got.GetLastOutput()) != healthOutputMax || got.GetLastOutput()[healthOutputMax-1] != 'z' {
		t.Fatalf("健康检查状态不对：%v", got)
	}
}

func TestHealth(t *testing.T) {
	cases := []struct {
		name string
		in   *container.HealthSummary
		want string
	}{
		{"没有健康检查", nil, ""},
		{"none", &container.HealthSummary{Status: container.NoHealthcheck}, ""},
		{"启动中", &container.HealthSummary{Status: container.Starting}, "starting"},
		{"健康", &container.HealthSummary{Status: container.Healthy}, "healthy"},
		{"真的失败", &container.HealthSummary{Status: container.Unhealthy, FailingStreak: 3}, "unhealthy"},
		// 暂停又恢复后，Docker 在下一次检查前报 unhealthy，但没有失败过。
		{"暂停后还没重新检查", &container.HealthSummary{Status: container.Unhealthy}, "healthy"},
	}
	for _, c := range cases {
		if got := health(c.in); got != c.want {
			t.Errorf("%s: health() = %q，应为 %q", c.name, got, c.want)
		}
	}
}
