package docker

import (
	"context"
	"errors"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// 现有目录（见 docs/agent.md#现有目录）：找出用户自己用 docker compose 在某个目录里起的容器，
// 面板接管时先停掉、改名，接管成功再删除，失败就改回原名重新启动。

const (
	labelWorkingDir = "com.docker.compose.project.working_dir"
	labelVolume     = "com.docker.compose.volume"
)

// ComposeContainer 是 docker compose 起的一个容器。
type ComposeContainer struct {
	ID, Name, Project, Service, State string
}

// HostDirs 包括已停止容器及未挂载的本地绑定卷，避免把仍被引用的目录当成遗留数据。
func (d *Client) HostDirs(ctx context.Context) ([]string, error) {
	list, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, c := range list.Items {
		paths = append(paths, c.Labels[labelWorkingDir])
		for _, m := range c.Mounts {
			paths = append(paths, m.Source)
		}
	}
	volumes, err := d.c.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return nil, err
	}
	if len(volumes.Warnings) > 0 {
		return nil, errors.New("Docker 卷清单不完整")
	}
	for _, v := range volumes.Items {
		paths = append(paths, v.Options["device"])
	}
	return paths, nil
}

// ComposeContainersIn 返回在 dir 里用 docker compose 起的容器（看 compose 记在容器上的工作目录），包括停止的。
func (d *Client) ComposeContainersIn(ctx context.Context, dir string) ([]ComposeContainer, error) {
	list, err := d.c.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", labelWorkingDir+"="+dir),
	})
	if err != nil {
		return nil, err
	}
	var out []ComposeContainer
	for _, c := range list.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, ComposeContainer{ID: c.ID, Name: name, Project: c.Labels[labelProject], Service: c.Labels[labelService], State: string(c.State)})
	}
	return out, nil
}

// ComposeVolumes 返回 compose 项目的命名卷：compose 里的名字到 Docker 里的名字。
func (d *Client) ComposeVolumes(ctx context.Context, project string) (map[string]string, error) {
	list, err := d.c.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).Add("label", labelProject+"="+project)})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, v := range list.Items {
		if short := v.Labels[labelVolume]; short != "" {
			out[short] = v.Name
		}
	}
	return out, nil
}

// RemoveComposeVolume 删除 compose 项目里名为 short 的卷对象（不删数据：Nagi 的命名卷绑定在容器目录里）。
// 没有这个卷对象时什么都不做。还有容器（包括停止的）用着它时，Docker 拒绝删除，返回 ErrVolumeInUse 和用着它的容器名。
func (d *Client) RemoveComposeVolume(ctx context.Context, project, short string) error {
	vols, err := d.ComposeVolumes(ctx, project)
	if err != nil {
		return err
	}
	name, ok := vols[short]
	if !ok {
		return nil
	}
	if _, err := d.c.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil
		}
		if cerrdefs.IsConflict(err) {
			return &VolumeInUseError{Volume: name, Containers: d.containersUsingVolume(ctx, name)}
		}
		return err
	}
	return nil
}

// ErrVolumeInUse：卷对象还被容器用着，Docker 拒绝删除。
var ErrVolumeInUse = errors.New("卷仍被容器使用")

// VolumeInUseError 带着 Docker 里的卷名和用着它的容器（查不到时为空）。
type VolumeInUseError struct {
	Volume     string
	Containers []string
}

func (e *VolumeInUseError) Error() string { return ErrVolumeInUse.Error() + "：" + e.Volume }
func (e *VolumeInUseError) Unwrap() error { return ErrVolumeInUse }

// containersUsingVolume 返回挂着这个卷的容器名（包括停止的）。
func (d *Client) containersUsingVolume(ctx context.Context, volume string) []string {
	list, err := d.c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("volume", volume)})
	if err != nil {
		return nil
	}
	var out []string
	for _, c := range list.Items {
		if len(c.Names) > 0 {
			out = append(out, strings.TrimPrefix(c.Names[0], "/"))
		}
	}
	return out
}

// StopContainer 停止一个容器，最多等 timeout 秒再强制结束。
func (d *Client) StopContainer(ctx context.Context, id string, timeout int) error {
	_, err := d.c.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout})
	return err
}

// RenameContainer 给容器改名。
func (d *Client) RenameContainer(ctx context.Context, id, name string) error {
	_, err := d.c.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: name})
	return err
}

// RemoveStopped 删除一个已停止的容器，不删它的卷。
func (d *Client) RemoveStopped(ctx context.Context, id string) error {
	_, err := d.c.ContainerRemove(ctx, id, client.ContainerRemoveOptions{})
	return err
}
