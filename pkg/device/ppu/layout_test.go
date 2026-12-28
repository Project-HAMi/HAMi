/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ppu

import (
	"encoding/json"
	"fmt"
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// layoutNode builds a node carrying the given layout annotation.
func layoutNode(anno *LayoutAnnotation) *corev1.Node {
	raw, err := json.Marshal(anno)
	if err != nil {
		panic(err)
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node1",
			Annotations: map[string]string{LayoutAnnotationKey: string(raw)},
		},
	}
}

// twoByFourLayout mirrors a 4-card 810E node: every card exposes 2 MIG
// instances of 28u.4g48gb, cards 0-1 are direct ICN2 neighbours (same rear
// group), 0-2/1-2/2-3 reach over ICN1, everything else crosses NUMA.
func twoByFourLayout() *LayoutAnnotation {
	anno := &LayoutAnnotation{
		Version:   1,
		Node:      "node1",
		UpdatedAt: "2026-12-10T00:00:00Z",
	}
	for card := 0; card < 4; card++ {
		for gi := 0; gi < 2; gi++ {
			anno.Devices = append(anno.Devices, LayoutDevice{
				ID:   fmt.Sprintf("ppu%d-gi%d-ci0", card, gi),
				Card: card,
				Numa: 4 + card,
				Spec: "ppu-28u.4g48gb",
				GI:   gi,
				CI:   0,
			})
		}
	}
	anno.Topology = LayoutTopology{Pairs: []LayoutPair{
		{A: "ppu0", B: "ppu1", Score: 200},
		{A: "ppu0", B: "ppu2", Score: 100},
		{A: "ppu1", B: "ppu2", Score: 100},
		{A: "ppu2", B: "ppu3", Score: 100},
		{A: "ppu0", B: "ppu3", Score: 1},
		{A: "ppu1", B: "ppu3", Score: 1},
	}}
	return anno
}

// migUsages builds free MIG DeviceUsage entries for the 2x4 layout, indexed
// 0..7 where index i lives on card i/2.
func migUsages() []*device.DeviceUsage {
	devices := make([]*device.DeviceUsage, 0, 8)
	for i := 0; i < 8; i++ {
		devices = append(devices, &device.DeviceUsage{
			ID:         fmt.Sprintf("node1-ppu-28u.4g48gb-%d", i),
			Index:      uint(i),
			Count:      1,
			Type:       "ppu-28u.4g48gb",
			Health:     true,
			CustomInfo: map[string]any{CustomInfoCard: i / 2},
		})
	}
	return devices
}

func plainMigRequest(nums int64) device.ContainerDeviceRequest {
	return device.ContainerDeviceRequest{Nums: nums, Type: PPUDevice}
}

func cardsOf(ctrDevs device.ContainerDevices) []int {
	cards := make([]int, 0, len(ctrDevs))
	for _, cd := range ctrDevs {
		cards = append(cards, cd.CustomInfo[CustomInfoCard].(int))
	}
	return cards
}

func Test_ParseLayoutIndex(t *testing.T) {
	t.Run("no annotation is nil", func(t *testing.T) {
		assert.Assert(t, parseLayoutIndex(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}) == nil)
	})

	t.Run("malformed json is nil", func(t *testing.T) {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "node1",
			Annotations: map[string]string{LayoutAnnotationKey: "{not-json"},
		}}
		assert.Assert(t, parseLayoutIndex(n) == nil)
	})

	t.Run("unsupported version is nil", func(t *testing.T) {
		anno := twoByFourLayout()
		anno.Version = 2
		assert.Assert(t, parseLayoutIndex(layoutNode(anno)) == nil)
	})

	t.Run("empty device list is nil", func(t *testing.T) {
		anno := twoByFourLayout()
		anno.Devices = nil
		assert.Assert(t, parseLayoutIndex(layoutNode(anno)) == nil)
	})

	t.Run("devices group by spec and pairs dedupe to max", func(t *testing.T) {
		anno := twoByFourLayout()
		// Reversed duplicate pair: the asymmetric topo matrix collapses to
		// the stronger direction.
		anno.Topology.Pairs = append(anno.Topology.Pairs, LayoutPair{A: "ppu1", B: "ppu0", Score: 1})
		idx := parseLayoutIndex(layoutNode(anno))
		assert.Assert(t, idx != nil)
		assert.Equal(t, len(idx.bySpec["ppu-28u.4g48gb"]), 8)
		assert.Equal(t, idx.cardPairScore(0, 1), 200)
		assert.Equal(t, idx.cardPairScore(1, 0), 200)
		assert.Equal(t, idx.cardPairScore(0, 3), 1)
		assert.Equal(t, idx.cardPairScore(0, 9), 0)
		// Same-card pairs never come from the annotation.
		assert.Equal(t, idx.cardPairScore(0, 0), 0)
	})
}

func Test_ParseCardNumber(t *testing.T) {
	n, ok := parseCardNumber("ppu15")
	assert.Assert(t, ok)
	assert.Equal(t, n, 15)

	_, ok = parseCardNumber("ppu0-gi1-ci0")
	assert.Assert(t, !ok)
	_, ok = parseCardNumber("nvidia0")
	assert.Assert(t, !ok)
	_, ok = parseCardNumber("ppu")
	assert.Assert(t, !ok)
	_, ok = parseCardNumber("ppu-1")
	assert.Assert(t, !ok)
}

func Test_PickBinpack(t *testing.T) {
	t.Run("single card fits and the tightest card wins", func(t *testing.T) {
		candidates := []fitCandidate{
			{usage: &device.DeviceUsage{ID: "a", Index: 0}, card: 0},
			{usage: &device.DeviceUsage{ID: "b", Index: 1}, card: 0},
			{usage: &device.DeviceUsage{ID: "c", Index: 2}, card: 1},
			{usage: &device.DeviceUsage{ID: "d", Index: 3}, card: 1},
			{usage: &device.DeviceUsage{ID: "e", Index: 4}, card: 1},
		}
		picked := pickBinpack(candidates, 2)
		assert.Equal(t, len(picked), 2)
		// Card 0 has exactly 2 free instances: taking it preserves card 1's
		// 3-instance pool for a future 3-instance request.
		assert.Equal(t, picked[0].usage.ID, "a")
		assert.Equal(t, picked[1].usage.ID, "b")
	})

	t.Run("no single card fits so the fewest cards span", func(t *testing.T) {
		candidates := []fitCandidate{
			{usage: &device.DeviceUsage{ID: "a", Index: 0}, card: 0},
			{usage: &device.DeviceUsage{ID: "b", Index: 1}, card: 1},
			{usage: &device.DeviceUsage{ID: "c", Index: 2}, card: 1},
			{usage: &device.DeviceUsage{ID: "d", Index: 3}, card: 2},
		}
		picked := pickBinpack(candidates, 3)
		assert.Equal(t, len(picked), 3)
		// Card 1 contributes its 2 instances; among the 1-instance cards the
		// higher card number wins the tie (backward semantics).
		assert.DeepEqual(t, []string{picked[0].usage.ID, picked[1].usage.ID, picked[2].usage.ID}, []string{"b", "c", "d"})
	})
}

func Test_PickSpread(t *testing.T) {
	candidates := []fitCandidate{
		{usage: &device.DeviceUsage{ID: "a"}, card: 0},
		{usage: &device.DeviceUsage{ID: "b"}, card: 0},
		{usage: &device.DeviceUsage{ID: "c"}, card: 1},
	}

	picked, ok := pickSpread(candidates, 2)
	assert.Assert(t, ok)
	assert.DeepEqual(t, []string{picked[0].usage.ID, picked[1].usage.ID}, []string{"a", "c"})

	_, ok = pickSpread(candidates, 3)
	assert.Assert(t, !ok)
}

func Test_CombinationCount(t *testing.T) {
	assert.Equal(t, combinationCount(5, 2), int64(10))
	assert.Equal(t, combinationCount(4, 0), int64(1))
	assert.Equal(t, combinationCount(4, 5), int64(0))
	assert.Equal(t, combinationCount(40, 8) > maxTopologyCombinations, true)
}

func Test_PickTopology(t *testing.T) {
	nodeInfo := &device.NodeInfo{Node: layoutNode(twoByFourLayout())}

	t.Run("single instance leaves the best-connected pair intact", func(t *testing.T) {
		// Three whole cards: (0,1) join over ICN2, (0,2)/(1,2) over ICN1.
		// A one-card request takes the SYS card so the ICN2 pair stays
		// free for a future two-card request.
		devices := []*device.DeviceUsage{}
		for card := 0; card < 3; card++ {
			devices = append(devices, &device.DeviceUsage{
				ID:         fmt.Sprintf("node1-ppu-%d", card),
				Index:      uint(card),
				Count:      1,
				Type:       "ppu",
				Health:     true,
				CustomInfo: map[string]any{CustomInfoCard: card},
			})
		}
		picked, score := pickTopology(migCandidates(devices), 1, nodeInfo)
		assert.Equal(t, len(picked), 1)
		assert.Equal(t, picked[0].card, 2)
		// Card 2's total to the others: ICN1(100) + ICN1(100) = 200,
		// below card 0/card 1's 300 (ICN2 + ICN1).
		assert.Equal(t, score, 200)
	})

	t.Run("two instances prefer the same card", func(t *testing.T) {
		picked, score := pickTopology(migCandidates(migUsages()), 2, nodeInfo)
		assert.Equal(t, len(picked), 2)
		// Same-card MIG instances (300) beat the ICN2 pair (200).
		assert.Equal(t, picked[0].card, picked[1].card)
		assert.Equal(t, score, 300)
	})

	t.Run("whole-card instances take the ICN2 pair", func(t *testing.T) {
		devices := []*device.DeviceUsage{}
		for card := 0; card < 4; card++ {
			devices = append(devices, &device.DeviceUsage{
				ID:         fmt.Sprintf("node1-ppu-%d", card),
				Index:      uint(card),
				Count:      1,
				Type:       "ppu",
				Health:     true,
				CustomInfo: map[string]any{CustomInfoCard: card},
			})
		}
		picked, score := pickTopology(migCandidates(devices), 2, nodeInfo)
		assert.DeepEqual(t, []int{picked[0].card, picked[1].card}, []int{0, 1})
		assert.Equal(t, score, 200)
	})

	t.Run("huge combinations degrade to greedy", func(t *testing.T) {
		devices := []*device.DeviceUsage{}
		for i := 0; i < 40; i++ {
			devices = append(devices, &device.DeviceUsage{
				ID:         fmt.Sprintf("node1-ppu-%d", i),
				Index:      uint(i),
				Count:      1,
				Type:       "ppu",
				Health:     true,
				CustomInfo: map[string]any{CustomInfoCard: i},
			})
		}
		picked, score := pickTopology(migCandidates(devices), 8, &device.NodeInfo{Node: layoutNode(twoByFourLayout())})
		assert.Equal(t, len(picked), 8)
		// Greedy picks cards 0-7; cards 4+ are unrecorded pairs (0). The
		// recorded pairs 0-3 sum to 200+100+1+100+1+100 = 502.
		assert.Equal(t, score, 502)
	})

	t.Run("missing annotation falls back to binpack", func(t *testing.T) {
		devices := migUsages()
		picked, score := pickTopology(migCandidates(devices), 2, &device.NodeInfo{Node: &corev1.Node{}})
		assert.Equal(t, len(picked), 2)
		assert.Equal(t, picked[0].card, picked[1].card)
		// -1 marks the annotation-missing fallback, distinct from a real
		// zero-score combination.
		assert.Equal(t, score, -1)
	})
}

// migCandidates wraps DeviceUsage entries as fit candidates.
func migCandidates(devices []*device.DeviceUsage) []fitCandidate {
	candidates := make([]fitCandidate, 0, len(devices))
	for _, d := range devices {
		candidates = append(candidates, fitCandidate{usage: d, card: d.CustomInfo[CustomInfoCard].(int)})
	}
	return candidates
}

func Test_FitCardAffinity(t *testing.T) {
	dev := newTestDevices(t)
	nodeInfo := &device.NodeInfo{Node: layoutNode(twoByFourLayout())}
	request := plainMigRequest(2)
	// migPod carries the resource limits Fit needs to derive the spec; the
	// annotation map forwards the scheduler policy.
	affinityPod := func(policy string) *corev1.Pod {
		return migPod(t, "ppu-28u.4g48gb", "2", map[string]string{
			util.GPUSchedulerPolicyAnnotationKey: policy,
		})
	}

	t.Run("default packs two instances onto one card", func(t *testing.T) {
		fit, result, reason := dev.Fit(migUsages(), request, affinityPod(""), nodeInfo, nil)
		assert.Equal(t, fit, true)
		assert.Equal(t, reason, "")
		assert.DeepEqual(t, cardsOf(result[PPUDevice]), []int{3, 3})
	})

	t.Run("spread lands on two cards", func(t *testing.T) {
		fit, result, reason := dev.Fit(migUsages(), request, affinityPod("spread"), nodeInfo, nil)
		assert.Equal(t, fit, true)
		assert.Equal(t, reason, "")
		assert.DeepEqual(t, cardsOf(result[PPUDevice]), []int{3, 2})
	})

	t.Run("spread fails closed when cards are short", func(t *testing.T) {
		devices := migUsages()[:2] // both on card 0
		fit, result, reason := dev.Fit(devices, request, affinityPod("spread"), nodeInfo, nil)
		assert.Equal(t, fit, false)
		assert.Equal(t, len(result[PPUDevice]), 0)
		assert.Equal(t, reason, "2/2 AllocatedCardsInsufficientRequest")
	})

	t.Run("topology-aware packs same-card instances", func(t *testing.T) {
		fit, result, reason := dev.Fit(migUsages(), request, affinityPod("topology-aware"), nodeInfo, nil)
		assert.Equal(t, fit, true)
		assert.Equal(t, reason, "")
		cards := cardsOf(result[PPUDevice])
		assert.Equal(t, cards[0], cards[1])
	})

	t.Run("no card metadata keeps the v2.1 backward first-fit", func(t *testing.T) {
		devices := migUsages()
		for _, d := range devices {
			d.CustomInfo = nil
		}
		fit, result, reason := dev.Fit(devices, request, affinityPod(""), nodeInfo, nil)
		assert.Equal(t, fit, true)
		assert.Equal(t, reason, "")
		assert.DeepEqual(t, []string{result[PPUDevice][0].UUID, result[PPUDevice][1].UUID},
			[]string{"node1-ppu-28u.4g48gb-7", "node1-ppu-28u.4g48gb-6"})
		// Without card metadata nothing is attached to the allocation.
		assert.Assert(t, result[PPUDevice][0].CustomInfo == nil)
	})

	t.Run("drifted layout drops card metadata per instance", func(t *testing.T) {
		// The annotation lists 6 devices but allocatable has 8, as during a
		// re-partition: the last two instances carry no card metadata, so
		// card affinity is off and the v2.1 backward order stands.
		anno := twoByFourLayout()
		anno.Devices = anno.Devices[:6]
		devices := migUsages()
		for _, d := range devices[6:] {
			d.CustomInfo = nil
		}
		fit, result, reason := dev.Fit(devices, request, affinityPod(""), &device.NodeInfo{Node: layoutNode(anno)}, nil)
		assert.Equal(t, fit, true)
		assert.Equal(t, reason, "")
		assert.DeepEqual(t, []string{result[PPUDevice][0].UUID, result[PPUDevice][1].UUID},
			[]string{"node1-ppu-28u.4g48gb-7", "node1-ppu-28u.4g48gb-6"})
	})
}

func Test_ScoreNode(t *testing.T) {
	dev := newTestDevices(t)
	node := &corev1.Node{}
	cd := func(card int) device.ContainerDevices {
		return device.ContainerDevices{{CustomInfo: map[string]any{CustomInfoCard: card}}}
	}

	t.Run("same-card instances get full tie-break score", func(t *testing.T) {
		pd := device.PodSingleDevice{cd(0), cd(0)}
		assert.Equal(t, dev.ScoreNode(node, pd, nil, ""), fragmentationScoreScale)
	})

	t.Run("one instance per card scores zero", func(t *testing.T) {
		pd := device.PodSingleDevice{cd(0), cd(1)}
		assert.Equal(t, dev.ScoreNode(node, pd, nil, ""), float32(0))
	})

	t.Run("three instances on two cards score half the tie-break scale", func(t *testing.T) {
		pd := device.PodSingleDevice{cd(0), cd(0), cd(1)}
		assert.Equal(t, dev.ScoreNode(node, pd, nil, ""), fragmentationScoreScale/2)
	})

	t.Run("missing card metadata scores zero", func(t *testing.T) {
		pd := device.PodSingleDevice{{{CustomInfo: map[string]any{}}}, cd(1)}
		assert.Equal(t, dev.ScoreNode(node, pd, nil, ""), float32(0))
	})

	t.Run("single instance scores zero", func(t *testing.T) {
		pd := device.PodSingleDevice{cd(3)}
		assert.Equal(t, dev.ScoreNode(node, pd, nil, ""), float32(0))
	})
}

func Test_ScoreNodeIsNotPolicyNeutral(t *testing.T) {
	_, ok := any(&PPUDevices{}).(interface{ PolicyNeutralScore() })
	assert.Equal(t, ok, false)
}

func Test_GetNodeDevicesLayout(t *testing.T) {
	dev := newTestDevices(t)
	anno := twoByFourLayout()

	node := testNode(func(n *corev1.Node) {
		n.Status.Allocatable[testMIGPrefix+"28u.4g48gb"] = resource.MustParse("8")
		n.Annotations = map[string]string{
			LayoutAnnotationKey: mustLayoutJSON(t, anno),
		}
	})

	devices, err := dev.GetNodeDevices(*node)
	assert.NilError(t, err)
	assert.Equal(t, len(devices), 8)
	for i, info := range devices {
		wantCard := i / 2
		assert.Equal(t, info.CustomInfo[CustomInfoCard], wantCard, "device %d", i)
		assert.Equal(t, info.CustomInfo[CustomInfoDeviceID], fmt.Sprintf("ppu%d-gi%d-ci0", wantCard, i%2), "device %d", i)
		assert.Equal(t, info.Numa, 4+wantCard, "device %d", i)
	}

	t.Run("allocatable beyond the layout leaves metadata empty", func(t *testing.T) {
		node := testNode(func(n *corev1.Node) {
			n.Status.Allocatable[testMIGPrefix+"28u.4g48gb"] = resource.MustParse("10")
			n.Annotations = map[string]string{
				LayoutAnnotationKey: mustLayoutJSON(t, anno),
			}
		})
		devices, err := dev.GetNodeDevices(*node)
		assert.NilError(t, err)
		assert.Equal(t, len(devices), 10)
		for i, info := range devices[8:] {
			assert.Assert(t, info.CustomInfo == nil, "drifted device %d must not claim a card", 8+i)
		}
	})

	t.Run("no annotation keeps devices bare", func(t *testing.T) {
		node := testNode(func(n *corev1.Node) {
			n.Status.Allocatable[testMIGPrefix+"28u.4g48gb"] = resource.MustParse("2")
		})
		devices, err := dev.GetNodeDevices(*node)
		assert.NilError(t, err)
		assert.Equal(t, len(devices), 2)
		for _, info := range devices {
			assert.Assert(t, info.CustomInfo == nil)
		}
	})
}

func mustLayoutJSON(t *testing.T, anno *LayoutAnnotation) string {
	t.Helper()
	raw, err := json.Marshal(anno)
	assert.NilError(t, err)
	return string(raw)
}
