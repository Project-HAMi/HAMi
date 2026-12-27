/*
Copyright 2024 The HAMi Authors.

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

package scheduler

import (
	"fmt"
	"sync"
	"testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/policy"
	"github.com/Project-HAMi/HAMi/pkg/util"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Test_addNode_ListNodes(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			nodeID   string
			nodeInfo device.NodeInfo
		}
		want map[string]*device.NodeInfo
		err  error
	}{
		{
			name: "node info is empty",
			args: struct {
				nodeID   string
				nodeInfo device.NodeInfo
			}{
				nodeID:   "node-01",
				nodeInfo: device.NodeInfo{},
			},
		},
		{
			name: "test valid info",
			args: struct {
				nodeID   string
				nodeInfo device.NodeInfo
			}{
				nodeID: "node-01",
				nodeInfo: device.NodeInfo{
					ID:   "node-01",
					Node: &corev1.Node{},
					Devices: map[string][]device.DeviceInfo{
						"vendor1": {{
							ID: "node-01",
						}},
					},
				},
			},
			want: map[string]*device.NodeInfo{
				"node-01": {
					ID:   "test123",
					Node: &corev1.Node{},
					Devices: map[string][]device.DeviceInfo{
						"vendor1": {{
							ID: "node-01",
						}},
					},
				},
			},
			err: nil,
		},
		{
			name: "test the different node id",
			args: struct {
				nodeID   string
				nodeInfo device.NodeInfo
			}{
				nodeID: "node-02",
				nodeInfo: device.NodeInfo{
					ID:   "node-02",
					Node: &corev1.Node{},
					Devices: map[string][]device.DeviceInfo{
						"vendor1": {{
							ID:      "node-02",
							Count:   int64(1),
							Devcore: int64(1),
							Devmem:  int64(2000),
						}},
					},
				},
			},
			want: map[string]*device.NodeInfo{
				"node-01": {
					ID:   "test123",
					Node: &corev1.Node{},
					Devices: map[string][]device.DeviceInfo{
						"vendor1": {{
							ID:      "GPU-0",
							Count:   int64(1),
							Devcore: int64(1),
							Devmem:  int64(2000),
						}},
					},
				},
				"node-02": {
					ID:   "node-02",
					Node: &corev1.Node{},
					Devices: map[string][]device.DeviceInfo{
						"vendor1": {{
							ID:      "node-02",
							Count:   int64(1),
							Devcore: int64(1),
							Devmem:  int64(2000),
						}},
					},
				},
			},
			err: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := nodeManager{
				nodes: map[string]*device.NodeInfo{
					"node-01": {
						ID:   "test123",
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							"vendor1": {{
								ID:      "GPU-0",
								Count:   int64(1),
								Devcore: int64(1),
								Devmem:  int64(2000),
							}},
						},
					},
				},
			}
			m.addNode(test.args.nodeID, &test.args.nodeInfo)
			if len(test.want) != 0 {
				result, err := m.ListNodes()
				if err == nil {
					assert.DeepEqual(t, test.want, result)
				}
			}
		})
	}
}

func Test_GetNode(t *testing.T) {
	tests := []struct {
		name string
		args string
		want *device.NodeInfo
		err  error
	}{
		{
			name: "node not found",
			args: "node-1111",
			want: &device.NodeInfo{},
			err:  fmt.Errorf("node %v not found", "node-111"),
		},
		{
			name: "test valid info",
			args: "node-04",
			want: &device.NodeInfo{
				ID:   "node-04",
				Node: &corev1.Node{},
				Devices: map[string][]device.DeviceInfo{
					"vendor1": {{
						ID:      "GPU-0",
						Count:   int64(1),
						Devcore: int64(1),
						Devmem:  int64(2000),
					}},
				},
			},
			err: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := nodeManager{
				nodes: map[string]*device.NodeInfo{
					"node-04": {
						ID:   "node-04",
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							"vendor1": {{
								ID:      "GPU-0",
								Count:   int64(1),
								Devcore: int64(1),
								Devmem:  int64(2000),
							}},
						},
					},
				},
			}
			result, err := m.GetNode(test.args)
			if err != nil {
				assert.DeepEqual(t, test.want, result)
			}
		})
	}
}

func TestGetNodesReturnsOnlyRequestedDeepCopies(t *testing.T) {
	m := newNodeManager()
	for _, name := range []string{"node-1", "node-2", "node-3"} {
		m.addNode(name, &device.NodeInfo{
			ID:   name,
			Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}},
			Devices: map[string][]device.DeviceInfo{
				"vendor": {{ID: name + "-device"}},
			},
		})
	}
	m.mutex.Lock()
	m.nodes["nil-node-info"] = nil
	m.mutex.Unlock()

	got := m.GetNodes([]string{"node-2", "nil-node-info", "missing"})
	assert.Equal(t, 2, len(got))
	_, found := got["node-1"]
	assert.Assert(t, !found, "unrequested node must not be returned")
	_, found = got["node-3"]
	assert.Assert(t, !found, "unrequested node must not be returned")
	_, found = got["missing"]
	assert.Assert(t, !found, "unregistered node must not be returned")
	assert.Assert(t, got["nil-node-info"] == nil, "nil cache entries must be retained")

	got["node-2"].Node.Labels = map[string]string{"copied": "true"}
	got["node-2"].Devices["vendor"][0].ID = "changed"

	stored, err := m.GetNode("node-2")
	assert.NilError(t, err)
	assert.Assert(t, stored.Node.Labels == nil, "node must be deep copied")
	assert.Equal(t, "node-2-device", stored.Devices["vendor"][0].ID)
}

func TestNodeUsageDeepCopy(t *testing.T) {
	tests := []struct {
		name     string
		original *NodeUsage
	}{
		{
			name:     "nil input",
			original: nil,
		},
		{
			name: "empty fields",
			original: &NodeUsage{
				Node:    nil,
				Devices: policy.DeviceUsageList{},
			},
		},
		{
			name: "fully populated",
			original: &NodeUsage{
				Node: &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-node",
					},
				},
				NodeInfo: &device.NodeInfo{
					ID: "test-node",
					Node: &corev1.Node{
						ObjectMeta: metav1.ObjectMeta{
							Name: "test-node-info",
						},
					},
					Devices: map[string][]device.DeviceInfo{
						"NVIDIA": {{
							ID:      "GPU-info-0",
							Count:   10,
							Devmem:  8192,
							Devcore: 100,
							Type:    "NVIDIA-A100",
							Mode:    "mig",
							MIGTemplate: []device.Geometry{
								{
									{Name: "1g.5gb", Core: 14, Memory: 5120, Count: 1},
								},
							},
							CustomInfo: map[string]any{
								"profile": "gold",
							},
							DevicePairScore: device.DevicePairScore{
								ID: "GPU-info-0",
								Scores: map[string]int{
									"GPU-info-1": 42,
								},
							},
						}},
					},
				},
				Devices: policy.DeviceUsageList{
					Policy: "binpack",
					DeviceLists: []*policy.DeviceListsScore{
						{
							Device: &device.DeviceUsage{
								ID:        "GPU-0",
								Index:     0,
								Used:      1,
								Count:     10,
								Usedmem:   1024,
								Totalmem:  8192,
								Totalcore: 100,
								Usedcores: 10,
								Numa:      0,
								Type:      "NVIDIA",
								Health:    true,
							},
							Score: 1.5,
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copy := tt.original.DeepCopy()

			if tt.original == nil {
				if copy != nil {
					t.Fatalf("expected nil, got %v", copy)
				}
				return
			}

			// 1. Copy must be deeply equal to original.
			assert.DeepEqual(t, tt.original, copy)

			// 2. Mutating the copy must not affect the original.
			if copy.Node != nil {
				originalNodeName := tt.original.Node.Name
				copy.Node.Name = "mutated-node"
				assert.Equal(t, tt.original.Node.Name, originalNodeName)
			}
			originalPolicy := tt.original.Devices.Policy
			copy.Devices.Policy = "spread"
			assert.Equal(t, tt.original.Devices.Policy, originalPolicy)
			if len(copy.Devices.DeviceLists) > 0 {
				originalScore := tt.original.Devices.DeviceLists[0].Score
				originalDeviceID := tt.original.Devices.DeviceLists[0].Device.ID
				copy.Devices.DeviceLists[0].Score = 99.9
				copy.Devices.DeviceLists[0].Device.ID = "mutated-gpu"
				assert.Equal(t, tt.original.Devices.DeviceLists[0].Score, originalScore)
				assert.Equal(t, tt.original.Devices.DeviceLists[0].Device.ID, originalDeviceID)
			}
			if copy.NodeInfo != nil {
				if copy.NodeInfo.Node != nil {
					originalNodeInfoName := tt.original.NodeInfo.Node.Name
					copy.NodeInfo.Node.Name = "mutated-node-info"
					assert.Equal(t, tt.original.NodeInfo.Node.Name, originalNodeInfoName)
				}
				if len(copy.NodeInfo.Devices["NVIDIA"]) > 0 {
					originalTemplateName := tt.original.NodeInfo.Devices["NVIDIA"][0].MIGTemplate[0][0].Name
					originalCustomInfo := tt.original.NodeInfo.Devices["NVIDIA"][0].CustomInfo["profile"]
					originalPairScore := tt.original.NodeInfo.Devices["NVIDIA"][0].DevicePairScore.Scores["GPU-info-1"]
					copy.NodeInfo.Devices["NVIDIA"][0].MIGTemplate[0][0].Name = "mutated-template"
					copy.NodeInfo.Devices["NVIDIA"][0].CustomInfo["profile"] = "silver"
					copy.NodeInfo.Devices["NVIDIA"][0].DevicePairScore.Scores["GPU-info-1"] = 7
					assert.Equal(t, tt.original.NodeInfo.Devices["NVIDIA"][0].MIGTemplate[0][0].Name, originalTemplateName)
					assert.Equal(t, tt.original.NodeInfo.Devices["NVIDIA"][0].CustomInfo["profile"], originalCustomInfo)
					assert.Equal(t, tt.original.NodeInfo.Devices["NVIDIA"][0].DevicePairScore.Scores["GPU-info-1"], originalPairScore)
				}
			}
		})
	}
}

func Test_rmNodeDevices(t *testing.T) {
	tests := []struct {
		name string
		args struct {
			nodeID       string
			deviceVendor string
		}
	}{
		{
			name: "no device",
			args: struct {
				nodeID       string
				deviceVendor string
			}{
				nodeID: "node-06",
			},
		},
		{
			name: "exist device info",
			args: struct {
				nodeID       string
				deviceVendor string
			}{
				nodeID:       "node-05",
				deviceVendor: "NVIDIA",
			},
		},
		{
			name: "the different devicevendor",
			args: struct {
				nodeID       string
				deviceVendor string
			}{
				nodeID:       "node-07",
				deviceVendor: "NVIDIA",
			},
		},
		{
			name: "the same of device id no less than one",
			args: struct {
				nodeID       string
				deviceVendor string
			}{
				nodeID:       "node-08",
				deviceVendor: "NVIDIA",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := nodeManager{
				nodes: map[string]*device.NodeInfo{
					"node-05": {
						ID:   "node-05",
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							"NVIDIA": {{
								ID:           "GPU-0",
								Count:        int64(1),
								Devcore:      int64(1),
								Devmem:       int64(2000),
								DeviceVendor: "NVIDIA",
							}},
						},
					},
					"node-06": {
						ID:      "node-06",
						Node:    &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{},
					},
					"node-07": {
						ID:   "node-17",
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							"test1": {{
								ID:           "GPU-0",
								Count:        int64(1),
								Devcore:      int64(1),
								Devmem:       int64(2000),
								DeviceVendor: "test",
							}},
						},
					},
					"node-08": {
						ID:   "node-08",
						Node: &corev1.Node{},
						Devices: map[string][]device.DeviceInfo{
							"NVIDIA": {{
								ID:           "GPU-0",
								Count:        int64(1),
								Devcore:      int64(1),
								Devmem:       int64(2000),
								DeviceVendor: "NVIDIA",
							},
								{
									ID:           "GPU-0",
									Count:        int64(1),
									Devcore:      int64(1),
									Devmem:       int64(2000),
									DeviceVendor: "NVIDIA",
								}},
						},
					},
				},
			}
			m.rmNodeDevices(test.args.nodeID, test.args.deviceVendor)
		})
	}
}

func TestGetNode_DeepCopy(t *testing.T) {
	m := newNodeManager()
	m.addNode("node-copy", &device.NodeInfo{
		ID:   "node-copy",
		Node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-copy"}},
		Devices: map[string][]device.DeviceInfo{
			"NVIDIA": {{
				ID:           "GPU-0",
				Count:        int64(1),
				Devcore:      int64(100),
				Devmem:       int64(8000),
				DeviceVendor: "NVIDIA",
			}},
		},
	})

	got, err := m.GetNode("node-copy")
	if err != nil {
		t.Fatalf("GetNode returned unexpected error: %v", err)
	}

	got.Devices["NVIDIA"][0].Devmem = int64(9999)

	m.mutex.RLock()
	internalMem := m.nodes["node-copy"].Devices["NVIDIA"][0].Devmem
	m.mutex.RUnlock()

	if internalMem == int64(9999) {
		t.Errorf("GetNode returned a live pointer instead of a deep copy: internal Devmem was mutated to %d", internalMem)
	}

	got.Node.Name = "mutated-name"

	m.mutex.RLock()
	internalNodeName := m.nodes["node-copy"].Node.Name
	m.mutex.RUnlock()

	if internalNodeName == "mutated-name" {
		t.Errorf("GetNode returned a live Node pointer instead of a deep copy: internal Node.Name was mutated to %s", internalNodeName)
	}

	_, err = m.GetNode("nonexistent-node")
	if err == nil {
		t.Error("expected error for nonexistent node, got nil")
	}
}

// RegisterFromNodeAnnotations hands addNode a *corev1.Node straight from
// nodeLister.List, and cambricon's ReleaseNodeLock deletes an annotation from
// that same shared object. Storing the pointer left GetNode and ListNodes
// deep-copying it while that delete ran.
func TestAddNodeCopiesSharedNodeObject(t *testing.T) {
	m := newNodeManager()

	shared := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node1",
			Annotations: map[string]string{"cambricon.com/dsmlu.lock": "held"},
		},
	}
	m.addNode("node1", &device.NodeInfo{
		ID:   "node1",
		Node: shared,
		Devices: map[string][]device.DeviceInfo{
			"NVIDIA": {{ID: "dev-0", Count: 10, Devmem: 1024}},
		},
	})

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				delete(shared.Annotations, "cambricon.com/dsmlu.lock")
				shared.Annotations["cambricon.com/dsmlu.lock"] = "held"
			}
		}
	})

	wg.Go(func() {
		for range 20000 {
			if n, err := m.GetNode("node1"); err == nil && n.Node != nil {
				_ = n.Node.Annotations
			}
			_, _ = m.ListNodes()
		}
		close(stop)
	})

	wg.Wait()
}

// What the caller keeps must not reach into the manager, and vice versa.
func TestAddNodeStoresDetachedCopy(t *testing.T) {
	m := newNodeManager()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{"k": "v"}},
	}
	info := &device.NodeInfo{
		ID:   "node1",
		Node: node,
		Devices: map[string][]device.DeviceInfo{
			"NVIDIA": {{ID: "dev-0", Count: 10, Devmem: 1024}},
		},
	}
	m.addNode("node1", info)

	// mutate everything the caller still holds
	node.Annotations["k"] = "tampered"
	info.Devices["NVIDIA"][0].Devmem = 9999

	got, err := m.GetNode("node1")
	assert.NilError(t, err)
	assert.Equal(t, "v", got.Node.Annotations["k"])
	assert.Equal(t, int64(1024), got.Devices["NVIDIA"][0].Devmem)

	// and the update path must copy too
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{"k": "v2"}},
	}
	info2 := &device.NodeInfo{
		ID:   "node1",
		Node: node2,
		Devices: map[string][]device.DeviceInfo{
			"NVIDIA": {{ID: "dev-0", Count: 10, Devmem: 2048}},
		},
	}
	m.addNode("node1", info2)
	node2.Annotations["k"] = "tampered2"
	info2.Devices["NVIDIA"][0].Devmem = 7777

	got, err = m.GetNode("node1")
	assert.NilError(t, err)
	assert.Equal(t, "v2", got.Node.Annotations["k"])
	assert.Equal(t, int64(2048), got.Devices["NVIDIA"][0].Devmem)
}

func TestCopyForScoringCopiesOnlyDevices(t *testing.T) {
	usage := (*newBenchmarkNodes(1, 2))["node-0"]
	cp := usage.copyForScoring()

	assert.Assert(t, cp.Node == usage.Node)
	assert.Assert(t, cp.NodeInfo == usage.NodeInfo)
	cp.Devices.DeviceLists[0].Device.Used++
	assert.Equal(t, usage.Devices.DeviceLists[0].Device.Used, int64(0))
}

// scoreNode shares Node and NodeInfo with its scratch copies, so it must
// never write to them, including across init containers.
func TestScoreNodeLeavesNodeAndNodeInfoUnchanged(t *testing.T) {
	for _, initContainers := range []int{0, 2} {
		usage := (*newBenchmarkNodes(1, 4))["node-0"]
		node, nodeInfo := usage.Node.DeepCopy(), usage.NodeInfo.Node.DeepCopy()

		result := (&Scheduler{}).scoreNode("node-0", usage, newBenchmarkRequests(initContainers), newBenchmarkPod(initContainers),
			util.NodeSchedulerPolicyBinpack.String(), nil, util.DefaultDeviceScoringWeights())
		assert.NilError(t, result.err)
		assert.Assert(t, result.score != nil, result.reason)
		assert.DeepEqual(t, usage.Node, node)
		assert.DeepEqual(t, usage.NodeInfo.Node, nodeInfo)
	}
}
