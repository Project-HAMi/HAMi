package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	dpapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

// manager 周期枚举卡与 MIG 实例，为每种出现的资源规格维护一个 device plugin server。
//
// 两种运行模式：
//   - 补位模式（默认）：只上报 MIG 资源（与 ack-ppu-device-plugin 并存）；
//   - 接管模式（--report-whole-cards）：整卡 + MIG 全量上报，
//     MIG 已切的卡从整卡清单剔除（消除整卡/MIG 混布冲突），替代 ack 插件。
type manager struct {
	enumerator       *Enumerator
	prefix           string
	devDirPath       string
	interval         time.Duration
	reportWholeCards bool

	servers map[string]*server
}

func (m *manager) run(ctx context.Context) {
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	m.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.reconcile(ctx)
		}
	}
}

// reconcile 枚举并维护各资源 server。
// 枚举失败时保留上次清单，避免 ppu-smi 抖动导致资源清零。
func (m *manager) reconcile(ctx context.Context) {
	cards, err := m.enumerator.ListCards(ctx)
	if err != nil {
		klog.Errorf("enumerate cards: %v, keeping %d known instance(s)", err, m.totalInstances())
		return
	}
	ciByPPU := map[int][]MigComputeInstance{}
	if cis, err := m.enumerator.ListComputeInstances(ctx); err != nil {
		klog.Warningf("enumerate compute instances: %v, MIG GI/CI env will be omitted this round", err)
	} else {
		ciByPPU = GroupByPPU(cis)
	}

	byResource := map[string][]DeviceInstance{}
	for i := range cards {
		card := cards[i]
		if len(card.MIGs) == 0 {
			if m.reportWholeCards {
				byResource[(DeviceInstance{Card: card}).ResourceName(m.prefix)] = append(
					byResource[(DeviceInstance{Card: card}).ResourceName(m.prefix)], DeviceInstance{Card: card})
			}
			continue
		}
		cis := ciByPPU[card.PPU]
		for j := range card.MIGs {
			mig := card.MIGs[j]
			if !ValidMigSpec(mig.Spec) {
				// 容器内厂商 ppu-smi 无法解析 profile（"Not Found"）。
				// 跳过 MIG 资源注册，但 card.MIGs 非空保证该卡不会注册整卡——
				// 防止 MIG Enabled 卡被当整卡分配（SAIL 整卡上下文失败）。
				klog.Warningf("card %d MIG device %d profile unresolvable (%q); skip MIG resource registration, whole-card registration suppressed",
					card.PPU, mig.DevIdx, mig.Spec)
				continue
			}
			inst := DeviceInstance{Card: card, MIG: &card.MIGs[j], GIID: -1}
			// lci 输出与 -L 的 MIG 实例按序对齐（同源驱动枚举，实测一致）。
			if j < len(cis) && cis[j].Spec == card.MIGs[j].Spec {
				inst.GIID = cis[j].GIID
				inst.CIID = cis[j].CIID
			} else {
				klog.Warningf("card %d MIG instance %d: lci alignment missing, omitting PPU_MIG_VISIBLE_DEVICES", card.PPU, j)
			}
			res := inst.ResourceName(m.prefix)
			byResource[res] = append(byResource[res], inst)
		}
	}

	for resName, insts := range byResource {
		if srv, ok := m.servers[resName]; ok {
			srv.Update(insts)
			continue
		}
		srv := newServer(resName, m.devDirPath, insts)
		if err := srv.Serve(ctx); err != nil {
			klog.Errorf("serve %s: %v", resName, err)
			srv.Stop()
			continue
		}
		m.servers[resName] = srv
	}
	for resName, srv := range m.servers {
		if _, ok := byResource[resName]; !ok {
			klog.Infof("resource %s no longer present, zeroing", resName)
			srv.Update(nil)
		}
	}
}

func (m *manager) totalInstances() int {
	total := 0
	for _, srv := range m.servers {
		total += srv.instanceCount()
	}
	return total
}

func (m *manager) shutdown() {
	for name, srv := range m.servers {
		klog.Infof("stopping %s", name)
		srv.Stop()
		delete(m.servers, name)
	}
}

func main() {
	klog.InitFlags(nil)
	ppuSmiPath := flag.String("ppu-smi", "/usr/bin/ppu-smi", "ppu-smi 路径")
	devDir := flag.String("device-plugin-dir", dpapi.DevicePluginPath, "kubelet device plugin socket 目录")
	prefix := flag.String("resource-prefix", "alibabacloud.com/", "extended resource 前缀")
	interval := flag.Duration("enumerate-interval", 30*time.Second, "枚举间隔")
	reportWhole := flag.Bool("report-whole-cards", false, "接管模式：整卡 + MIG 全量上报（MIG 已切卡从整卡清单剔除），替代 ack-ppu-device-plugin")
	kubeconfig := flag.String("kubeconfig", "", "K8s kubeconfig 路径（为空时尝试 in-cluster 配置；两者都不可用时布局注解功能跳过，插件照常运行）")
	nodeName := flag.String("node-name", "", "节点名（为空时用主机名；DaemonSet 部署建议经 downward API 注入 spec.nodeName）")
	topoInterval := flag.Duration("topo-annotate-interval", 5*time.Minute, "布局+拓扑注解采集间隔")
	cgroupAllow := flag.Bool("cgroup-allow", true, "放行 kubepods 容器 scope 的 PPU 字符设备 major（containerd 1.6.x 无 CDI 时 PPU Pod 必配；cgroup v2/root 不存在自动跳过）")
	cgroupAllowRoot := flag.String("cgroup-allow-root", "/sys/fs/cgroup/devices/kubepods.slice", "cgroup devices 控制器 kubepods.slice 路径")
	cgroupAllowMajors := flag.String("cgroup-allow-majors", "235,507,510,511", "放行的 PPU 字符设备 major（逗号分隔：alixpu 系/imex/sep/ctl）")
	flag.Parse()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		klog.Infof("received %s, shutting down", sig)
		cancel()
	}()

	enumerator := &Enumerator{PPUSmiPath: *ppuSmiPath}
	if anno := NewAnnotator(enumerator, resolveNodeName(*nodeName), *kubeconfig); anno != nil {
		go anno.Run(ctx, *topoInterval)
	}

	if *cgroupAllow {
		go NewCgroupAllower(*cgroupAllowRoot, parseMajors(*cgroupAllowMajors), 2*time.Second).Run(ctx)
	}

	m := &manager{
		enumerator:       enumerator,
		prefix:           *prefix,
		devDirPath:       *devDir,
		interval:         *interval,
		reportWholeCards: *reportWhole,
		servers:          map[string]*server{},
	}
	if _, err := os.Stat(*devDir); err != nil {
		fmt.Fprintf(os.Stderr, "device plugin dir %s not accessible: %v\n", *devDir, err)
		os.Exit(1)
	}
	klog.Infof("hami-ppu-device-plugin starting: ppu-smi=%s interval=%s prefix=%s reportWholeCards=%t",
		*ppuSmiPath, *interval, *prefix, *reportWhole)
	m.run(ctx)
	m.shutdown()
	klog.Info("stopped")
}
