/*
 * Copyright (c) 2026, HAMi.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package nvidia

import (
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func vulkanTestDevice() *NvidiaGPUDevices {
	return &NvidiaGPUDevices{
		config: NvidiaConfig{
			ResourceCountName:            "nvidia.com/gpu",
			ResourceMemoryName:           "nvidia.com/gpumem",
			ResourceCoreName:             "nvidia.com/gpucores",
			ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage",
		},
	}
}

func gpuContainer(env ...corev1.EnvVar) *corev1.Container {
	return &corev1.Container{
		Env: env,
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				"nvidia.com/gpu": *resource.NewQuantity(1, resource.BinarySI),
			},
		},
	}
}

func vulkanPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{VulkanEnableAnno: "true"}}}
}

func envValues(ctr *corev1.Container, name string) []string {
	var out []string
	for _, e := range ctr.Env {
		if e.Name == name {
			out = append(out, e.Value)
		}
	}
	return out
}

func TestMutateAdmission_Vulkan(t *testing.T) {
	t.Run("annotation adds graphics and enable env", func(t *testing.T) {
		ctr := gpuContainer()
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.DeepEqual(t, envValues(ctr, NvidiaDriverCapsEnvVar), []string{"compute,utility,graphics"})
		assert.DeepEqual(t, envValues(ctr, HamiVulkanEnvVar), []string{"1"})
	})

	t.Run("existing capabilities are kept", func(t *testing.T) {
		ctr := gpuContainer(corev1.EnvVar{Name: NvidiaDriverCapsEnvVar, Value: "compute,utility"})
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.DeepEqual(t, envValues(ctr, NvidiaDriverCapsEnvVar), []string{"compute,utility,graphics"})
	})

	t.Run("enable env is not duplicated", func(t *testing.T) {
		ctr := gpuContainer(corev1.EnvVar{Name: HamiVulkanEnvVar, Value: "1"})
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.DeepEqual(t, envValues(ctr, HamiVulkanEnvVar), []string{"1"})
	})

	t.Run("annotation enables the layer in the loader", func(t *testing.T) {
		ctr := gpuContainer()
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.DeepEqual(t, envValues(ctr, VkLoaderLayersEnableEnvVar), []string{VulkanLayerName})
	})

	t.Run("existing loader layer list is extended", func(t *testing.T) {
		ctr := gpuContainer(corev1.EnvVar{Name: VkLoaderLayersEnableEnvVar, Value: "VK_LAYER_foo"})
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.DeepEqual(t, envValues(ctr, VkLoaderLayersEnableEnvVar), []string{"VK_LAYER_foo," + VulkanLayerName})
	})

	t.Run("no annotation leaves env unchanged", func(t *testing.T) {
		ctr := gpuContainer()
		_, err := vulkanTestDevice().MutateAdmission(ctr, &corev1.Pod{})
		assert.NilError(t, err)
		assert.Equal(t, len(envValues(ctr, NvidiaDriverCapsEnvVar)), 0)
		assert.Equal(t, len(envValues(ctr, HamiVulkanEnvVar)), 0)
		assert.Equal(t, len(envValues(ctr, VkLoaderLayersEnableEnvVar)), 0)
	})

	t.Run("container without GPU resource is not changed", func(t *testing.T) {
		ctr := &corev1.Container{}
		_, err := vulkanTestDevice().MutateAdmission(ctr, vulkanPod())
		assert.NilError(t, err)
		assert.Equal(t, len(envValues(ctr, HamiVulkanEnvVar)), 0)
	})
}

func TestMergeGraphicsCap(t *testing.T) {
	cases := map[string]string{
		"":                           "compute,utility,graphics",
		"   ":                        "compute,utility,graphics",
		", , ,":                      "compute,utility,graphics",
		"all":                        "all",
		"compute,all,utility":        "compute,all,utility",
		"compute,graphics,utility":   "compute,graphics,utility",
		"compute, compute , utility": "compute,utility,graphics",
		"compute":                    "compute,graphics",
		"compute,utility":            "compute,utility,graphics",
	}
	for in, want := range cases {
		assert.Equal(t, mergeGraphicsCap(in), want, "input %q", in)
	}
}

func TestAddLoaderLayer(t *testing.T) {
	cases := map[string]string{
		"":                                 VulkanLayerName,
		" ":                                VulkanLayerName,
		"VK_LAYER_foo":                     "VK_LAYER_foo," + VulkanLayerName,
		VulkanLayerName:                    VulkanLayerName,
		"VK_LAYER_foo, " + VulkanLayerName: "VK_LAYER_foo, " + VulkanLayerName,
		"~all~":                            "~all~",
		"~implicit~":                       "~implicit~",
		"*":                                "*",
	}
	for in, want := range cases {
		assert.Equal(t, addLoaderLayer(in), want, "input %q", in)
	}
}
