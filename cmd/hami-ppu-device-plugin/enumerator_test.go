package main

import (
	"reflect"
	"testing"
)

// 实机 810E `ppu-smi -L` 原样输出（卡 0：MIG 2×28u.4g48gb；其余卡整卡）。
const realListPPUsOutput = `PPU 0: PPU-ZW810E (UUID: GPU-01def208-c271-031a-0000-0000c057db66)
    MIG 28u.4g48gb, Device 0 (UUID: MIG-03d894e9-6bd1-457a-97f1-b9de7422ec97)
    MIG 28u.4g48gb, Device 1 (UUID: MIG-8b63ca98-cbd2-40cf-b1d6-744611aa7cfb)
PPU 1: PPU-ZW810E (UUID: GPU-01def208-c281-050c-0000-0000c0079e7e)
PPU 15: PPU-ZW810E (UUID: GPU-01de1201-c910-0510-0000-0000a00f213e)
`

// 实机 810E `ppu-smi mig -lci` 原样输出（card0: 2×28u.4g48gb）。
const realLCIOutput = `+-------------------------------------------------------------------+
| Compute instances:                                                |
| PPU    GPU     Name                 Profile  Instance  Placement  |
|      Instance                         ID        ID     Start:Size |
|         ID                                                        |
+===================================================================+
| 0       0      MIG 28u.4g48gb          9        0         0:28    |
+-------------------------------------------------------------------+
| 0       4      MIG 28u.4g48gb          9        0         0:28    |
+-------------------------------------------------------------------+
`

func TestParseListPPUsRealOutput(t *testing.T) {
	cards := ParseListPPUs(realListPPUsOutput)
	if len(cards) != 3 {
		t.Fatalf("expected 3 cards, got %d", len(cards))
	}
	if cards[0].Model != "PPU-ZW810E" || cards[0].PPU != 0 {
		t.Fatalf("card0 mismatch: %+v", cards[0])
	}
	if len(cards[0].MIGs) != 2 {
		t.Fatalf("card0 expected 2 MIGs, got %d", len(cards[0].MIGs))
	}
	mig0 := cards[0].MIGs[0]
	if mig0.Spec != "28u.4g48gb" || mig0.DevIdx != 0 || mig0.UUID != "MIG-03d894e9-6bd1-457a-97f1-b9de7422ec97" {
		t.Fatalf("card0 mig0 mismatch: %+v", mig0)
	}
	if len(cards[1].MIGs) != 0 {
		t.Fatalf("card1 should be whole, got %+v", cards[1])
	}
	if cards[2].PPU != 15 {
		t.Fatalf("card2 mismatch: %+v", cards[2])
	}
}

func TestParseListPPUsEmpty(t *testing.T) {
	if got := ParseListPPUs(""); len(got) != 0 {
		t.Fatalf("expected empty, got %+v", got)
	}
	if got := ParseListPPUs("PPU-0 unknown format\n+----+\n"); len(got) != 0 {
		t.Fatalf("expected empty for bad format, got %+v", got)
	}
}

// 容器内厂商 ppu-smi 无法解析 MIG profile（双节点 2026-12 实测）：
// MIG 行显示 "Not Found" 而非 "MIG <spec>"。
// 解析必须仍把该行归入卡的 MIGs（UUID 以 MIG- 开头），
// 否则该卡被当整卡注册，分配后 SAIL 整卡上下文失败。
const containerUnresolvedProfileOutput = `PPU 0: PPU-ZW810E (UUID: GPU-01de0215-4160-0526-0000-000020679c0e)
    Not Found, Device 0 (UUID: MIG-30dcdec9-83db-4053-bdd8-30555f185356)
    Not Found, Device 1 (UUID: MIG-39739d80-c962-47cc-885a-2725f5f443d4)
PPU 1: PPU-ZW810E (UUID: GPU-01de0215-80f1-0212-0000-0000601b8e7a)
`

func TestParseListPPUsContainerUnresolvedProfile(t *testing.T) {
	cards := ParseListPPUs(containerUnresolvedProfileOutput)
	if len(cards) != 2 {
		t.Fatalf("expected 2 cards, got %d", len(cards))
	}
	if len(cards[0].MIGs) != 2 {
		t.Fatalf("card0 expected 2 MIGs (Not Found lines must be recognized), got %d", len(cards[0].MIGs))
	}
	if cards[0].MIGs[0].Spec != "Not Found" || cards[0].MIGs[0].UUID != "MIG-30dcdec9-83db-4053-bdd8-30555f185356" {
		t.Fatalf("card0 mig0 mismatch: %+v", cards[0].MIGs[0])
	}
	if len(cards[1].MIGs) != 0 {
		t.Fatalf("card1 should be whole, got %+v", cards[1])
	}
}

func TestValidMigSpec(t *testing.T) {
	if !ValidMigSpec("28u.4g48gb") {
		t.Fatalf("28u.4g48gb should be valid")
	}
	for _, bad := range []string{"", "Not Found", "notfound", "has space", "has\ttab"} {
		if ValidMigSpec(bad) {
			t.Fatalf("%q should be invalid", bad)
		}
	}
}

func TestParseComputeInstancesRealOutput(t *testing.T) {
	got := ParseComputeInstances(realLCIOutput)
	want := []MigComputeInstance{
		{PPU: 0, GIID: 0, CIID: 0, ProfileID: 9, Spec: "28u.4g48gb", Placement: "0:28"},
		{PPU: 0, GIID: 4, CIID: 0, ProfileID: 9, Spec: "28u.4g48gb", Placement: "0:28"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDeviceInstanceHelpers(t *testing.T) {
	card := CardInfo{PPU: 0, Model: "PPU-ZW810E", UUID: "GPU-01def208"}
	whole := DeviceInstance{Card: card}
	if got := whole.ResourceName("alibabacloud.com/"); got != "alibabacloud.com/ppu" {
		t.Fatalf("whole ResourceName: got %s", got)
	}
	if got := whole.DeviceID(); got != "ppu0" {
		t.Fatalf("whole DeviceID: got %s", got)
	}
	if !whole.IsWhole() {
		t.Fatal("whole.IsWhole should be true")
	}

	mig := MIGInstance{Spec: "28u.4g48gb", DevIdx: 0, UUID: "MIG-03d894e9"}
	inst := DeviceInstance{Card: card, MIG: &mig, GIID: 4, CIID: 0}
	if got := inst.ResourceName("alibabacloud.com/"); got != "alibabacloud.com/ppu-28u.4g48gb" {
		t.Fatalf("mig ResourceName: got %s", got)
	}
	if got := inst.DeviceID(); got != "ppu0-gi4-ci0" {
		t.Fatalf("mig DeviceID: got %s", got)
	}
	if got := inst.PPUDevicePath(); got != "/dev/alixpu_ppu0" {
		t.Fatalf("PPUDevicePath: got %s", got)
	}
}

func TestGroupByPPU(t *testing.T) {
	list := []MigComputeInstance{
		{PPU: 0, GIID: 0}, {PPU: 0, GIID: 4}, {PPU: 1, GIID: 0},
	}
	m := GroupByPPU(list)
	if len(m[0]) != 2 || len(m[1]) != 1 {
		t.Fatalf("group mismatch: %+v", m)
	}
}

func TestParseDeviceIDPPU(t *testing.T) {
	for id, want := range map[string]int{
		"ppu0": 0, "ppu15": 15, "ppu0-gi4-ci0": 0, "ppu15-gi1-ci2": 15,
	} {
		got, err := parseDeviceIDPPU(id)
		if err != nil || got != want {
			t.Fatalf("parseDeviceIDPPU(%q) = %d, %v; want %d", id, got, err, want)
		}
	}
	if _, err := parseDeviceIDPPU("nvidia0"); err == nil {
		t.Fatal("expected error for non-ppu id")
	}
}
