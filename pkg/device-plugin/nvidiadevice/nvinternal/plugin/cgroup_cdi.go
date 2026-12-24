// Copyright 2026 The HAMi Authors.
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	cdspec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/Project-HAMi/HAMi/pkg/util"
)

const (
	cgroupCDIKind                = "hami.io/cgroup"
	cgroupCDIFilePrefix          = "hami-cgroup-"
	cgroupCDIPodUIDAnnotation    = "hami.io/pod-uid"
	cgroupCDIContainerAnnotation = "hami.io/container"
	cgroupCDIReconcileInterval   = 5 * time.Second
	defaultCgroupCDIRoot         = "/var/run/cdi"
)

func (plugin *NvidiaDevicePlugin) cgroupCDIDirectory() string {
	if plugin.cgroupCDIRoot != "" {
		return plugin.cgroupCDIRoot
	}
	return defaultCgroupCDIRoot
}

func cgroupCDIDeviceName(podUID, container string) string {
	sum := sha256.Sum256([]byte(podUID + "/" + container))
	return fmt.Sprintf("cg_%x", sum[:12])
}

func (plugin *NvidiaDevicePlugin) cgroupCDIPath(name string) string {
	return filepath.Join(plugin.cgroupCDIDirectory(), cgroupCDIFilePrefix+name+".json")
}

func cgroupCDISpec(podUID, container, name string, env map[string]string) ([]byte, error) {
	edits := make([]string, 0, len(env))
	for key, value := range env {
		edits = append(edits, key+"="+value)
	}
	slices.Sort(edits)
	spec := cdspec.Spec{
		Version: "0.6.0",
		Kind:    cgroupCDIKind,
		Annotations: map[string]string{
			cgroupCDIPodUIDAnnotation:    podUID,
			cgroupCDIContainerAnnotation: container,
		},
		Devices: []cdspec.Device{{
			Name: name,
			ContainerEdits: cdspec.ContainerEdits{
				Env: edits,
			},
		}},
	}
	return json.Marshal(spec)
}

func (plugin *NvidiaDevicePlugin) publishCgroupCDI(pod *corev1.Pod, ctr *corev1.Container, env map[string]string) (string, bool, error) {
	if pod == nil || pod.UID == "" {
		return "", false, fmt.Errorf("cgroup allocation requires a Pod UID")
	}
	if ctr == nil || ctr.Name == "" {
		return "", false, fmt.Errorf("cgroup allocation requires a container name")
	}
	name := cgroupCDIDeviceName(string(pod.UID), ctr.Name)
	data, err := cgroupCDISpec(string(pod.UID), ctr.Name, name, env)
	if err != nil {
		return name, false, err
	}
	if err := os.MkdirAll(plugin.cgroupCDIDirectory(), 0755); err != nil {
		return name, false, err
	}
	path := plugin.cgroupCDIPath(name)
	if old, err := os.ReadFile(path); err == nil {
		if string(old) == string(data) {
			return name, false, nil
		}
		return name, false, fmt.Errorf("refusing to replace mismatched cgroup CDI allocation %s", name)
	} else if !os.IsNotExist(err) {
		return name, false, err
	}
	if err := atomicMPSFile(path, data, 0644); err != nil {
		return name, false, err
	}
	return name, true, nil
}

func (plugin *NvidiaDevicePlugin) attachCgroupCDI(response *kubeletdevicepluginv1beta1.ContainerAllocateResponse, name string) error {
	cdiID := cgroupCDIKind + "=" + name
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDICRI) {
		response.CdiDevices = append(response.CdiDevices, &kubeletdevicepluginv1beta1.CDIDevice{Name: cdiID})
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDIAnnotations) {
		annos, err := plugin.getCDIDeviceAnnotations("cgroup", cdiID)
		if err != nil {
			return err
		}
		if response.Annotations == nil {
			response.Annotations = make(map[string]string)
		}
		for key, value := range annos {
			response.Annotations[key] = value
		}
	}
	return nil
}

func (plugin *NvidiaDevicePlugin) startCgroupCDI() error {
	if err := os.MkdirAll(plugin.cgroupCDIDirectory(), 0755); err != nil {
		return fmt.Errorf("cgroup CDI directory: %w", err)
	}
	plugin.recoverCgroupCDI()
	return nil
}

func (plugin *NvidiaDevicePlugin) recoverCgroupCDI() {
	live, err := plugin.liveCgroupCDINames()
	if err != nil {
		klog.ErrorS(err, "cgroup CDI recovery skipped; existing specs were kept")
		return
	}
	plugin.removeStaleCgroupCDI(live)
}

func (plugin *NvidiaDevicePlugin) runCgroupCDIReconciler() {
	timer := time.NewTicker(cgroupCDIReconcileInterval)
	defer timer.Stop()
	for {
		select {
		case <-plugin.runCtx.Done():
			return
		case <-timer.C:
		}
		plugin.reconcileCgroupCDI()
	}
}

func (plugin *NvidiaDevicePlugin) reconcileCgroupCDI() {
	if !plugin.applyMutex.TryLock() {
		return
	}
	defer plugin.applyMutex.Unlock()
	live, err := plugin.liveCgroupCDINames()
	if err != nil {
		return
	}
	plugin.removeStaleCgroupCDI(live)
}

func (plugin *NvidiaDevicePlugin) liveCgroupCDINames() (map[string]bool, error) {
	pods, err := plugin.listLiveNodePodSnapshot()
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool)
	for _, pod := range pods {
		if pod == nil || util.IsPodInTerminatedState(pod) {
			continue
		}
		for _, name := range cgroupPodContainerNames(pod) {
			live[cgroupCDIDeviceName(string(pod.UID), name)] = true
		}
	}
	return live, nil
}

func cgroupPodContainerNames(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers)+len(pod.Spec.EphemeralContainers))
	for _, ctr := range pod.Spec.InitContainers {
		names = append(names, ctr.Name)
	}
	for _, ctr := range pod.Spec.Containers {
		names = append(names, ctr.Name)
	}
	for _, ctr := range pod.Spec.EphemeralContainers {
		names = append(names, ctr.Name)
	}
	return names
}

func (plugin *NvidiaDevicePlugin) removeStaleCgroupCDI(live map[string]bool) {
	entries, err := os.ReadDir(plugin.cgroupCDIDirectory())
	if err != nil {
		if !os.IsNotExist(err) {
			klog.ErrorS(err, "cgroup CDI directory could not be listed")
		}
		return
	}
	for _, entry := range entries {
		name, ok := cgroupCDINameFromFile(entry.Name())
		if !ok || live[name] {
			continue
		}
		if err := plugin.removeCgroupCDI(name); err != nil {
			klog.ErrorS(err, "stale cgroup CDI spec was not removed", "name", name)
		}
	}
}

func cgroupCDINameFromFile(filename string) (string, bool) {
	if !strings.HasPrefix(filename, cgroupCDIFilePrefix) || !strings.HasSuffix(filename, ".json") {
		return "", false
	}
	name := strings.TrimSuffix(strings.TrimPrefix(filename, cgroupCDIFilePrefix), ".json")
	if name == "" {
		return "", false
	}
	return name, true
}

func (plugin *NvidiaDevicePlugin) rollbackCgroupCDI(names []string) {
	for _, name := range names {
		if err := plugin.removeCgroupCDI(name); err != nil {
			klog.ErrorS(err, "rollback cgroup CDI allocation", "name", name)
		}
	}
}

func (plugin *NvidiaDevicePlugin) removeCgroupCDI(name string) error {
	path := plugin.cgroupCDIPath(name)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var spec cdspec.Spec
	if json.Unmarshal(data, &spec) != nil || spec.Kind != cgroupCDIKind || len(spec.Devices) != 1 || spec.Devices[0].Name != name {
		return fmt.Errorf("refusing to remove unowned cgroup CDI file %s", name)
	}
	return os.Remove(path)
}
