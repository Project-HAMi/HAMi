package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Project-HAMi/HAMi/pkg/device/ppu"
)

// sampleTopoMatrix 是 ppu-smi topo -m 输出的 4 卡 + 2 NIC 简化样本，
// 行列格式与 810E 实测一致：2+ 空白分列、非对称 PPU 矩阵、尾部
// CPU Affinity 与 NUMA Affinity 列。
const sampleTopoMatrix = `         PPU0    PPU1    PPU2    PPU3    NIC0    NIC1    CPU Affinity    NUMA Affinity
 PPU0    X       PIX     PIX     PIX     SYS     SYS     64-127,192-255  4-7
 PPU1    ICN2    X       ICN2    ICN1    SYS     SYS     64-127,192-255  4-7
 PPU2    ICN1    ICN2    X       ICN1    SYS     SYS     64-127,192-255  4-7
 PPU3    ICN2    ICN1    ICN1    X       SYS     SYS     64-127,192-255  4-7
 NIC0    SYS     SYS     SYS     SYS     X       SYS     64-127,192-255  4-7
 NIC1    SYS     SYS     SYS     SYS     SYS     X       0-63,128-191    0-3

Legend:

  X    = Self
  PIX  = Connection traversing at most a single PCIe bridge
  ICN# = Connection traversing a bonded set of # ICN links
`

func Test_ParseTopoMatrix(t *testing.T) {
	info := ParseTopoMatrix(sampleTopoMatrix)
	assert.Assert(t, info != nil)

	t.Run("asymmetric matrix takes the stronger direction", func(t *testing.T) {
		// PPU0->PPU1 is PIX (10) while PPU1->PPU0 is ICN2 (200).
		assert.Equal(t, info.Pairs[[2]int{0, 1}], 200)
		assert.Equal(t, info.Pairs[[2]int{0, 2}], 100)
		assert.Equal(t, info.Pairs[[2]int{0, 3}], 200)
		assert.Equal(t, info.Pairs[[2]int{1, 2}], 200)
		assert.Equal(t, info.Pairs[[2]int{1, 3}], 100)
		assert.Equal(t, info.Pairs[[2]int{2, 3}], 100)
	})

	t.Run("numa affinity takes the range floor", func(t *testing.T) {
		for ppu := 0; ppu <= 3; ppu++ {
			assert.Equal(t, info.Numa[ppu], 4, "ppu %d", ppu)
		}
	})

	t.Run("pairs serialize card ids in order", func(t *testing.T) {
		pairs := info.LayoutPairs()
		assert.Equal(t, len(pairs), 6)
		assert.Equal(t, pairs[0].A, "ppu0")
		assert.Equal(t, pairs[0].B, "ppu1")
		assert.Equal(t, pairs[0].Score, 200)
	})

	t.Run("nic rows and columns are ignored", func(t *testing.T) {
		for key := range info.Pairs {
			assert.Assert(t, key[0] <= 3, "unexpected pair %v", key)
			assert.Assert(t, key[1] <= 3, "unexpected pair %v", key)
		}
	})

	t.Run("garbage input is nil", func(t *testing.T) {
		assert.Assert(t, ParseTopoMatrix("total garbage\n") == nil)
		assert.Assert(t, ParseTopoMatrix("") == nil)
	})
}

func Test_ParseTopoMatrixRealOutput(t *testing.T) {
	// 全量 16 卡输出首尾行验证（实机 810E 采集，PPU4/12 行）。
	const row4 = " PPU4    ICN1    SYS     SYS     SYS     X       ICN2    ICN1    ICN2    SYS     SYS     SYS     SYS     SYS     ICN1    SYS     SYS     SYS     SYS     SYS     PIX     SYS     0-63,128-191    0-3"
	header := "         PPU0    PPU1    PPU2    PPU3    PPU4    PPU5    PPU6    PPU7    PPU8    PPU9    PPU10   PPU11   PPU12   PPU13   PPU14   PPU15   NIC0    NIC1    NIC2    NIC3    NIC4    NIC5    CPU Affinity    NUMA Affinity"
	info := ParseTopoMatrix(header + "\n" + row4 + "\n")
	assert.Assert(t, info != nil)
	assert.Equal(t, info.Numa[4], 0)
	// PPU4 行：PPU5 列 ICN2=200、PPU6 列 ICN1=100、PPU15 列 SYS=1。
	assert.Equal(t, info.Pairs[[2]int{4, 5}], 200)
	assert.Equal(t, info.Pairs[[2]int{4, 6}], 100)
	assert.Equal(t, info.Pairs[[2]int{4, 15}], 1)
}

func Test_ConnectScore(t *testing.T) {
	assert.Equal(t, connectScore("X"), 0)
	assert.Equal(t, connectScore("PIX"), 10)
	assert.Equal(t, connectScore("PXB"), 9)
	assert.Equal(t, connectScore("PHB"), 8)
	assert.Equal(t, connectScore("NODE"), 5)
	assert.Equal(t, connectScore("SYS"), 1)
	assert.Equal(t, connectScore("ICN1"), 100)
	assert.Equal(t, connectScore("ICN2"), 200)
	assert.Equal(t, connectScore("ICN4"), 400)
	assert.Equal(t, connectScore("BOGUS"), 0)
	assert.Equal(t, connectScore("  ICN2  "), 200)
}

func Test_LayoutFingerprint(t *testing.T) {
	anno := &ppu.LayoutAnnotation{
		Version:   1,
		Node:      "node1",
		UpdatedAt: "2026-12-10T00:00:00Z",
		Devices: []ppu.LayoutDevice{
			{ID: "ppu0", Card: 0, Numa: 4, Spec: "ppu"},
		},
		Topology: ppu.LayoutTopology{Pairs: []ppu.LayoutPair{
			{A: "ppu0", B: "ppu1", Score: 200},
		}},
	}
	first := layoutFingerprint(anno)
	assert.Assert(t, first != "")

	t.Run("timestamp changes do not matter", func(t *testing.T) {
		anno.UpdatedAt = "2026-12-11T00:00:00Z"
		assert.Equal(t, layoutFingerprint(anno), first)
	})

	t.Run("device changes do matter", func(t *testing.T) {
		anno.Devices[0].Card = 5
		assert.Assert(t, layoutFingerprint(anno) != first)
	})
}

func Test_ResolveNodeName(t *testing.T) {
	assert.Equal(t, resolveNodeName("explicit"), "explicit")
	assert.Assert(t, strings.Contains(resolveNodeName(""), "") == true)
	assert.Assert(t, resolveNodeName("") != "")
}

func Test_EmitEventThrottle(t *testing.T) {
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node1",
		UID:  "uid-node1",
	}}
	clientset := fake.NewSimpleClientset(node)
	a := &Annotator{
		enumerator:  nil,
		nodeName:    "node1",
		client:      clientset,
		lastEventAt: map[string]time.Time{},
	}

	t.Run("same reason is throttled within the window", func(t *testing.T) {
		a.emitEvent(ctx, corev1.EventTypeWarning, "ReasonA", "first")
		a.emitEvent(ctx, corev1.EventTypeWarning, "ReasonA", "second")
		events, err := clientset.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{})
		assert.NilError(t, err)
		assert.Equal(t, len(events.Items), 1)
		assert.Equal(t, events.Items[0].Message, "first")
	})

	t.Run("different reasons are independent", func(t *testing.T) {
		a.emitEvent(ctx, corev1.EventTypeWarning, "ReasonB", "other")
		events, err := clientset.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{})
		assert.NilError(t, err)
		assert.Equal(t, len(events.Items), 2)
	})

	t.Run("expired window emits again", func(t *testing.T) {
		a.lastEventAt["ReasonA"] = time.Now().Add(-2 * eventMinInterval)
		a.emitEvent(ctx, corev1.EventTypeWarning, "ReasonA", "after window")
		events, err := clientset.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{})
		assert.NilError(t, err)
		assert.Equal(t, len(events.Items), 3)
	})
}
