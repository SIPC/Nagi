package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/SIPC/nagi/internal/agent/compose"
	"github.com/SIPC/nagi/internal/agent/docker"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/agent/snapshot"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/compose-spec/compose-go/v2/types"
	"google.golang.org/protobuf/proto"
)

// 部署（见 docs/agent.md#修改与部署）：面板定好新版本的配置，连同共享变量、镜像仓库认证、deploy key 一起下发；
// 节点写好容器目录里的文件、执行 compose、观察 10 秒，把镜像摘要报回面板，成功后缓存这份配置。

// DeployOptions 是部署一个容器的选项。
type DeployOptions struct {
	Pull       bool // 部署前从 git 拉取文件
	Upload     bool // 用面板上传的文件替换 data/
	PullImages bool // 部署前拉取最新的镜像
	// FilesFrom：回滚时用这个版本保存的文件替换 data/。
	FilesFrom int64
	// RestoreDataFrom：回滚并恢复数据时，把运行数据恢复到这个版本被替换之前。
	RestoreDataFrom int64
	// Previous 是容器之前部署过的版本，0 表示第一次部署。
	Previous int64
}

// DeployResult 是部署的结果。
type DeployResult struct {
	Images   map[string]string
	Commit   string
	HasFiles bool
}

// Deploy 部署一个容器：s.Version 是这次部署的版本号。容器还没放到本节点时先检查并建好目录。
func (m *Manager) Deploy(ctx context.Context, s *nagiv1.ContainerSpec, o DeployOptions, onLine func(string)) (res DeployResult, err error) {
	onLine, finish := m.taskLog("deploy", s.GetProjectId(), s.GetName(), onLine)
	defer func() { finish(err) }()
	if err := checkSpec(s); err != nil {
		return res, err
	}
	if s.GetVersion() <= 0 {
		return res, invalid("缺少版本号")
	}
	if o.Pull && o.Upload {
		return res, invalid("不能同时从 git 拉取和使用上传的文件")
	}
	l := m.lock(s.GetProjectId(), s.GetName())
	l.Lock()
	defer l.Unlock()

	if err := m.checkProjectDir(ctx, s); err != nil {
		return res, err
	}
	s = proto.Clone(s).(*nagiv1.ContainerSpec)
	cached, err := m.Get(ctx, s.GetProjectId(), s.GetName())
	filesRoot := ""
	switch {
	case err == nil:
		if cached.Spec.GetDir() != s.GetDir() {
			return res, invalid("容器目录创建后不能更改（%s）", cached.Spec.GetDir())
		}
		filesRoot = cached.FilesRoot
	case errors.Is(err, ErrNotFound):
		dir, err := m.CheckDir(ctx, s.GetDir())
		if err != nil {
			return res, err
		}
		s.Dir = dir
	default:
		return res, err
	}
	mp := containerPaths{root: s.GetDir()}
	if err := m.prepareDir(mp); err != nil {
		return res, err
	}
	if cached == nil {
		// 先缓存起来（版本号还是 0：还没部署成功），部署失败时这个容器也在本节点上。
		first := proto.Clone(s).(*nagiv1.ContainerSpec)
		first.Version, first.Images = 0, nil
		if err := m.store(ctx, first); err != nil {
			return res, err
		}
	}

	name := s.GetName()
	files := composeFiles(s)
	cp, err := spec.Validate(ctx, proto.Clone(s.GetConfig()).(*nagiv1.ContainerConfig), name, s.GetSharedEnv(), mp.dataDir(), files.ProjectName)
	if err != nil {
		return res, err
	}
	preserve := spec.PreservePaths(s.GetConfig(), cp, mp.dataDir())
	stateful := spec.IsStateful(s.GetConfig(), cp, preserve)

	// 不在空间不足时跳过部署前的恢复点继续覆盖业务数据。
	if stateful && o.Previous > 0 {
		if err := metrics.CheckDisk(mp.backupsDir(), 0); err != nil {
			return res, err
		}
	}
	// 在恢复数据、替换文件之前先检查，实际拉取时再持续检查。
	mayPull := m.mayPull(ctx, cp, s.GetImages())
	if o.PullImages || mayPull {
		if err := m.checkPull(ctx); err != nil {
			return res, err
		}
	}
	if err := writeSecrets(mp, s); err != nil {
		return res, err
	}
	rep, err := m.openRepo(ctx, s)
	if err != nil {
		return res, fmt.Errorf("打开快照仓库: %w", err)
	}
	defer rep.Close(ctx)

	if o.RestoreDataFrom > 0 {
		rep.RestoreID, err = findPreDeploy(ctx, rep, o.RestoreDataFrom)
		if err != nil {
			return res, err
		}
	}
	// 1. 有状态容器，部署前保存一份它的运行数据，回滚时可以一起恢复。
	if stateful && o.Previous > 0 {
		onLine("部署前保存数据快照")
		if _, err := m.snapshotWithPause(ctx, rep, containerLabel(s.GetProjectId(), name), snapshot.PreDeploy,
			snapshotDirs(s),
			nil, map[string]string{"container": name, "from_version": strconv.FormatInt(o.Previous, 10)}, true, onLine); err != nil {
			return res, fmt.Errorf("部署前数据快照失败，已停止部署：%w", err)
		}
	}

	var filesID string
	demand := make(snapshot.RestoreSpace)
	if o.FilesFrom > 0 {
		filesID, err = findVersionFiles(ctx, rep, o.FilesFrom)
		if err != nil {
			return res, err
		}
		if err := demand.Add(ctx, rep, filesID, []snapshot.Dir{{Name: "data", Path: mp.restoreDir()}, {Name: "data", Path: mp.dataDir()}}); err != nil {
			return res, err
		}
	}
	// 2. 回滚并恢复数据：先停止这个容器，再恢复 volumes/ 和保留路径。
	if o.RestoreDataFrom > 0 {
		sid := rep.RestoreID
		dirs := snapshotDirs(s)
		if len(preserve) == 0 {
			dirs = dirs[1:]
		} else {
			dirs = append(dirs, snapshot.Dir{Name: "data", Path: mp.restoreDir()})
		}
		if err := demand.Add(ctx, rep, sid, dirs); err != nil {
			return res, err
		}
		onLine("停止容器并恢复数据")
		if _, err := os.Stat(mp.overrideFile()); err == nil {
			if err := compose.Stop(ctx, files, onLine); err != nil {
				return res, err
			}
		}
		if err := removeSymlinks(mp.volumesDir()); err != nil {
			return res, err
		}
		if err := rep.Restore(ctx, sid, "volumes", mp.volumesDir()); err != nil {
			return res, fmt.Errorf("恢复 volumes: %w", err)
		}
		if err := restorePreserved(ctx, rep, sid, mp, preserve); err != nil {
			return res, err
		}
		// 现有目录里纳入快照的子目录（不在 data/ 里，上面的保留路径管不到）。
		var project []snapshot.Dir
		for _, d := range snapshotDirs(s) {
			if d.Existing {
				project = append(project, d)
			}
		}
		if err := restoreDirs(ctx, rep, sid, project, onLine); err != nil {
			return res, err
		}
	}

	// 3. 文件：从 git 拉取、用上传的文件，或者回滚时恢复旧版本的文件。
	if o.Pull {
		if res.Commit, err = pull(ctx, mp, s.GetConfig().GetSource(), preserve, onLine); err != nil {
			return res, err
		}
	}
	if o.Upload {
		if _, err := os.Stat(mp.uploadFiles()); err != nil {
			return res, invalid("容器 %s 没有已上传的文件，请先上传", name)
		}
		onLine("用上传的文件替换 data/")
		if err := syncDir(mp.uploadFiles(), mp.dataDir(), preserve, onLine); err != nil {
			return res, fmt.Errorf("更新文件: %w", err)
		}
		// 文件已经进了 data/，部署失败也不再保留；要重试就重新上传。
		os.RemoveAll(mp.uploadDir())
	}
	if o.FilesFrom > 0 {
		onLine("恢复版本文件")
		tmp := mp.restoreDir()
		os.RemoveAll(tmp)
		defer os.RemoveAll(tmp)
		if err := rep.Restore(ctx, filesID, "data", tmp); err != nil {
			return res, fmt.Errorf("恢复版本文件: %w", err)
		}
		if err := syncDir(tmp, mp.dataDir(), preserve, onLine); err != nil {
			return res, err
		}
	}

	// 4. 保存这个版本的文件，用来回滚。
	filesChanged := o.Pull || o.Upload || o.FilesFrom > 0
	if _, root, err := rep.CreateWithRoot(ctx, snapshot.Version, []snapshot.Dir{{Name: "data", Path: mp.dataDir()}},
		preserveIgnore(preserve), map[string]string{"container": name, "version": strconv.FormatInt(s.GetVersion(), 10)}); err != nil {
		onLine("警告：保存版本文件失败：" + err.Error())
	} else {
		res.HasFiles = true
		// 文件内容和上次部署不同（例如用户用 scp 放了新文件），也要重建挂载 data/ 的服务。
		if filesRoot != "" && filesRoot != root {
			filesChanged = true
		}
		filesRoot = root
	}

	// 5. 配置文件、叠加配置。
	if err := writeConfigFiles(mp, s.GetConfig(), name, s.GetSharedEnv()); err != nil {
		return res, err
	}
	if err := m.writeOverride(ctx, s, cp); err != nil {
		return res, err
	}

	// 6. 启动。
	onLine(fmt.Sprintf("部署容器 %s 的版本 %d", name, s.GetVersion()))
	if o.PullImages {
		onLine("拉取最新的镜像")
		if err := m.pullImages(ctx, files, onLine); err != nil {
			return res, fmt.Errorf("拉取镜像: %w", err)
		}
		m.clearImageUpdates(s.GetProjectId(), name)
	}
	// 现有目录：先停掉目录里原来用 docker compose 运行的容器，新的起不来就恢复它们。
	commit, undo := func() {}, func() {}
	if dir := s.GetConfig().GetProjectDir(); dir != "" {
		if commit, undo, err = m.takeOver(ctx, dir, files, onLine); err != nil {
			return res, err
		}
	}
	// 写 override 时查过挂载的源路径，之后还拉了镜像、接管了原来的容器，启动前再查一遍。
	if err := checkMountSources(cp, mp.root); err != nil {
		undo()
		return res, err
	}
	start := func(ctx context.Context) error {
		if err := compose.Up(ctx, files, onLine); err != nil {
			return err
		}
		if svcs := spec.DataServices(cp, mp.dataDir()); filesChanged && len(svcs) > 0 {
			onLine("文件已更新，重建容器：" + strings.Join(svcs, "、"))
			return compose.Recreate(ctx, files, svcs, onLine)
		}
		return nil
	}
	if mayPull {
		err = metrics.GuardPull(ctx, m.docker, start)
	} else {
		err = start(ctx)
	}
	if err != nil {
		undo()
		return res, err
	}
	if err := m.SyncNetworks(ctx, s.GetProjectId()); err != nil {
		onLine("警告：接入项目内网失败：" + err.Error())
	}
	if err := m.watchStart(ctx, files.ProjectName, o.Previous > 0, onLine); err != nil {
		undo()
		return res, err
	}
	commit()

	// 7. 记下镜像摘要，缓存这份配置。
	res.Images, _ = m.docker.ProjectImages(ctx, files.ProjectName)
	s.Images = res.Images
	if err := m.store(ctx, s); err != nil {
		return res, err
	}
	_ = m.nodeQ.SetContainerFilesRoot(ctx, setFilesRoot(s, filesRoot))
	for _, r := range s.GetRoutes() {
		onLine("对外开放：" + spec.RouteLabel(r))
	}
	return res, nil
}

// compose up 也可能隐式拉取。已有的固定版本允许在低空间时从本地启动。
func (m *Manager) mayPull(ctx context.Context, cp *types.Project, pins map[string]string) bool {
	for name, svc := range cp.Services {
		if svc.PullPolicy == types.PullPolicyNever {
			continue
		}
		ref := pins[name]
		if ref == "" {
			ref = svc.Image
		}
		switch svc.PullPolicy {
		case "", types.PullPolicyMissing, types.PullPolicyIfNotPresent:
			tag := ref[strings.LastIndexByte(ref, '/')+1:]
			if !strings.Contains(tag, ":") || strings.HasSuffix(tag, ":latest") {
				return true
			}
			if _, err := m.docker.ImageID(ctx, ref); err != nil {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func (m *Manager) checkPull(ctx context.Context) error {
	if root, err := m.docker.DockerRoot(ctx); err == nil && root != "" {
		return metrics.CheckBulk(root, 0)
	}
	return nil
}

func (m *Manager) needsPull(ctx context.Context, s *nagiv1.ContainerSpec) bool {
	cp, err := spec.Load(ctx, s.GetConfig(), s.GetName(), s.GetSharedEnv(), containerPaths{root: s.GetDir()}.dataDir(), composeFiles(s).ProjectName)
	if err != nil {
		return true
	}
	return m.mayPull(ctx, cp, s.GetImages())
}

func (m *Manager) up(ctx context.Context, files compose.Files, service string, mayPull bool, onLine func(string)) error {
	run := func(ctx context.Context) error {
		if service != "" {
			return compose.UpServices(ctx, files, []string{service}, onLine)
		}
		return compose.Up(ctx, files, onLine)
	}
	if mayPull {
		return metrics.GuardPull(ctx, m.docker, run)
	}
	return run(ctx)
}

func (m *Manager) pullImages(ctx context.Context, files compose.Files, onLine func(string)) error {
	return metrics.GuardPull(ctx, m.docker, func(ctx context.Context) error {
		return compose.Pull(ctx, files, onLine)
	})
}

// writeOverride 生成并写入容器的叠加配置。
func (m *Manager) writeOverride(ctx context.Context, s *nagiv1.ContainerSpec, cp *types.Project) error {
	in := overrideInput{
		proj: cp, mp: containerPaths{root: s.GetDir()}, projectID: s.GetProjectId(), container: s.GetName(), version: s.GetVersion(),
		single: spec.IsSingle(s.GetConfig()), pins: s.GetImages(), senv: spec.ServiceEnv(s.GetConfig(), s.GetName()),
		managedRestart: m.ManagedRestart != nil && m.ManagedRestart(s.GetProjectId(), s.GetName()),
		projectDir:     s.GetConfig().GetProjectDir(),
	}
	if in.single {
		if err := m.ensureProjectNetwork(ctx, s.GetProjectId()); err != nil {
			return fmt.Errorf("创建项目内网: %w", err)
		}
	} else {
		subnet, err := m.subnetFor(ctx, groupOwner(s.GetProjectId(), s.GetName()), groupSubnetBits)
		if err != nil {
			return err
		}
		in.subnet = subnet
	}
	ov, err := buildOverride(in)
	if err != nil {
		return err
	}
	return writeOverride(in.mp.overrideFile(), ov)
}

// Start 按缓存里部署过的版本重新生成配置文件和叠加配置并启动，不生成新版本，镜像固定到当时的摘要。
// 用于恢复快照后、顶替接手时（目录、网段可能变了，叠加配置要重写）。
func (m *Manager) Start(ctx context.Context, s *nagiv1.ContainerSpec, onLine func(string)) error {
	if s.GetVersion() == 0 {
		return nil
	}
	mp := containerPaths{root: s.GetDir()}
	cp, err := spec.Validate(ctx, proto.Clone(s.GetConfig()).(*nagiv1.ContainerConfig), s.GetName(), s.GetSharedEnv(), mp.dataDir(), spec.ComposeProjectName(s.GetProjectId(), s.GetName()))
	if err != nil {
		return err
	}
	if err := writeSecrets(mp, s); err != nil {
		return err
	}
	if err := writeConfigFiles(mp, s.GetConfig(), s.GetName(), s.GetSharedEnv()); err != nil {
		return err
	}
	if err := m.writeOverride(ctx, s, cp); err != nil {
		return err
	}
	if err := m.up(ctx, composeFiles(s), "", m.mayPull(ctx, cp, s.GetImages()), onLine); err != nil {
		return err
	}
	return m.SyncNetworks(ctx, s.GetProjectId())
}

// Control 手动启动、停止或重启容器，不重建容器，配置和版本都不变。容器被删掉时，启动会按当前配置建回来。
func (m *Manager) Control(ctx context.Context, projectID, container string, action nagiv1.ContainerAction, onLine func(string)) (err error) {
	onLine, finish := m.taskLog("control."+action.String(), projectID, container, onLine)
	defer func() { finish(err) }()
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return err
	}
	if c.Spec.GetVersion() == 0 {
		return invalid("容器还没有部署，请先部署")
	}
	files := composeFiles(c.Spec)
	switch action {
	case nagiv1.ContainerAction_CONTAINER_ACTION_START:
		instances, ierr := m.docker.Instances(ctx, containerLabel(projectID, container))
		if ierr != nil {
			return ierr
		}
		if len(instances) > 0 {
			err = compose.Start(ctx, files, onLine)
		} else {
			err = m.up(ctx, files, "", m.needsPull(ctx, c.Spec), onLine)
		}
	case nagiv1.ContainerAction_CONTAINER_ACTION_STOP:
		return compose.Stop(ctx, files, onLine)
	case nagiv1.ContainerAction_CONTAINER_ACTION_RESTART:
		err = compose.Restart(ctx, files, onLine)
	default:
		return invalid("操作只能是启动、停止或重启")
	}
	if err != nil {
		return err
	}
	return m.SyncNetworks(ctx, projectID)
}

// ControlService 手动启动、停止或重启容器组里的一个服务，其他服务不动。服务名要是 compose 里有的，
// 不能拿它往 docker compose 的命令行里塞参数。
func (m *Manager) ControlService(ctx context.Context, projectID, container, service string, action nagiv1.ContainerAction, onLine func(string)) (err error) {
	onLine, finish := m.taskLog("control_service."+service+"."+action.String(), projectID, container, onLine)
	defer func() { finish(err) }()
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return err
	}
	s := c.Spec
	if s.GetVersion() == 0 {
		return invalid("容器还没有部署，请先部署")
	}
	cp, err := spec.Load(ctx, s.GetConfig(), s.GetName(), s.GetSharedEnv(), containerPaths{root: s.GetDir()}.dataDir(), spec.ComposeProjectName(projectID, container))
	if err != nil {
		return err
	}
	if !slices.Contains(cp.ServiceNames(), service) {
		return invalid("容器 %s 里没有服务 %s", container, service)
	}
	files := composeFiles(s)
	switch action {
	case nagiv1.ContainerAction_CONTAINER_ACTION_START:
		instances, ierr := m.docker.Instances(ctx, containerLabel(projectID, container))
		if ierr != nil {
			return ierr
		}
		if slices.ContainsFunc(instances, func(in docker.Instance) bool { return in.Service == service }) {
			err = compose.Start(ctx, files, onLine, service)
		} else {
			cp.Services = types.Services{service: cp.Services[service]}
			err = m.up(ctx, files, service, m.mayPull(ctx, cp, s.GetImages()), onLine)
		}
	case nagiv1.ContainerAction_CONTAINER_ACTION_STOP:
		return compose.Stop(ctx, files, onLine, service)
	case nagiv1.ContainerAction_CONTAINER_ACTION_RESTART:
		err = compose.Restart(ctx, files, onLine, service)
	default:
		return invalid("操作只能是启动、停止或重启")
	}
	if err != nil {
		return err
	}
	return m.SyncNetworks(ctx, projectID)
}

// findVersionFiles 找到某个版本保存的文件（版本文件快照）。
func findVersionFiles(ctx context.Context, rep *snapshot.Repo, version int64) (string, error) {
	list, err := rep.List(ctx, snapshot.Version)
	if err != nil {
		return "", err
	}
	for _, s := range list {
		if s.Tags["version"] == strconv.FormatInt(version, 10) {
			return s.ID, nil
		}
	}
	return "", invalid("版本 %d 的文件已不在此节点上（可能已被清理，或容器已更换节点），无法回滚到该版本", version)
}

// findPreDeploy 找到某个版本被替换前保存的运行数据（部署前快照）。
func findPreDeploy(ctx context.Context, rep *snapshot.Repo, version int64) (string, error) {
	list, err := rep.List(ctx, snapshot.PreDeploy)
	if err != nil {
		return "", err
	}
	for _, s := range list { // 最新的在前
		if s.Tags["from_version"] == strconv.FormatInt(version, 10) {
			return s.ID, nil
		}
	}
	return "", invalid("没有找到版本 %d 被替换前的数据快照，无法同时恢复数据", version)
}

func preserveIgnore(preserve []string) []string {
	var out []string
	for _, p := range preserve {
		out = append(out, "/data/"+p)
	}
	return out
}
