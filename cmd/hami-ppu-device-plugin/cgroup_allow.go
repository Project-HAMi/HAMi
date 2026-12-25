package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// CgroupAllower 对 kubepods 下容器 scope 幂等放行 PPU 字符设备 major
// （810E 实锤，2026-12-16）：containerd 1.6.x（cgroup v1 hybrid，无
// CDI）CRI 默认设备白名单不含 PPU 字符设备，device plugin 的
// DeviceMounts 只做 bind mount、不产生 devices.allow → 容器内
// open("/dev/alixpu") 恒 EPERM，ppu-smi/torch/vllm 报
// "driver is not loaded"。
//
// 2026-12-17 起随自研插件内置（--cgroup-allow，默认开），取代独立守护
// scripts/ppu-cgroup-allow.sh（该脚本降级为方式一官方插件节点的补充
// 部署环节，兼自研插件的手工兜底）。
//
// 行为：
//   - 每 2s 递归扫描 kubepods.slice 下 cri-containerd-*.scope（scope
//     嵌套于 QoS/pod slice 多级子树，故递归），逐个幂等放行；
//   - devices.list 已含首个 major 即跳过（与脚本同语义），插件重启后
//     全量重扫安全；
//   - cgroup v2 / root 不存在（BPF 设备过滤）自动跳过；
//   - devices.allow 为 cgroup 单写接口：一次 write 恰一条规则，
//     故每个 major 独立 write。
type CgroupAllower struct {
	root     string
	majors   []string
	interval time.Duration
}

func NewCgroupAllower(root string, majors []string, interval time.Duration) *CgroupAllower {
	return &CgroupAllower{root: root, majors: majors, interval: interval}
}

func (a *CgroupAllower) Run(ctx context.Context) {
	if fi, err := os.Stat(a.root); err != nil || !fi.IsDir() {
		klog.Infof("cgroup allow: root %s not present (cgroup v2 or non-kubepods layout), skipping", a.root)
		return
	}
	klog.Infof("cgroup allow: scanning %s every %s for container scopes, majors=%v", a.root, a.interval, a.majors)
	a.sweep()
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.sweep()
		}
	}
}

// sweep 递归扫描容器 scope 并逐个放行（幂等）。
func (a *CgroupAllower) sweep() {
	_ = filepath.WalkDir(a.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && isContainerScope(d.Name()) {
			a.allow(path)
		}
		return nil
	})
}

func isContainerScope(name string) bool {
	return strings.HasPrefix(name, "cri-containerd-") && strings.HasSuffix(name, ".scope")
}

// allow 幂等放行：逐个核对 devices.list，缺哪个 major 补哪个
// （仅查首个 major 会漏追加新 major——如 RDMA uverbs 231，
// 2026-12-24 实测 PPU 已放行的容器 scope 不会获得 231）。
// scope 与容器销毁并发时写失败仅记 verbose 日志（本轮丢弃，下一轮
// 扫描时该 scope 已消失，自然结束）。
func (a *CgroupAllower) allow(scope string) {
	if len(a.majors) == 0 {
		return
	}
	// devices.list 不存在（新 scope）视为空清单：全部 major 待补。
	var listStr string
	if list, err := os.ReadFile(filepath.Join(scope, "devices.list")); err == nil {
		listStr = string(list)
		// 特权容器（如 kube-proxy）devices.list 为 "a *:* rwm"，
		// 追加规则不进 list 且无意义。
		for _, line := range strings.Split(listStr, "\n") {
			if strings.HasPrefix(line, "a *:*") {
				return
			}
		}
	}
	var missing []string
	for _, m := range a.majors {
		if !listHasMajor(listStr, m) {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return
	}
	allowPath := filepath.Join(scope, "devices.allow")
	f, err := os.OpenFile(allowPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0)
	if err != nil {
		klog.V(4).Infof("cgroup allow: open %s: %v", allowPath, err)
		return
	}
	defer f.Close()
	for _, m := range missing {
		if _, err := fmt.Fprintf(f, "c %s:* rwm\n", m); err != nil {
			// scope 正被销毁（短命容器/exec），正常竞态。
			klog.V(4).Infof("cgroup allow: write %s: %v", allowPath, err)
			return
		}
	}
	klog.Infof("cgroup allow: allowed majors %v for %s", missing, filepath.Base(scope))
}

// listHasMajor 报告 devices.list 是否已含指定字符设备 major。
func listHasMajor(list, major string) bool {
	prefix := "c " + major + ":"
	for _, line := range strings.Split(list, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func parseMajors(s string) []string {
	var majors []string
	for _, m := range strings.Split(s, ",") {
		if m = strings.TrimSpace(m); m != "" {
			majors = append(majors, m)
		}
	}
	return majors
}
