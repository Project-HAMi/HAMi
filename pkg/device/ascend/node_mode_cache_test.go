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

package ascend

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

func TestCheckHealthRefreshesNodeModeChanges(t *testing.T) {
	const vendor = "ascend-mode-cache-test"
	const resourceName = "huawei.com/ascend-mode-cache-test"
	dev := Devices{config: VNPUConfig{ResourceName: resourceName}, nodeRegisterAnno: "example.com/register"}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ascend-mode-test", Annotations: map[string]string{
		dev.nodeRegisterAnno: `[{"id":"gpu-0","devcore":20,"health":true}]`,
	}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{resourceName: resource.MustParse("1")}}}
	device.ForgetRegisteredDevices(vendor, node.Name)
	t.Cleanup(func() { device.ForgetRegisteredDevices(vendor, node.Name) })
	check := func(wantUpdate bool, wantCores int64) {
		t.Helper()
		healthy, update := dev.CheckHealth(vendor, node)
		if !healthy || update != wantUpdate {
			t.Fatalf("CheckHealth = (%t, %t), want (true, %t), annotations=%v", healthy, update, wantUpdate, node.Annotations)
		}
		cards, err := dev.GetNodeDevices(*node)
		if err != nil || len(cards) != 1 || cards[0].Devcore != wantCores {
			t.Fatalf("GetNodeDevices = %v, %v; want one card with %d cores", cards, err, wantCores)
		}
	}
	check(true, 20)
	check(false, 20)
	node.Annotations["example.com/unrelated"] = "changed"
	check(false, 20)
	node.Annotations[VNPUNodeSelectorAnnotation] = "true"
	check(true, 100)
	check(false, 100)
	node.Annotations[VNPUNodeENPUAnnotation] = "true"
	check(true, 100) // Fit also distinguishes the two capabilities.
	node.Annotations[VNPUNodeSelectorAnnotation] = "false"
	check(true, 100)
	delete(node.Annotations, VNPUNodeENPUAnnotation)
	check(true, 20)
	check(false, 20)
}

func TestCheckHealthRefreshesModeOverrideAgainstDefault(t *testing.T) {
	const vendor = "ascend-mode-default-test"
	const resourceName = "huawei.com/ascend-mode-default-test"
	dev := Devices{config: VNPUConfig{ResourceName: resourceName}, nodeRegisterAnno: "example.com/register", vnpuMode: VNPUModeHamiCore}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ascend-mode-default-test", Annotations: map[string]string{
		dev.nodeRegisterAnno: `[{"id":"gpu-0","devcore":20,"health":true}]`,
	}}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{resourceName: resource.MustParse("1")}}}
	device.ForgetRegisteredDevices(vendor, node.Name)
	t.Cleanup(func() { device.ForgetRegisteredDevices(vendor, node.Name) })
	if _, changed := dev.CheckHealth(vendor, node); !changed {
		t.Fatal("initial node was not registered")
	}
	node.Annotations[VNPUNodeSelectorAnnotation] = "false"
	if _, changed := dev.CheckHealth(vendor, node); !changed {
		t.Fatal("disabling the default capability did not refresh the node")
	}
	cards, err := dev.GetNodeDevices(*node)
	if err != nil || len(cards) != 1 || cards[0].Devcore != 20 {
		t.Fatalf("node did not return to hardware core units: %v, %v", cards, err)
	}
	delete(node.Annotations, VNPUNodeSelectorAnnotation)
	if _, changed := dev.CheckHealth(vendor, node); !changed {
		t.Fatal("removing the override did not restore the default capability")
	}
}
