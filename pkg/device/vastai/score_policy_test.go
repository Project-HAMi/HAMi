/*
Copyright 2027 The HAMi Authors.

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

package vastai

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// diesOnCards builds one container holding a die of each named card.
func diesOnCards(cards ...string) device.PodSingleDevice {
	var ctr device.ContainerDevices
	for i, card := range cards {
		ctr = append(ctr, device.ContainerDevice{
			UUID:       string(rune('a' + i)),
			CustomInfo: map[string]any{"DeviceStrategy": "die", "AIC": card},
		})
	}
	return device.PodSingleDevice{ctr}
}

// Vastai scores the dies of a Pod by the card they sit on, so a Pod keeps its
// dies on one physical card. Binpack takes the highest node score and spread
// the lowest, so the score has to follow the active policy the way the rest of
// the scheduler's preferences do. Otherwise spread picks the node that splits
// the Pod across cards.
func Test_ScoreNode_CardLocalityPreferredUnderEveryPolicy(t *testing.T) {
	dev := &VastaiDevices{}
	node := &corev1.Node{}

	together := diesOnCards("card-1", "card-1")
	apart := diesOnCards("card-1", "card-2")

	for _, policy := range []string{
		util.NodeSchedulerPolicyBinpack.String(),
		util.NodeSchedulerPolicySpread.String(),
	} {
		t.Run(policy, func(t *testing.T) {
			scoreTogether := dev.ScoreNode(node, together, nil, policy)
			scoreApart := dev.ScoreNode(node, apart, nil, policy)

			// Binpack picks the highest score, spread the lowest.
			preferred := scoreTogether > scoreApart
			if policy == util.NodeSchedulerPolicySpread.String() {
				preferred = scoreTogether < scoreApart
			}
			if !preferred {
				t.Errorf("dies on one card must be the preferred placement under %s, got %v for one card and %v for two",
					policy, scoreTogether, scoreApart)
			}
		})
	}
}

// A node that reports no card keeps a score of 0 under both policies, so the
// sign never turns a missing topology into a preference.
func Test_ScoreNode_NoCardInfoScoresZeroUnderEveryPolicy(t *testing.T) {
	dev := &VastaiDevices{}
	noInfo := device.PodSingleDevice{
		device.ContainerDevices{{UUID: "a", CustomInfo: map[string]any{"DeviceStrategy": "die"}}},
	}
	for _, policy := range []string{
		util.NodeSchedulerPolicyBinpack.String(),
		util.NodeSchedulerPolicySpread.String(),
	} {
		if got := dev.ScoreNode(&corev1.Node{}, noInfo, nil, policy); got != 0 {
			t.Errorf("a die without a card must score 0 under %s, got %v", policy, got)
		}
	}
}
