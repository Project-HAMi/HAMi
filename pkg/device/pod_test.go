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

package device

import (
	"reflect"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestPodInfo(t *testing.T) {
	tests := []struct {
		name     string
		podInfo  PodInfo
		expected PodInfo
	}{
		{
			name:     "Empty podInfo",
			podInfo:  PodInfo{},
			expected: PodInfo{},
		},
		{
			name: "Filled podInfo",
			podInfo: PodInfo{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "my-pod",
						UID:       k8stypes.UID("12345678"),
					},
				},
				NodeID: "node1",
				Devices: PodDevices{
					"device1": {
						{
							{
								Idx: 1,
							},
						},
					},
				},
			},
			expected: PodInfo{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "my-pod",
						UID:       k8stypes.UID("12345678"),
					},
				},
				NodeID: "node1",
				Devices: PodDevices{
					"device1": {
						{
							{
								Idx: 1,
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !reflect.DeepEqual(tt.podInfo, tt.expected) {
				t.Errorf("Expected %v, got %v", tt.expected, tt.podInfo)
			}
		})
	}
}

func TestGetScheduledPods(t *testing.T) {
	podManager := &PodManager{
		pods:  make(map[k8stypes.UID]*PodInfo),
		mutex: sync.RWMutex{},
	}

	pod1 := &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod1",
				UID:       k8stypes.UID("uid1"),
			},
		},
		NodeID:  "node1",
		Devices: PodDevices{"device1": {{}}},
	}
	pod2 := &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod2",
				UID:       k8stypes.UID("uid2"),
			},
		},

		NodeID:  "node2",
		Devices: PodDevices{"device2": {{}}},
	}
	podManager.pods[pod1.UID] = pod1
	podManager.pods[pod2.UID] = pod2

	scheduledPods, err := podManager.GetScheduledPods()

	require.NoError(t, err, "GetScheduledPods should not return an error")
	assert.NotNil(t, scheduledPods, "The result should not be nil")
	assert.Len(t, scheduledPods, 2, "The number of scheduled pods should be 2")

	expectedPods := map[k8stypes.UID]*PodInfo{
		pod1.UID: pod1,
		pod2.UID: pod2,
	}
	for uid, pod := range scheduledPods {
		expectedPod := expectedPods[uid]
		assert.NotNil(t, expectedPod, "Pod with UID %s should exist in the expected pods", uid)
		assert.Equal(t, expectedPod.Namespace, pod.Namespace, "Namespace should match")
		assert.Equal(t, expectedPod.Name, pod.Name, "Name should match")
		assert.Equal(t, expectedPod.UID, pod.UID, "UID should match")
		assert.Equal(t, expectedPod.NodeID, pod.NodeID, "NodeID should match")
		assert.Equal(t, expectedPod.Devices, pod.Devices, "Devices should match")
	}
}

func TestGetPod(t *testing.T) {
	podManager := NewPodManager()

	podManager.pods["uid1"] = &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod1",
				UID:       k8stypes.UID("uid1"),
			},
		},
		NodeID:  "node1",
		Devices: PodDevices{"device1": {{}}},
	}

	podManager.pods["uid2"] = &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod2",
				UID:       k8stypes.UID("uid2"),
			},
		},
		NodeID:  "node2",
		Devices: PodDevices{"device2": {{}}},
	}

	for _, ts := range []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "test pod exist",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "pod1",
					UID:       k8stypes.UID("uid1"),
				},
			},
			expected: true,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			_, ok := podManager.GetPod(ts.pod)

			if ok != ts.expected {
				t.Errorf("Expected %v, got %v", ts.expected, ok)
			}
		})
	}
}

func TestAddPod(t *testing.T) {
	podManager := NewPodManager()
	podManager.pods["uid1"] = &PodInfo{
		Pod: &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod1",
				UID:       k8stypes.UID("uid1"),
			},
		},
		NodeID:  "node1",
		Devices: PodDevices{"device1": {{}}},
	}

	for _, ts := range []struct {
		name   string
		pod    *corev1.Pod
		node   string
		podDev PodDevices

		expectedPods map[k8stypes.UID]*PodInfo
	}{
		{
			name: "test pod exist",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "pod2",
					UID:       k8stypes.UID("uid2"),
				},
			},
			node:   "node2",
			podDev: PodDevices{"device2": {{}}},

			expectedPods: map[k8stypes.UID]*PodInfo{
				"uid1": {
					Pod: &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "default",
							Name:      "pod1",
							UID:       k8stypes.UID("uid1"),
						},
					},
					NodeID:  "node1",
					Devices: PodDevices{"device1": {{}}},
				},
				"uid2": {
					Pod: &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: "default",
							Name:      "pod2",
							UID:       k8stypes.UID("uid2"),
						},
					},
					NodeID:  "node2",
					Devices: PodDevices{"device2": {{}}},
				},
			},
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			podManager.AddPod(ts.pod, ts.node, ts.podDev)

			if !reflect.DeepEqual(podManager.pods, ts.expectedPods) {
				t.Errorf("Expected %v, got %v", ts.expectedPods, podManager.pods)
			}
		})
	}
}

func TestAddPod_UpdateExistingDevices(t *testing.T) {
	podManager := NewPodManager()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
			UID:       k8stypes.UID("uid1"),
		},
	}

	added := podManager.AddPod(pod, "node1", PodDevices{"device1": {{}}})
	assert.True(t, added, "AddPod should report true for a new pod")

	updatedAgain := podManager.AddPod(pod, "node2", PodDevices{"device1": {{{UUID: "GPU-1"}}}})
	assert.False(t, updatedAgain, "AddPod should report false when the pod already exists")

	pi, ok := podManager.GetPod(pod)
	assert.True(t, ok)
	assert.Equal(t, "node2", pi.NodeID, "NodeID should be refreshed with the latest pod state")
	assert.Equal(t, PodDevices{"device1": {{{UUID: "GPU-1"}}}}, pi.Devices, "Devices should be replaced with the new value")
}

func TestDelPod(t *testing.T) {
	podManager := NewPodManager()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
			UID:       k8stypes.UID("uid1"),
		},
	}
	podManager.AddPod(pod, "node1", PodDevices{"device1": {{}}})

	_, ok := podManager.GetPod(pod)
	assert.True(t, ok, "pod should be present before deletion")

	podManager.DelPod(pod)
	_, ok = podManager.GetPod(pod)
	assert.False(t, ok, "pod should be absent after deletion")

	assert.NotPanics(t, func() {
		podManager.DelPod(pod)
	})

	unknownPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "ghost-pod",
			UID:       k8stypes.UID("uid-ghost"),
		},
	}
	assert.NotPanics(t, func() {
		podManager.DelPod(unknownPod)
	})
}

func TestListPodsUID(t *testing.T) {
	podManager := NewPodManager()

	uids, err := podManager.ListPodsUID()
	require.NoError(t, err)
	assert.Empty(t, uids, "expected no pods when the manager is empty")

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
			UID:       k8stypes.UID("uid1"),
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod2",
			UID:       k8stypes.UID("uid2"),
		},
	}
	podManager.AddPod(pod1, "node1", PodDevices{"device1": {{}}})
	podManager.AddPod(pod2, "node2", PodDevices{"device2": {{}}})

	uids, err = podManager.ListPodsUID()
	require.NoError(t, err)
	assert.Len(t, uids, 2, "expected one entry per tracked pod")

	gotUIDs := make(map[k8stypes.UID]bool, len(uids))
	for _, p := range uids {
		gotUIDs[p.UID] = true
	}
	assert.True(t, gotUIDs[pod1.UID], "expected pod1's UID to be present")
	assert.True(t, gotUIDs[pod2.UID], "expected pod2's UID to be present")
}

func TestAddPodRefreshesExistingPodObject(t *testing.T) {
	podManager := NewPodManager()
	uid := k8stypes.UID("uid1")
	original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default",
		Name:      "pod1",
		UID:       uid,
		Annotations: map[string]string{
			"hami.io/vgpu-mig-allocations": `[{"profile":"1g.5gb"}]`,
		},
	}}
	assert.True(t, podManager.AddPod(original, "node1", PodDevices{"device1": {{}}}))

	updated := original.DeepCopy()
	updated.Annotations["hami.io/vgpu-mig-allocations"] = `[{"profile":"1g.5gb","placement":{"start":6,"size":1}}]`
	devices := PodDevices{"device1": {{{UUID: "GPU-1"}}}}
	assert.False(t, podManager.AddPod(updated, "node1", devices), "refreshing an existing pod must not add quota usage again")

	cached, ok := podManager.GetPod(updated)
	assert.True(t, ok)
	assert.Equal(t, updated.Annotations, cached.Annotations)
	assert.Equal(t, devices, cached.Devices)
}

func TestUpdatePod(t *testing.T) {
	podManager := NewPodManager()

	originalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod1",
			UID:       k8stypes.UID("uid1"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	podManager.pods["uid1"] = &PodInfo{
		Pod:     originalPod,
		NodeID:  "node1",
		Devices: PodDevices{"device1": {{}}},
	}

	for _, ts := range []struct {
		name               string
		updatedPod         *corev1.Pod
		expectInCache      bool
		expectNodeID       string
		expectDevices      PodDevices
		expectDelTimestamp bool
	}{
		{
			name: "update terminating pod preserves NodeID and Devices",
			updatedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "default",
					Name:              "pod1",
					UID:               k8stypes.UID("uid1"),
					DeletionTimestamp: func() *metav1.Time { t := metav1.Now(); return &t }(),
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			expectInCache:      true,
			expectNodeID:       "node1",
			expectDevices:      PodDevices{"device1": {{}}},
			expectDelTimestamp: true,
		},
		{
			name: "update non-existent pod is a no-op",
			updatedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "ghost-pod",
					UID:       k8stypes.UID("uid-ghost"),
				},
			},
			expectInCache: false,
		},
	} {
		t.Run(ts.name, func(t *testing.T) {
			podManager.UpdatePod(ts.updatedPod)

			pi, ok := podManager.pods[ts.updatedPod.UID]
			assert.Equal(t, ts.expectInCache, ok)

			if ts.expectInCache {
				assert.Equal(t, ts.expectNodeID, pi.NodeID, "NodeID must be preserved")
				assert.Equal(t, ts.expectDevices, pi.Devices, "Devices must be preserved")
				assert.Equal(t, ts.expectDelTimestamp, pi.DeletionTimestamp != nil, "DeletionTimestamp should be updated")
			}
		})
	}
}

func TestPodInfoSnapshot(t *testing.T) {
	tests := []struct {
		name     string
		original *PodInfo
	}{
		{
			name:     "nil input",
			original: nil,
		},
		{
			name:     "empty struct",
			original: &PodInfo{},
		},
		{
			name: "fully populated",
			original: &PodInfo{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "my-pod",
						UID:       k8stypes.UID("12345678"),
					},
				},
				NodeID: "node1",
				Devices: PodDevices{
					"NVIDIA": {
						{
							ContainerDevice{UUID: "GPU-0", Type: "NVIDIA", Usedmem: 100, Usedcores: 10, Slots: 3},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			copy := tt.original.Snapshot()

			if tt.original == nil {
				if copy != nil {
					t.Fatalf("expected nil, got %v", copy)
				}
				return
			}

			assert.Equal(t, tt.original.NodeID, copy.NodeID)
			assert.Equal(t, tt.original.Devices, copy.Devices)
			if tt.original.Pod != nil {
				assert.Equal(t, tt.original.Name, copy.Name)
			}

			if tt.original.Pod != nil {
				assert.Same(t, tt.original.Pod, copy.Pod, "Pod pointer should be shared with the snapshot")
			}

			// Manager-owned fields remain independent of the snapshot.
			originalNodeID := tt.original.NodeID
			copy.NodeID = "mutated-node"
			assert.Equal(t, tt.original.NodeID, originalNodeID)
			if copy.Devices == nil {
				copy.Devices = make(PodDevices)
			}
			copy.Devices["AMD"] = PodSingleDevice{
				ContainerDevices{{UUID: "AMD-0", Type: "AMD"}},
			}
			_, exists := tt.original.Devices["AMD"]
			assert.False(t, exists, "original Devices should not have AMD key")
		})
	}
}

func TestPodDevicesDeepCopy(t *testing.T) {
	original := PodDevices{
		"NVIDIA": {
			{
				ContainerDevice{UUID: "GPU-0", Type: "NVIDIA", Usedmem: 100, Usedcores: 10, Slots: 3},
			},
		},
	}

	copy := original.DeepCopy()

	// 1. Copy must be deeply equal to original.
	assert.Equal(t, original, copy)

	// 2. Mutating the copy must not affect the original.
	copy["AMD"] = PodSingleDevice{
		ContainerDevices{{UUID: "AMD-0", Type: "AMD"}},
	}
	copy["NVIDIA"][0][0].UUID = "mutated-gpu"

	_, exists := original["AMD"]
	assert.False(t, exists, "original should not have AMD key")
	assert.Equal(t, "GPU-0", original["NVIDIA"][0][0].UUID)
}

func TestPodSingleDeviceDeepCopy(t *testing.T) {
	original := PodSingleDevice{
		{
			ContainerDevice{UUID: "GPU-0", Type: "NVIDIA", Usedmem: 100, Usedcores: 10},
		},
		{
			ContainerDevice{UUID: "GPU-1", Type: "NVIDIA", Usedmem: 200, Usedcores: 20},
		},
	}

	copy := original.DeepCopy()

	// 1. Copy must be deeply equal to original.
	assert.Equal(t, original, copy)

	// 2. Mutating the copy must not affect the original.
	copy[0][0].UUID = "mutated-gpu"

	assert.Equal(t, "GPU-0", original[0][0].UUID)
}

func TestContainerDevicesDeepCopy(t *testing.T) {
	original := ContainerDevices{
		{UUID: "GPU-0", Type: "NVIDIA", Usedmem: 100, Usedcores: 10},
		{UUID: "GPU-1", Type: "NVIDIA", Usedmem: 200, Usedcores: 20},
	}

	copy := original.DeepCopy()

	// 1. Copy must be deeply equal to original.
	assert.Equal(t, original, copy)

	// 2. Mutating the copy must not affect the original.
	copy[0].UUID = "mutated-gpu"

	assert.Equal(t, "GPU-0", original[0].UUID)
}

func TestContainerDeviceDeepCopy(t *testing.T) {
	original := ContainerDevice{
		Idx:        0,
		UUID:       "GPU-0",
		Type:       "NVIDIA",
		Usedmem:    100,
		Usedcores:  10,
		CustomInfo: map[string]any{"key1": "value1"},
	}

	copy := original.DeepCopy()

	// 1. Copy must be deeply equal to original.
	assert.Equal(t, original, copy)

	// 2. Mutating the copy must not affect the original.
	copy.UUID = "mutated-gpu"
	copy.CustomInfo["key2"] = "value2"

	assert.Equal(t, "GPU-0", original.UUID)
	_, exists := original.CustomInfo["key2"]
	assert.False(t, exists, "original CustomInfo should not have key2")
}

func TestListPodsInfoReturnsSnapshot(t *testing.T) {
	pm := NewPodManager()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", Name: "p", Namespace: "ns"}}
	pm.AddPod(pod, "node-1", PodDevices{"dev": {{{UUID: "GPU-0"}}}})

	listed := pm.ListPodsInfo()
	assert.Len(t, listed, 1)

	listed[0].NodeID = "mutated"
	listed[0].Devices["dev"][0][0].UUID = "mutated"

	inner := pm.pods[k8stypes.UID("uid-1")]
	assert.Equal(t, "node-1", inner.NodeID)
	assert.Equal(t, "GPU-0", inner.Devices["dev"][0][0].UUID)
}

func TestTakeAndDeletePodIsAtomic(t *testing.T) {
	pm := NewPodManager()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", Name: "p", Namespace: "ns"}}
	pm.AddPod(pod, "node-1", PodDevices{})
	pi1, ok1 := pm.TakeAndDeletePod(pod)
	pi2, ok2 := pm.TakeAndDeletePod(pod)
	assert.True(t, ok1)
	assert.NotNil(t, pi1)
	assert.False(t, ok2)
	assert.Nil(t, pi2)
}

// The metrics collector scrapes on its own goroutine while the pod informer
// keeps calling AddPod. Copying only the map would leave the collector holding
// the stored *PodInfo, whose Devices field AddPod rewrites in place.
func TestGetScheduledPodsCopiesEntries(t *testing.T) {
	pm := NewPodManager()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "copy-uid",
			Name:      "copy-pod",
			Namespace: "default",
		},
	}
	devices := func(mem int64) PodDevices {
		return PodDevices{
			"NVIDIA": PodSingleDevice{{{UUID: "dev-0", Usedmem: mem, Usedcores: 10}}},
		}
	}
	pm.AddPod(pod, "node1", devices(1))

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Go(func() {
		for i := int64(0); ; i++ {
			select {
			case <-stop:
				return
			default:
				pm.AddPod(pod, "node1", devices(i))
			}
		}
	})

	wg.Go(func() {
		for range 20000 {
			scheduled, _ := pm.GetScheduledPods()
			for _, pi := range scheduled {
				for _, single := range pi.Devices {
					for _, ctr := range single {
						for _, d := range ctr {
							_ = d.Usedmem
							_ = pi.Namespace
						}
					}
				}
			}
		}
		close(stop)
	})

	wg.Wait()
}

// Mutating snapshot accounting fields must not affect the manager.
func TestGetScheduledPodsReturnsDetachedEntries(t *testing.T) {
	pm := NewPodManager()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "detach-uid", Name: "detach-pod", Namespace: "default"},
	}
	pm.AddPod(pod, "node1", PodDevices{
		"NVIDIA": PodSingleDevice{{{UUID: "dev-0", Usedmem: 100, Usedcores: 10}}},
	})

	scheduled, err := pm.GetScheduledPods()
	require.NoError(t, err)
	scheduled["detach-uid"].Devices["NVIDIA"][0][0].Usedmem = 999
	scheduled["detach-uid"].NodeID = "tampered"

	again, _ := pm.GetScheduledPods()
	assert.Equal(t, int64(100), again["detach-uid"].Devices["NVIDIA"][0][0].Usedmem)
	assert.Equal(t, "node1", again["detach-uid"].NodeID)
}

func TestGetPodReturnsDetachedCopy(t *testing.T) {
	pm := NewPodManager()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "getpod-uid", Name: "getpod", Namespace: "default"},
	}
	pm.AddPod(pod, "node1", PodDevices{
		"NVIDIA": PodSingleDevice{{{UUID: "dev-0", Usedmem: 100, Usedcores: 10}}},
	})

	pi, ok := pm.GetPod(pod)
	assert.True(t, ok)
	pi.Devices["NVIDIA"][0][0].Usedmem = 999
	pi.NodeID = "tampered"

	again, ok := pm.GetPod(pod)
	assert.True(t, ok)
	assert.Equal(t, int64(100), again.Devices["NVIDIA"][0][0].Usedmem)
	assert.Equal(t, "node1", again.NodeID)

	missing, ok := pm.GetPod(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "nope"}})
	assert.False(t, ok)
	assert.Nil(t, missing)
}

// The UID keys the cache, but /filter and /bind take the UID, name and
// namespace from the request body as three independent fields. Pairing a live
// pod's UID with some other name must not free that pod's devices.
func TestTakeAndDeletePodRejectsMismatchedIdentity(t *testing.T) {
	pm := NewPodManager()
	victim := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "victim-uid", Name: "victim", Namespace: "team-a"}}
	pm.AddPod(victim, "gpu-node-1", PodDevices{})

	forged := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "victim-uid", Name: "does-not-exist", Namespace: "team-b"}}
	pi, ok := pm.TakeAndDeletePod(forged)
	assert.False(t, ok)
	assert.Nil(t, pi)

	_, stillCached := pm.GetPod(victim)
	assert.True(t, stillCached, "the victim's reservation was dropped by a request naming another pod")
}

func TestUpdatePodDevice(t *testing.T) {
	pm := NewPodManager()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "update-uid", Name: "update-pod", Namespace: "default"},
	}
	initialDevs := PodDevices{
		"NVIDIA": PodSingleDevice{{{UUID: "gpu-0", Usedmem: 4096, Usedcores: 50}}},
	}
	updatedDevs := PodDevices{
		"NVIDIA": PodSingleDevice{{{UUID: "gpu-0", Usedmem: 2048, Usedcores: 25}}},
	}

	old, ok := pm.UpdatePodDevice(pod, updatedDevs)
	assert.False(t, ok)
	assert.Nil(t, old)

	pm.AddPod(pod, "node1", initialDevs)

	old, ok = pm.UpdatePodDevice(pod, updatedDevs)
	assert.True(t, ok)
	assert.Equal(t, int64(4096), old["NVIDIA"][0][0].Usedmem)

	pi, exists := pm.GetPod(pod)
	assert.True(t, exists)
	assert.True(t, pi.InitContainerResourceReleased)
	assert.Equal(t, int64(2048), pi.Devices["NVIDIA"][0][0].Usedmem)
	assert.Equal(t, int64(25), pi.Devices["NVIDIA"][0][0].Usedcores)
}

func TestListPodsInfoForNodes(t *testing.T) {
	manager := NewPodManager()
	podA := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "a"}}
	podB := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "b"}}
	alloc := PodDevices{"gpu": {{{UUID: "gpu-1", Usedmem: 10}}}}
	require.True(t, manager.AddPodWithRawDevices(podA, "node-a", alloc, alloc))
	require.True(t, manager.AddPod(podB, "node-b", alloc))

	selected := []string{"node-a", "node-a"}
	got := manager.ListPodsInfoForNodes(&selected)
	require.Len(t, got, 1)
	require.Equal(t, podA.UID, got[0].UID)
	got[0].Devices["gpu"][0][0].Usedmem = 99
	got[0].RawDevices["gpu"][0][0].Usedmem = 99
	stored, ok := manager.GetPod(podA)
	require.True(t, ok)
	require.EqualValues(t, 10, stored.Devices["gpu"][0][0].Usedmem)
	require.EqualValues(t, 10, stored.RawDevices["gpu"][0][0].Usedmem)
	require.Len(t, manager.ListPodsInfoForNodes(nil), 2)
	require.Empty(t, manager.ListPodsInfoForNodes(&[]string{}))
	require.Empty(t, manager.ListPodsInfoForNodes(&[]string{"missing"}))

	manager.AddPod(podA, "node-b", alloc)
	require.Empty(t, manager.ListPodsInfoForNodes(&selected))
	require.Len(t, manager.ListPodsInfoForNodes(&[]string{"node-b"}), 2)
	manager.DelPod(podB)
	require.Len(t, manager.ListPodsInfo(), 1)
}
