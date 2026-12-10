//go:build linux

package metrics

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// readCPU 返回 /proc/stat 里累计的 CPU 总时间和空闲时间（单位：jiffies）。
func readCPU() (total, idle uint64, ok bool) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0, false
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i, v := range fields[1:] {
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle、iowait
			idle += n
		}
	}
	return total, idle, true
}

// readMem 返回内存总量和可用量（字节）。
func readMem() (total, available uint64, ok bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			available = n * 1024
		}
	}
	return total, available, total > 0
}

// DiskSpace 返回 path 所在文件系统的总量和可用量（字节），读不到时都是 0。
func DiskSpace(path string) (total, free int64) {
	t, f, _ := readDisk(path)
	return int64(t), int64(f)
}

// DiskInodes 返回 path 所在文件系统的 inode 总数和剩余数。读不到、或者文件系统不限制 inode 个数（例如 btrfs 报 0）时都是 0。
func DiskInodes(path string) (total, free int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	return int64(st.Files), int64(st.Ffree)
}

// readDisk 返回 path 所在文件系统的总量和可用量（字节）。
func readDisk(path string) (total, free uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	return st.Blocks * uint64(st.Bsize), st.Bavail * uint64(st.Bsize), true
}

// mountOf 返回 path 所在的挂载点：/proc/self/mountinfo 里是 path 前缀的最长的挂载点。
func mountOf(path string) string {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	best := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		mp := unescapeMount(fields[4])
		if (path == mp || mp == "/" || strings.HasPrefix(path, mp+"/")) && len(mp) > len(best) {
			best = mp
		}
	}
	return best
}

// readMounts 返回当前的挂载列表。
func readMounts() []mountEntry {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	defer f.Close()
	return parseMountInfo(f)
}

// readDiskIO 返回各块物理磁盘的累计读写。物理盘是 /sys/block 下有 device 的（sda、nvme0n1、vda，iSCSI 盘也是），
// 没有的是 device-mapper、md、loop、zram 这些叠加或内存里的设备。
func readDiskIO() (map[string]diskIO, bool) {
	f, err := os.Open("/proc/diskstats")
	if err != nil {
		return nil, false
	}
	defer f.Close()
	return parseDiskstats(f, func(name string) bool {
		_, err := os.Stat("/sys/block/" + strings.ReplaceAll(name, "/", "!") + "/device")
		return err == nil
	}), true
}

// readNet 返回物理网卡累计收的字节数、发的字节数和收的包数，不算回环、Docker 网桥、容器虚拟网卡和 WireGuard。
func readNet() (rx, tx, rxPackets uint64, ok bool) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return 0, 0, 0, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "wg") || strings.HasPrefix(name, "nagi") {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(fields[0], 10, 64)
		p, _ := strconv.ParseUint(fields[1], 10, 64)
		t, _ := strconv.ParseUint(fields[8], 10, 64)
		rx += r
		rxPackets += p
		tx += t
	}
	return rx, tx, rxPackets, true
}
