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

package plugin

import (
	"os"

	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/info"
)

// vulkanManifestContainerPath is where the Vulkan loader looks for implicit
// layer manifests inside the container.
const vulkanManifestContainerPath = "/etc/vulkan/implicit_layer.d/hami.json"

// getVulkanLibPath returns the host path of the HAMi Vulkan layer library,
// preferring the versioned file the same way GetLibPath does for libvgpu.so.
func getVulkanLibPath() string {
	libPath := hostHookPath + "/vgpu/libvgpu_vk.so." + info.GetVersion()
	if _, err := os.Stat(libPath); os.IsNotExist(err) {
		libPath = hostHookPath + "/vgpu/libvgpu_vk.so"
	}
	return libPath
}

// appendVulkanLayerMounts exposes the HAMi Vulkan implicit layer to the
// container when vgpu-init.sh installed both the layer library and its
// manifest on the node. The manifest only enables the layer when the
// container sets HAMI_VULKAN_ENABLE=1, so containers that do not opt in are
// not affected. Nodes without the files keep the previous mounts unchanged.
func appendVulkanLayerMounts(mounts []*kubeletdevicepluginv1beta1.Mount) []*kubeletdevicepluginv1beta1.Mount {
	libPath := getVulkanLibPath()
	manifestPath := hostHookPath + "/vgpu/vulkan/implicit_layer.d/hami.json"
	if _, err := os.Stat(libPath); err != nil {
		return mounts
	}
	if _, err := os.Stat(manifestPath); err != nil {
		return mounts
	}
	return append(mounts,
		&kubeletdevicepluginv1beta1.Mount{
			ContainerPath: hostHookPath + "/vgpu/libvgpu_vk.so",
			HostPath:      libPath,
			ReadOnly:      true,
		},
		&kubeletdevicepluginv1beta1.Mount{
			ContainerPath: vulkanManifestContainerPath,
			HostPath:      manifestPath,
			ReadOnly:      true,
		},
	)
}
