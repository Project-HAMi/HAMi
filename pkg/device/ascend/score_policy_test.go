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

package ascend

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"
)

// containerOnNetworks builds one container's devices, one card per network ID.
func containerOnNetworks(networkIDs ...int) device.PodSingleDevice {
	var ctr device.ContainerDevices
	for i, id := range networkIDs {
		ctr = append(ctr, device.ContainerDevice{
			Idx:        i,
			UUID:       string(rune('a' + i)),
			Type:       Ascend910CType,
			CustomInfo: map[string]any{"NetworkID": float64(id)},
		})
	}
	return device.PodSingleDevice{ctr}
}

// Ascend910 scores network locality so a multi-NPU Pod lands on cards that
// share a network. Binpack takes the highest score and spread the lowest, so
// the score has to follow the active policy the way every other preference in
// the scheduler does. Otherwise spread sends the Pod to the worst topology.
func Test_ScoreNode_NetworkLocalityPreferredUnderEveryPolicy(t *testing.T) {
	dev := &Devices{config: VNPUConfig{CommonWord: Ascend910CType}}
	node := &corev1.Node{}

	// Two cards that share a network, against two cards that do not.
	together := containerOnNetworks(0, 0)
	apart := containerOnNetworks(0, 1)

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
				t.Errorf("cards sharing a network must be the preferred placement under %s, got %v for one network and %v for two",
					policy, scoreTogether, scoreApart)
			}
		})
	}
}

// A Pod that asks for a single NPU has no locality to compare, so it must not
// move the node score under either policy.
func Test_ScoreNode_SingleCardScoresTheSameUnderEveryPolicy(t *testing.T) {
	dev := &Devices{config: VNPUConfig{CommonWord: Ascend910CType}}
	single := containerOnNetworks(0)

	binpack := dev.ScoreNode(&corev1.Node{}, single, nil, util.NodeSchedulerPolicyBinpack.String())
	spread := dev.ScoreNode(&corev1.Node{}, single, nil, util.NodeSchedulerPolicySpread.String())
	if binpack != -spread {
		t.Errorf("a single card must rank the same way under both policies, got binpack %v and spread %v", binpack, spread)
	}
}
