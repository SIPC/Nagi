package alert

import (
	"slices"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/proto"
)

// 规则名（AlertRules.enabled 的键）。节点的规则在节点上设置，容器的规则在项目上设置、容器可以单独设置。
const (
	RuleMem      = "mem"
	RuleDisk     = "disk"
	RuleOffline  = "offline"
	RuleCert     = "cert"
	RuleRestart  = "restart"
	RuleErrors   = "errors"
	RuleHealth   = "health"
	RuleSnapshot = "snapshot"
	RuleBackup   = "backup"
	// CPU 和流量规则（见 docs/monitoring.md#告警）。
	RuleCPU          = "cpu"
	RuleContainerCPU = "container_cpu"
	RuleTraffic      = "traffic"
	RuleClientErrors = "4xx"
	// RuleEgress 是容器出站被拦截（见 docs/agent.md#出站限制）。
	RuleEgress = "egress"

	// v0.37.1 新增（见 docs/monitoring.md#告警）。
	RuleInode         = "inode"
	RuleNodeCert      = "node_cert"
	RuleUpgrade       = "upgrade"
	RuleLogWrite      = "logstore_write"
	RuleLogFull       = "logstore_full"
	RuleMigration     = "migration"
	RuleMeshPeer      = "mesh_peer"
	RuleMeshLoss      = "mesh_loss"
	RuleMeshRTT       = "mesh_rtt"
	RuleWitness       = "witness"
	RuleKernelStorage = "kernel_storage"
	RuleKernelOOM     = "kernel_oom"
	RuleNIC           = "nic_errors"
	RuleConntrack     = "conntrack"
	RuleClockSkew     = "clock_skew"
	RuleContainerOOM  = "container_oom"
	RuleSnapshotStale = "snapshot_stale"
	RuleBackupLag     = "backup_lag"
	RuleL4Surge       = "l4_conn_surge"
	RuleL4Active      = "l4_active"
	RuleL4Fail        = "l4_fail"
	RuleL4Bandwidth   = "l4_bandwidth"
	RuleL4Listen      = "l4_listen"
	RuleAuditVerify   = "audit_verify"
	RuleTokenExpiry   = "token_expiry"

	// v0.38.0 新增（见 docs/monitoring.md#网络和面板）：节点入站带宽和包速率突增、SYN cookie、TCP 全连接队列溢出、
	// UDP 收包异常，节点连不上面板（节点判断，面板挂了也能发），多个节点同时断开（面板判断）。
	RuleNetRxSurge       = "net_rx_surge"
	RuleNetPPSSurge      = "net_pps_surge"
	RuleSYNCookies       = "syn_cookies"
	RuleListenDrops      = "listen_drops"
	RuleUDPErrors        = "udp_errors"
	RulePanelUnreachable = "panel_unreachable"
	RuleOfflineBurst     = "offline_burst"
)

// Since038 是 v0.38.0 新增的规则。v0.37.x 的面板保存规则时检查规则名，不认识的整层拒绝；所以面板把这些规则的设置
// 单独存（见 nodes 的 alert_policy.go），alert_policy 和覆盖表里只有旧版本认识的规则，回退以后照常能改。
var Since038 = map[string]bool{RuleNetRxSurge: true, RuleNetPPSSurge: true, RuleSYNCookies: true, RuleListenDrops: true,
	RuleUDPErrors: true, RulePanelUnreachable: true, RuleOfflineBurst: true}

// SplitSince038 把一层规则分成旧版本认识的和 v0.38.0 新增的，两边都可能为 nil。
func SplitSince038(layer map[string]*nagiv1.AlertRule) (old, added map[string]*nagiv1.AlertRule) {
	for k, r := range layer {
		dst := &old
		if Since038[k] {
			dst = &added
		}
		if *dst == nil {
			*dst = map[string]*nagiv1.AlertRule{}
		}
		(*dst)[k] = r
	}
	return old, added
}

// NodeRules、ContainerRules 是旧版本（AlertRules）认识的规则。
var (
	NodeRules      = []string{RuleMem, RuleDisk, RuleOffline, RuleCert, RuleCPU}
	ContainerRules = []string{RuleRestart, RuleErrors, RuleHealth, RuleSnapshot, RuleBackup, RuleContainerCPU, RuleTraffic, RuleClientErrors, RuleEgress}
)

// Enabled 判断规则开着没有：没有写的规则开着。
func Enabled(r *nagiv1.AlertRules, rule string) bool {
	on, ok := r.GetEnabled()[rule]
	return !ok || on
}

// NodePart 只留节点的规则，ContainerPart 只留容器的规则。
func NodePart(r *nagiv1.AlertRules) *nagiv1.AlertRules {
	if r == nil {
		return nil
	}
	return &nagiv1.AlertRules{
		DiskPercent: r.GetDiskPercent(), MemPercent: r.GetMemPercent(), MemMinutes: r.GetMemMinutes(),
		CertDays: r.GetCertDays(), OfflineSeconds: r.GetOfflineSeconds(), Enabled: pick(r.GetEnabled(), NodeRules),
	}
}

func ContainerPart(r *nagiv1.AlertRules) *nagiv1.AlertRules {
	if r == nil {
		return nil
	}
	return &nagiv1.AlertRules{
		RestartCount: r.GetRestartCount(), RestartMinutes: r.GetRestartMinutes(), ErrorPercent: r.GetErrorPercent(),
		Enabled: pick(r.GetEnabled(), ContainerRules),
	}
}

func pick(m map[string]bool, keys []string) map[string]bool {
	var out map[string]bool
	for k, v := range m {
		if slices.Contains(keys, k) {
			if out == nil {
				out = map[string]bool{}
			}
			out[k] = v
		}
	}
	return out
}

// IsEmpty 判断规则全是默认值（阈值没填、开关都开着）。
func IsEmpty(r *nagiv1.AlertRules) bool {
	if r == nil {
		return true
	}
	x := proto.CloneOf(r)
	for k, v := range x.GetEnabled() {
		if v {
			delete(x.Enabled, k)
		}
	}
	return proto.Equal(x, &nagiv1.AlertRules{})
}

// CheckRules 检查阈值：百分比不超过 100。
func CheckRules(r *nagiv1.AlertRules) error {
	if r.GetDiskPercent() > 100 || r.GetMemPercent() > 100 || r.GetErrorPercent() > 100 {
		return i18n.New("百分比须在 0–100 之间")
	}
	for k := range r.GetEnabled() {
		if !slices.Contains(NodeRules, k) && !slices.Contains(ContainerRules, k) {
			return i18n.Errorf("没有告警规则 %s", k)
		}
	}
	return nil
}
