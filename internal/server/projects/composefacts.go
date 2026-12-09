package projects

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/proto"
)

// composeFacts 是读取项目时从 compose 解析出来的几项：有状态、不在快照范围的卷、host 网络的服务、服务和镜像。
// ok 为 false 表示 compose 解析失败（读取时照旧不显示这几项）。
type composeFacts struct {
	ok                 bool
	stateful           bool
	unmanaged, hostNet []string
	services           []string
	images             map[string]string
}

// factsCacheMax 限制缓存的条数，超过时整个清空（配置变了留下的旧条目随之丢掉）。
const factsCacheMax = 4096

// factsCache：解析 compose（compose-go 加载）占读取项目列表六成的时间，项目列表每 5 秒刷新一次，
// 每个容器还解析两遍。结果只取决于下面 key 里的输入，按输入的哈希记下，输入一样就直接用。
var factsCache = struct {
	sync.Mutex
	m map[[32]byte]composeFacts
}{m: map[[32]byte]composeFacts{}}

// loadFacts 等同于 spec.Load 以后取这几项；preserveDir 是判断保留路径用的 data/ 目录。
// 解析不受调用方取消的影响（用 Background），取消造成的失败不会被记下。
func loadFacts(cfg *nagiv1.ContainerConfig, container string, shared []*nagiv1.EnvVar, dataDir, composeProject, preserveDir string) composeFacts {
	// extends、include 会读容器目录里别的文件（面板自带的节点上它们就在本机），内容可能变，不缓存。
	if text, _ := spec.ComposeText(cfg, container); strings.Contains(text, "extends") || strings.Contains(text, "include") {
		return parseFacts(cfg, container, shared, dataDir, composeProject, preserveDir)
	}
	h := sha256.New()
	c, _ := proto.MarshalOptions{Deterministic: true}.Marshal(cfg)
	e, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&nagiv1.EnvList{Vars: shared})
	for _, s := range []string{container, dataDir, composeProject, preserveDir, string(c), string(e)} {
		h.Write([]byte(strconv.Itoa(len(s))))
		h.Write([]byte{0})
		h.Write([]byte(s))
	}
	var key [32]byte
	h.Sum(key[:0])
	factsCache.Lock()
	f, hit := factsCache.m[key]
	factsCache.Unlock()
	if hit {
		return f.clone()
	}
	f = parseFacts(cfg, container, shared, dataDir, composeProject, preserveDir)
	factsCache.Lock()
	if len(factsCache.m) >= factsCacheMax {
		clear(factsCache.m)
	}
	factsCache.m[key] = f
	factsCache.Unlock()
	return f.clone()
}

func parseFacts(cfg *nagiv1.ContainerConfig, container string, shared []*nagiv1.EnvVar, dataDir, composeProject, preserveDir string) composeFacts {
	cp, err := spec.Load(context.Background(), cfg, container, shared, dataDir, composeProject)
	if err != nil {
		return composeFacts{}
	}
	f := composeFacts{ok: true, stateful: spec.IsStateful(cfg, cp, spec.PreservePaths(cfg, cp, preserveDir)),
		unmanaged: spec.UnmanagedVolumes(cp), hostNet: spec.HostNetworkServices(cp), services: cp.ServiceNames(), images: map[string]string{}}
	for _, name := range f.services {
		f.images[name] = cp.Services[name].Image
	}
	return f
}

// clone 让调用方拿到自己的切片，改了也不影响缓存。
func (f composeFacts) clone() composeFacts {
	f.unmanaged, f.hostNet, f.services, f.images = slices.Clone(f.unmanaged), slices.Clone(f.hostNet), slices.Clone(f.services), maps.Clone(f.images)
	return f
}
