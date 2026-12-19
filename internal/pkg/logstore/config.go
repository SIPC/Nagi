package logstore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const GiB int64 = 1 << 30

// Config 是本机 logs/config.json 的配置。面板和它的内嵌节点共用一份额度。
// 修改后重启生效；包含接入的旧历史库，不包含业务库和 Docker 自己的轮换文件。
type Config struct {
	CapacityGiB              float64 `json:"capacity_gib"`
	autoCapacity             bool
	MetricsEverySeconds      int    `json:"metrics_every_seconds"`
	NodeDetails              bool   `json:"node_details"`
	ContainerRescanSeconds   int    `json:"container_rescan_seconds"`
	ContainerRetrySeconds    int    `json:"container_retry_seconds"`
	ContainerLineBytes       int    `json:"container_line_bytes"`
	TransferProgressSeconds  int    `json:"transfer_progress_seconds"`
	RecordingFlushSeconds    int    `json:"recording_flush_seconds"`
	UpgradeProgressSeconds   int    `json:"upgrade_progress_seconds"`
	FileProgressSeconds      int    `json:"file_progress_seconds"`
	DecisionQueueEntries     int    `json:"decision_queue_entries"`
	RecentCapacityMiB        int    `json:"recent_capacity_mib"`
	RecentHours              int    `json:"recent_hours"`
	CopyImportantSeconds     int    `json:"copy_important_seconds"`
	CopyOrdinarySeconds      int    `json:"copy_ordinary_seconds"`
	CopyCatchupEntries       int    `json:"copy_catchup_entries"`
	CopyCatchupKiB           int    `json:"copy_catchup_kib"`
	CopyBudgetKiBPerSecond   int    `json:"copy_budget_kib_per_second"`
	CopyBudgetEntriesPerSec  int    `json:"copy_budget_entries_per_second"`
	CopyBackoffMaxSeconds    int    `json:"copy_backoff_max_seconds"`
	CopyYieldPressurePercent int    `json:"copy_yield_pressure_percent"`
	CopyReceiveSharePercent  int    `json:"copy_receive_share_percent"`
	RuntimeLevel             string `json:"runtime_level"`
	HostJournal              bool   `json:"host_journal"`
	HostRetrySeconds         int    `json:"host_retry_seconds"`
	HostLookbackHours        int    `json:"host_lookback_hours"`
	HostSSH                  bool   `json:"host_ssh"`
	HostSudo                 bool   `json:"host_sudo"`
	HostSSHFailuresPerMinute int    `json:"host_ssh_failures_per_minute"`
	HostSSHSummarySeconds    int    `json:"host_ssh_summary_seconds"`
}

func DefaultConfig() Config {
	return Config{CapacityGiB: 5, MetricsEverySeconds: 60, NodeDetails: true, ContainerRescanSeconds: 15, ContainerRetrySeconds: 5, ContainerLineBytes: 8192, TransferProgressSeconds: 5, RecordingFlushSeconds: 5, UpgradeProgressSeconds: 1, FileProgressSeconds: 1, DecisionQueueEntries: 256, RecentCapacityMiB: 1024, RecentHours: 24, CopyImportantSeconds: 1, CopyOrdinarySeconds: 10, CopyCatchupEntries: 256, CopyCatchupKiB: 512, CopyBudgetKiBPerSecond: 1024, CopyBudgetEntriesPerSec: 2048, CopyBackoffMaxSeconds: 60, CopyYieldPressurePercent: 40, CopyReceiveSharePercent: 50, RuntimeLevel: "INFO", HostJournal: true, HostRetrySeconds: 30, HostLookbackHours: 24, HostSSHFailuresPerMinute: 100, HostSSHSummarySeconds: 10}
}

// LoadConfig 读取本机配置，不存在时用默认值；无效配置不悄悄回退。
func LoadConfig(dir string) (Config, error) {
	c := DefaultConfig()
	c.CapacityGiB = 0
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil && !os.IsNotExist(err) {
		return c, err
	}
	if err == nil {
		if err := json.Unmarshal(b, &c); err != nil {
			return c, fmt.Errorf("日志配置: %w", err)
		}
	}
	if c.CapacityGiB == 0 {
		c.autoCapacity = true
		c.CapacityGiB = 5 // 旧库保留原额度；新库在 OpenLocal 中按所在磁盘计算。
	} else if c.CapacityGiB < 0.5 || c.CapacityGiB > 10 {
		return c, fmt.Errorf("capacity_gib 必须是 0（默认）或 0.5～10 之间的数")
	}
	// 现有指标采集每 10 秒一次。这里只调日志入库频率，不改变告警采样和旧图表的统计契约。
	if c.MetricsEverySeconds < 10 || c.MetricsEverySeconds > 86400 || c.MetricsEverySeconds%10 != 0 {
		return c, fmt.Errorf("metrics_every_seconds 必须是 10～86400 范围内的 10 秒倍数")
	}
	if c.ContainerRescanSeconds < 1 || c.ContainerRescanSeconds > 3600 || c.ContainerRetrySeconds < 1 || c.ContainerRetrySeconds > 3600 {
		return c, fmt.Errorf("容器日志重扫/重试秒数必须在 1～3600 之间")
	}
	if c.ContainerLineBytes < 1024 || c.ContainerLineBytes > 8192 {
		return c, fmt.Errorf("container_line_bytes 必须在 1024～8192 之间，给 JSON 转义和记录元信息留出空间")
	}
	if c.TransferProgressSeconds < 1 || c.TransferProgressSeconds > 3600 {
		return c, fmt.Errorf("transfer_progress_seconds 必须在 1～3600 之间")
	}
	if c.RecordingFlushSeconds < 1 || c.RecordingFlushSeconds > 60 {
		return c, fmt.Errorf("recording_flush_seconds 必须在 1～60 之间")
	}
	if c.UpgradeProgressSeconds < 1 || c.UpgradeProgressSeconds > 3600 {
		return c, fmt.Errorf("upgrade_progress_seconds 必须在 1～3600 之间")
	}
	if c.FileProgressSeconds < 1 || c.FileProgressSeconds > 3600 {
		return c, fmt.Errorf("file_progress_seconds 必须在 1～3600 之间")
	}
	if c.DecisionQueueEntries < 1 || c.DecisionQueueEntries > 4096 {
		return c, fmt.Errorf("decision_queue_entries 必须在 1～4096 之间")
	}
	if c.RecentCapacityMiB < 16 || c.RecentCapacityMiB > 1024 || c.RecentHours < 1 || c.RecentHours > 24 {
		return c, fmt.Errorf("近期副本容量必须在 16～1024 MiB，保留时间在 1～24 小时")
	}
	if c.CopyImportantSeconds < 1 || c.CopyImportantSeconds > 300 || c.CopyOrdinarySeconds < 1 || c.CopyOrdinarySeconds > 300 {
		return c, fmt.Errorf("近期副本发送间隔必须在 1～300 秒")
	}
	// 追赶批量不得超过面板接收上限（256 条、约 1 MiB 含每条元数据余量）。
	if c.CopyCatchupEntries < 128 || c.CopyCatchupEntries > 256 || c.CopyCatchupKiB < 256 || c.CopyCatchupKiB > 768 {
		return c, fmt.Errorf("copy_catchup_entries 须在 128～256，copy_catchup_kib 须在 256～768")
	}
	if c.CopyBudgetKiBPerSecond < 256 || c.CopyBudgetKiBPerSecond > 65536 || c.CopyBudgetEntriesPerSec < 256 || c.CopyBudgetEntriesPerSec > 65536 {
		return c, fmt.Errorf("copy_budget_kib_per_second 与 copy_budget_entries_per_second 须在 256～65536")
	}
	if c.CopyBackoffMaxSeconds < 5 || c.CopyBackoffMaxSeconds > 600 || c.CopyYieldPressurePercent < 1 || c.CopyYieldPressurePercent > 100 || c.CopyReceiveSharePercent < 10 || c.CopyReceiveSharePercent > 90 {
		return c, fmt.Errorf("copy_backoff_max_seconds 须在 5～600，copy_yield_pressure_percent 须在 1～100，copy_receive_share_percent 须在 10～90")
	}
	if c.HostRetrySeconds < 1 || c.HostRetrySeconds > 3600 || c.HostLookbackHours < 1 || c.HostLookbackHours > 168 {
		return c, fmt.Errorf("宿主机日志重试须在 1～3600 秒，首次/缺口回看须在 1～168 小时")
	}
	if c.HostSSHFailuresPerMinute < 1 || c.HostSSHFailuresPerMinute > 1000 || c.HostSSHSummarySeconds < 1 || c.HostSSHSummarySeconds > 60 {
		return c, fmt.Errorf("SSH 失败明细每分钟须在 1～1000 条，计数保存间隔须在 1～60 秒")
	}
	c.RuntimeLevel = strings.ToUpper(c.RuntimeLevel)
	switch c.RuntimeLevel {
	case "DEBUG", "INFO", "WARN", "ERROR":
	default:
		return c, fmt.Errorf("runtime_level 必须是 DEBUG、INFO、WARN 或 ERROR")
	}
	return c, nil
}
