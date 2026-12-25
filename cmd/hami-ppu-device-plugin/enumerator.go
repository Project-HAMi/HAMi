package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// CardInfo 描述 ppu-smi -L 输出中的一张卡。
type CardInfo struct {
	PPU   int    // 卡号
	Model string // 如 PPU-ZW810E
	UUID  string // GPU-<uuid>
	MIGs  []MIGInstance
}

// MIGInstance 描述卡上的一个 MIG 实例（-L 的 "MIG <spec>, Device <i>" 行）。
type MIGInstance struct {
	Spec   string // 如 28u.4g48gb（不含 "MIG " 前缀）
	DevIdx int    // 卡内 MIG device index
	UUID   string // MIG-<uuid>
}

// DeviceInstance 是上报给 device plugin 的统一设备实例（整卡或 MIG）。
type DeviceInstance struct {
	Card CardInfo
	// MIG 为 nil 时表示整卡实例。
	MIG  *MIGInstance
	GIID int // 经 ppu-smi mig -lci 对齐得到，无对齐数据时为 -1
	CIID int
}

// IsWhole 报告是否整卡实例。
func (d DeviceInstance) IsWhole() bool { return d.MIG == nil }

// ResourceName 返回 K8s extended resource 名：整卡为 <prefix>ppu，
// MIG 为 <prefix>ppu-<spec>。
func (d DeviceInstance) ResourceName(prefix string) string {
	if d.IsWhole() {
		return prefix + "ppu"
	}
	return prefix + "ppu-" + strings.ToLower(d.MIG.Spec)
}

// DeviceID 返回 device plugin 设备 ID。
func (d DeviceInstance) DeviceID() string {
	if d.IsWhole() {
		return fmt.Sprintf("ppu%d", d.Card.PPU)
	}
	return fmt.Sprintf("ppu%d-gi%d-ci%d", d.Card.PPU, d.GIID, d.CIID)
}

// PPUDevicePath 返回该实例所在卡的设备节点路径。
func (d DeviceInstance) PPUDevicePath() string {
	return fmt.Sprintf("/dev/alixpu_ppu%d", d.Card.PPU)
}

// MigComputeInstance 描述 ppu-smi mig -lci 输出中的一行。
type MigComputeInstance struct {
	PPU       int
	GIID      int
	CIID      int
	ProfileID int
	Spec      string
	Placement string
}

// Enumerator 通过 ppu-smi 子进程枚举卡与 MIG 实例。
type Enumerator struct {
	PPUSmiPath string
}

// ListCards 执行 `ppu-smi -L` 解析卡清单（含每卡 MIG 实例与 UUID）。
func (e *Enumerator) ListCards(ctx context.Context) ([]CardInfo, error) {
	out, err := e.run(ctx, "-L")
	if err != nil {
		return nil, err
	}
	return ParseListPPUs(out), nil
}

// ListComputeInstances 执行 `ppu-smi mig -lci` 解析全部卡的 compute instances。
func (e *Enumerator) ListComputeInstances(ctx context.Context) ([]MigComputeInstance, error) {
	out, err := e.run(ctx, "mig", "-lci")
	if err != nil {
		return nil, err
	}
	return ParseComputeInstances(out), nil
}

func (e *Enumerator) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, e.PPUSmiPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("run %s %s: %w: %s", e.PPUSmiPath, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// ppu-smi -L 行格式：
//
// 宿主（profile 可解析）：
//
//	PPU 0: PPU-ZW810E (UUID: GPU-01def208-c271-031a-0000-0000c057db66)
//	    MIG 28u.4g48gb, Device 0 (UUID: MIG-03d894e9-6bd1-457a-97f1-b9de7422ec97)
//
// 容器内（厂商 ppu-smi 无法解析 profile，2026-12 双节点实测）：
//
//	    Not Found, Device 0 (UUID: MIG-03d894e9-6bd1-457a-97f1-b9de7422ec97)
//
// MIG 行以 "UUID 以 MIG- 开头" 识别（前缀宽松匹配），profile 名按原样保留；
// 不可识别的 profile 在 main.reconcile 注册侧跳过，但卡绝不会再被注册为整卡
// （否则 MIG Enabled 卡被当作整卡分配，SAIL 无法建立整卡上下文，
// sglang 报 "CUDA error: invalid device ordinal"）。
var (
	listPPUCardRe = regexp.MustCompile(`^PPU (\d+): (\S+) \(UUID: (GPU-[0-9a-fA-F-]+)\)$`)
	listPPUMigRe  = regexp.MustCompile(`^(.+?), Device (\d+) \(UUID: (MIG-[0-9a-fA-F-]+)\)$`)
)

// ParseListPPUs 解析 `ppu-smi -L` 输出。
func ParseListPPUs(out string) []CardInfo {
	var cards []CardInfo
	scanner := bufio.NewScanner(strings.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if m := listPPUCardRe.FindStringSubmatch(line); m != nil {
			ppu, _ := strconv.Atoi(m[1])
			cards = append(cards, CardInfo{PPU: ppu, Model: m[2], UUID: m[3]})
			continue
		}
		if m := listPPUMigRe.FindStringSubmatch(line); m != nil {
			if len(cards) == 0 {
				continue
			}
			idx, _ := strconv.Atoi(m[2])
			spec := strings.TrimSpace(m[1])
			if strings.HasPrefix(spec, "MIG ") {
				spec = strings.TrimSpace(strings.TrimPrefix(spec, "MIG "))
			}
			cards[len(cards)-1].MIGs = append(cards[len(cards)-1].MIGs, MIGInstance{
				Spec:   spec,
				DevIdx: idx,
				UUID:   m[3],
			})
		}
	}
	return cards
}

// ValidMigSpec 报告 profile 名是否可用于构造扩展资源名。
// 空、含空白或 "Not Found"（容器内 ppu-smi 解析失败的占位）均不可用。
func ValidMigSpec(spec string) bool {
	return spec != "" && !strings.ContainsAny(spec, " \t") && !strings.EqualFold(spec, "notfound")
}

// ppu-smi mig -lci 数据行按两个及以上空白切列（实测 810E）。
var fieldSplitter = regexp.MustCompile(`\s{2,}`)

// ParseComputeInstances 解析 `ppu-smi mig -lci` 表格输出。
// 数据行形如：
//
//	| 0       0      MIG 28u.4g48gb          9        0         0:28    |
//	| PPU | GPU Instance ID | Name | Profile ID | Instance ID | Placement |
func ParseComputeInstances(out string) []MigComputeInstance {
	var result []MigComputeInstance
	scanner := bufio.NewScanner(strings.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimPrefix(line, "|")
		line = strings.TrimSuffix(line, "|")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "+") {
			continue
		}
		fields := fieldSplitter.Split(line, -1)
		if len(fields) < 6 {
			continue
		}
		ppu, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil {
			continue
		}
		gi, err := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err != nil {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(fields[2]), "MIG "))
		if name == "" {
			continue
		}
		profileID, err := strconv.Atoi(strings.TrimSpace(fields[3]))
		if err != nil {
			continue
		}
		ci, err := strconv.Atoi(strings.TrimSpace(fields[4]))
		if err != nil {
			continue
		}
		result = append(result, MigComputeInstance{
			PPU:       ppu,
			GIID:      gi,
			CIID:      ci,
			ProfileID: profileID,
			Spec:      name,
			Placement: strings.TrimSpace(fields[5]),
		})
	}
	return result
}

// GroupByPPU 把 compute instances 按卡号分组。
func GroupByPPU(list []MigComputeInstance) map[int][]MigComputeInstance {
	m := make(map[int][]MigComputeInstance, len(list))
	for _, ci := range list {
		m[ci.PPU] = append(m[ci.PPU], ci)
	}
	return m
}
