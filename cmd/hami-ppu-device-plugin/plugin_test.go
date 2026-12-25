package main

import (
	"context"
	"reflect"
	"testing"
	"time"

	dpapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func mkWholeInstances(n int) []DeviceInstance {
	out := make([]DeviceInstance, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, DeviceInstance{Card: CardInfo{PPU: i, Model: "PPU-ZW810E"}})
	}
	return out
}

func TestUpdateSkipsUnchanged(t *testing.T) {
	s := newServer("alibabacloud.com/ppu", t.TempDir(), nil)
	insts := mkWholeInstances(3)
	s.Update(insts)
	if len(s.updates) != 1 {
		t.Fatalf("first update should push, channel len=%d", len(s.updates))
	}
	s.Update(mkWholeInstances(3))
	if len(s.updates) != 1 {
		t.Fatalf("unchanged update should be skipped, channel len=%d", len(s.updates))
	}
	s.Update(mkWholeInstances(2))
	if len(s.updates) != 2 {
		t.Fatalf("changed update should push, channel len=%d", len(s.updates))
	}
}

// lwFakeStream 实现 ListAndWatch 的最小 stream 面（Send/Context）。
type lwFakeStream struct {
	dpapi.DevicePlugin_ListAndWatchServer
	ctx  context.Context
	sent int
}

func (f *lwFakeStream) Send(*dpapi.ListAndWatchResponse) error {
	f.sent++
	return nil
}

func (f *lwFakeStream) Context() context.Context { return f.ctx }

func TestListAndWatchExitSignalsWatchdog(t *testing.T) {
	s := newServer("alibabacloud.com/ppu", t.TempDir(), mkWholeInstances(2))
	ctx, cancel := context.WithCancel(context.Background())
	stream := &lwFakeStream{ctx: ctx}

	done := make(chan error, 1)
	go func() {
		done <- s.ListAndWatch(&dpapi.Empty{}, stream)
	}()
	<-time.After(50 * time.Millisecond)
	if stream.sent != 1 {
		t.Fatalf("initial list not sent, sent=%d", stream.sent)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListAndWatch returned err: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListAndWatch did not exit on context cancel")
	}
	select {
	case <-s.lwExit:
	default:
		t.Fatal("lwExit signal missing after ListAndWatch exit")
	}
}

func TestListAndWatchExitOnStop(t *testing.T) {
	s := newServer("alibabacloud.com/ppu", t.TempDir(), mkWholeInstances(1))
	stream := &lwFakeStream{ctx: context.Background()}
	done := make(chan error, 1)
	go func() {
		done <- s.ListAndWatch(&dpapi.Empty{}, stream)
	}()
	close(s.stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListAndWatch returned err: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ListAndWatch did not exit on stop")
	}
	select {
	case <-s.lwExit:
	default:
		t.Fatal("lwExit signal missing after stop exit")
	}
}

func TestAllocateMultiMIGSameCard(t *testing.T) {
	// 卡 0 切 2×28u.4g48gb（实机 810E 场景），一个容器请求两个实例。
	card := CardInfo{PPU: 0, Model: "PPU-ZW810E", UUID: "GPU-01def208"}
	mig0 := MIGInstance{Spec: "28u.4g48gb", DevIdx: 0, UUID: "MIG-aaa"}
	mig1 := MIGInstance{Spec: "28u.4g48gb", DevIdx: 1, UUID: "MIG-bbb"}
	s := newServer("alibabacloud.com/ppu-28u.4g48gb", t.TempDir(), []DeviceInstance{
		{Card: card, MIG: &mig0, GIID: 0, CIID: 0},
		{Card: card, MIG: &mig1, GIID: 4, CIID: 0},
	})

	resp, err := s.Allocate(context.Background(), &dpapi.AllocateRequest{
		ContainerRequests: []*dpapi.ContainerAllocateRequest{
			{DevicesIds: []string{"ppu0-gi0-ci0", "ppu0-gi4-ci0"}},
		},
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	car := resp.ContainerResponses[0]

	// env 聚合为逗号分隔列表（多实例不被覆盖）。
	if got := car.Envs["CUDA_VISIBLE_DEVICES"]; got != "MIG-aaa,MIG-bbb" {
		t.Fatalf("CUDA_VISIBLE_DEVICES = %q, want MIG-aaa,MIG-bbb", got)
	}
	if got := car.Envs["PPU_MIG_VISIBLE_DEVICES"]; got != "0:0:0,0:4:0" {
		t.Fatalf("PPU_MIG_VISIBLE_DEVICES = %q, want 0:0:0,0:4:0", got)
	}

	// 同卡多实例：/dev/alixpu_ppu0 各一次，共享项去重。
	want := map[string]int{
		"/dev/alixpu_ppu0": 1,
		"/dev/alixpu":      1,
		"/dev/alixpu_ctl":  1,
	}
	gotCount := map[string]int{}
	for _, m := range car.Mounts {
		gotCount[m.HostPath]++
	}
	if !reflect.DeepEqual(gotCount, want) {
		t.Fatalf("mounts = %v, want %v", gotCount, want)
	}
}

func TestAllocateMultiWholeCards(t *testing.T) {
	// ppu: 2 —— 两张整卡进同一容器（Test2 场景），共享项须去重。
	s := newServer("alibabacloud.com/ppu", t.TempDir(), mkWholeInstances(3))
	resp, err := s.Allocate(context.Background(), &dpapi.AllocateRequest{
		ContainerRequests: []*dpapi.ContainerAllocateRequest{
			{DevicesIds: []string{"ppu1", "ppu2"}},
		},
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	car := resp.ContainerResponses[0]
	if _, has := car.Envs["CUDA_VISIBLE_DEVICES"]; has {
		t.Fatal("whole-card allocate must not inject MIG env")
	}
	want := map[string]int{
		"/dev/alixpu_ppu1": 1,
		"/dev/alixpu_ppu2": 1,
		"/dev/alixpu":      1,
		"/dev/alixpu_ctl":  1,
	}
	gotCount := map[string]int{}
	for _, m := range car.Mounts {
		gotCount[m.HostPath]++
	}
	if !reflect.DeepEqual(gotCount, want) {
		t.Fatalf("mounts = %v, want %v", gotCount, want)
	}
}
