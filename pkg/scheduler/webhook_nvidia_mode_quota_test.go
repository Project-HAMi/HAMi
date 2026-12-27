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
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
)

// Fit charges NVIDIA cores by GPU mode, so admission must not deny a pod over
// gpucores that Fit would not charge. Each case runs the same pod through
// admission and Fit under the same quota.
func TestWebhookNvidiaCoreQuotaByMode(t *testing.T) {
	const ns, coreName = "team-a", "nvidia.com/gpucores"
	mode := func(value string) map[string]string { return map[string]string{nvidia.AllocateMode: value} }
	card := func(mode string) *device.DeviceUsage {
		return &device.DeviceUsage{
			ID: "GPU-0", Type: nvidia.NvidiaGPUDevice, DeviceVendor: nvidia.NvidiaGPUDevice, Mode: mode,
			Health: true, Count: 10, Totalmem: 40960, Totalcore: 100,
		}
	}
	cgroup := func() *device.DeviceUsage { return card(nvidia.CgroupMode) }
	hamiCore := func() *device.DeviceUsage { return card(nvidia.HamiCoreMode) }
	mig := func() *device.DeviceUsage {
		d := card(nvidia.MigMode)
		d.MigProfiles = []device.MigProfile{{
			Name: "1g.5gb", MemoryMB: 5120, Core: 15, SliceCount: 1,
			Placements: []device.MigPlacement{{Start: 0, Size: 1}, {Start: 1, Size: 1}},
		}}
		return d
	}
	mps := func() *device.DeviceUsage {
		d := card(nvidia.CgroupMode)
		d.CustomInfo = map[string]any{
			nvidia.CgroupComputeModeKey: nvidia.CgroupComputeMPSV3,
			nvidia.MPSV3ComputeModeKey:  nvidia.MPSV3NamespaceCap,
			nvidia.MPSV3GeometryKey:     nvidia.MPSV3Geometry{SMs: 80, Chunk: 8},
		}
		return d
	}
	mpsOptIn := map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap}
	mpsOptInCgroup := map[string]string{nvidia.MPSV3ComputeModeAnnotation: nvidia.MPSV3NamespaceCap, nvidia.AllocateMode: nvidia.CgroupMode}
	staticSMs := map[string]string{nvidia.MPSV3SMCountAnnotation: "16"} // 20% of 80 SMs

	tests := []struct {
		name        string
		annotations map[string]string
		card        func() *device.DeviceUsage
		cores       string // empty leaves gpucores and gpumem out
		containers  int
		init        bool
		used, limit int64
		wantAdmit   bool
		wantFit     bool
		wantCharged int64 // checked when the pod fits
	}{
		{name: "cgroup count only", annotations: mode("cgroup"), card: cgroup, limit: 50, wantAdmit: true, wantFit: true},
		{name: "cgroup explicit cores", annotations: mode("cgroup"), card: cgroup, cores: "60", limit: 50, wantAdmit: true, wantFit: true},
		{name: "cgroup with a core quota of 0", annotations: mode("cgroup"), card: cgroup, cores: "60", wantAdmit: true, wantFit: true},
		{name: "cgroup two containers", annotations: mode("cgroup"), card: cgroup, cores: "60", containers: 2, limit: 50, wantAdmit: true, wantFit: true},
		{name: "cgroup init container", annotations: mode("cgroup"), card: cgroup, cores: "60", init: true, limit: 50, wantAdmit: true, wantFit: true},
		{name: "hami-core or cgroup", annotations: mode("hami-core, cgroup"), card: cgroup, cores: "60", limit: 50, wantAdmit: true, wantFit: true},
		{name: "hami-core or cgroup on a hami-core GPU", annotations: mode("hami-core, cgroup"), card: hamiCore, cores: "60", limit: 50, wantAdmit: true},

		{name: "mig", annotations: mode("mig"), card: mig, cores: "60", limit: 50, wantAdmit: true, wantFit: true, wantCharged: 15},
		{name: "mig two containers", annotations: mode("mig"), card: mig, cores: "60", containers: 2, limit: 30, wantAdmit: true, wantFit: true, wantCharged: 30},
		{name: "hami-core or mig", annotations: mode("hami-core,mig"), card: mig, cores: "60", limit: 50, wantAdmit: true, wantFit: true, wantCharged: 15},
		{name: "mig quota smaller than the slice is left to Fit", annotations: mode("mig"), card: mig, cores: "60", limit: 10, wantAdmit: true},
		{name: "mig quota used up", annotations: mode("mig"), card: mig, cores: "60", used: 50, limit: 50},

		{name: "mps cgroup annotation over quota is left to Fit", annotations: mode("cgroup"), card: mps, cores: "60", limit: 50, wantAdmit: true},
		{name: "mps opted in over quota", annotations: mpsOptIn, card: mps, cores: "60", limit: 50},
		{name: "mps opted in with cgroup annotation over quota", annotations: mpsOptInCgroup, card: mps, cores: "60", limit: 50},
		{name: "mps opted in within quota", annotations: mpsOptIn, card: mps, cores: "40", limit: 50, wantAdmit: true, wantFit: true, wantCharged: 40},
		{name: "mps static SMs", annotations: staticSMs, card: mps, cores: "60", limit: 50, wantAdmit: true, wantFit: true, wantCharged: 20},
		{name: "mps static SMs count only", annotations: staticSMs, card: mps, limit: 50, wantAdmit: true, wantFit: true, wantCharged: 20},
		{name: "mps static SMs quota used up", annotations: staticSMs, card: mps, cores: "60", used: 50, limit: 50},

		{name: "hami-core over quota", annotations: mode("hami-core"), card: hamiCore, cores: "60", limit: 50},
		{name: "hami-core within quota", annotations: mode("hami-core"), card: hamiCore, cores: "40", limit: 50, wantAdmit: true, wantFit: true, wantCharged: 40},
		{name: "no annotation over quota", card: hamiCore, cores: "60", limit: 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetQuotaManager(t)
			if err := initTestDevices(t, &config.Config{NvidiaConfig: nvidia.NvidiaConfig{
				ResourceCountName:            "nvidia.com/gpu",
				ResourceMemoryName:           "nvidia.com/gpumem",
				ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
				ResourceCoreName:             coreName,
				DefaultGPUNum:                1,
			}}); err != nil {
				t.Fatal(err)
			}
			qm := device.NewQuotaManager()
			qm.Quotas[ns] = &device.DeviceQuota{coreName: {Used: tt.used, Limit: tt.limit, LimitSet: true}}

			limits := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
			if tt.cores != "" {
				limits["nvidia.com/gpumem"] = resource.MustParse("4000")
				limits[coreName] = resource.MustParse(tt.cores)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: ns, UID: "p", Annotations: tt.annotations}}
			if tt.init {
				pod.Spec.InitContainers = []corev1.Container{{Name: "init", Resources: corev1.ResourceRequirements{Limits: limits.DeepCopy()}}}
				pod.Spec.Containers = []corev1.Container{{Name: "app"}}
			} else {
				for i := range max(tt.containers, 1) {
					pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
						Name: string(rune('a' + i)), Resources: corev1.ResourceRequirements{Limits: limits.DeepCopy()},
					})
				}
			}

			raw, err := json.Marshal(pod)
			if err != nil {
				t.Fatal(err)
			}
			wh, err := NewWebHook()
			if err != nil {
				t.Fatal(err)
			}
			resp := wh.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				UID: "u", Namespace: ns, Name: "p", Operation: admissionv1.Create, Object: runtime.RawExtension{Raw: raw},
			}})
			if resp.Allowed != tt.wantAdmit {
				t.Errorf("admitted = %v, want %v: %v", resp.Allowed, tt.wantAdmit, resp.Result)
			}

			nv := device.GetDevices()[nvidia.NvidiaGPUDevice]
			gpu := tt.card()
			allocated := device.PodDevices{}
			fit, reason := true, ""
			for _, ctrs := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
				for i := range ctrs {
					if _, err := nv.MutateAdmission(&ctrs[i], pod); err != nil {
						t.Fatal(err)
					}
					request, err := nv.GenerateResourceRequests(&ctrs[i])
					if err != nil {
						t.Fatal(err)
					}
					var devs device.ContainerDevices
					if fit && request.Nums > 0 {
						var got map[string]device.ContainerDevices
						fit, got, reason = nv.Fit([]*device.DeviceUsage{gpu}, request, pod, &device.NodeInfo{}, &allocated)
						if fit {
							devs = got[nvidia.NvidiaGPUDevice]
							if err := nv.AddResourceUsage(pod, gpu, &devs[0]); err != nil {
								t.Fatal(err)
							}
						}
					}
					allocated[nvidia.NvidiaGPUDevice] = append(allocated[nvidia.NvidiaGPUDevice], devs)
				}
			}
			if fit != tt.wantFit {
				t.Fatalf("Fit = %v, want %v: %s", fit, tt.wantFit, reason)
			}
			if fit && !resp.Allowed {
				t.Error("admission denied a pod that Fit accepts under the same quota")
			}
			if !fit {
				return
			}
			qm.AddUsage(pod, device.CollapseInitContainerUsage(pod, allocated))
			if charged := (*qm.GetResourceQuota()[ns])[coreName].Used - tt.used; charged != tt.wantCharged {
				t.Errorf("charged %d cores, want %d", charged, tt.wantCharged)
			}
		})
	}
}
