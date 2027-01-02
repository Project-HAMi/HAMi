// Copyright 2026 The HAMi Authors.
// SPDX-License-Identifier: Apache-2.0
package nvidia

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
)

// MatchesOperatingMode checks comma-separated mode tokens for an exact match.
func MatchesOperatingMode(requested, mode string) bool {
	for token := range strings.SplitSeq(requested, ",") {
		if strings.TrimSpace(token) == mode {
			return true
		}
	}
	return false
}

// MPSV3SMCountAnnotation selects real static SM partitions. All GPU containers
// in the Pod use the same SM count; absence selects percentage provisioning.
const MPSV3SMCountAnnotation = "hami.io/mps-sm-count"
const MPSV3GeometryKey = "mpsV3Geometry"
const MPSV3GPUSetKey = "mpsV3GPUSet"

const (
	MPSV3NamespaceCap          = "namespace-cap"
	MPSV3ServerTimeslice       = "server-timeslice"
	MPSV3ComputeModeAnnotation = "hami.io/mps-compute-mode"
	MPSV3ComputeModeKey        = "mpsV3ComputeStrategy"
	MPSV3SMShareableAnnotation = "hami.io/mps-sm-shareable"
	MPSV3SMMaxChunksAnnotation = "hami.io/mps-sm-max-chunks"
)

// MPSV3RequestAnnotations are the annotations MPSV3Request reads.
var MPSV3RequestAnnotations = []string{MPSV3ComputeModeAnnotation, MPSV3SMCountAnnotation, MPSV3SMShareableAnnotation, MPSV3SMMaxChunksAnnotation}

func requestsCgroupBackend(annotations map[string]string) bool {
	if MatchesOperatingMode(annotations[AllocateMode], CgroupMode) {
		return true
	}
	for _, key := range MPSV3RequestAnnotations {
		if _, ok := annotations[key]; ok {
			return true
		}
	}
	return false
}

const (
	mpsV3MemoryEnvPrefix = "NVIDIA_GPU_MEMORY_"
	mpsV3CUDAEnvPrefix   = "CUDA_MPS_"
)

func reservedMPSV3EnvName(name string) bool {
	return strings.HasPrefix(name, mpsV3MemoryEnvPrefix) || strings.HasPrefix(name, mpsV3CUDAEnvPrefix)
}

// ValidateMPSV3Environment rejects explicit overrides of the MPS and CDI hook settings.
// envFrom prefixes that already start with a reserved name are rejected because
// kubelet injects prefix+key after admission, which a ctr.Env-only check misses.
func ValidateMPSV3Environment(ctr *corev1.Container) error {
	if ctr == nil {
		return nil
	}
	for _, env := range ctr.Env {
		if reservedMPSV3EnvName(env.Name) {
			return fmt.Errorf("container %q sets reserved MPS environment variable %s", ctr.Name, env.Name)
		}
	}
	for _, source := range ctr.EnvFrom {
		if reservedMPSV3EnvName(source.Prefix) {
			return fmt.Errorf("container %q envFrom prefix %s can inject reserved MPS environment variables", ctr.Name, source.Prefix)
		}
	}
	return nil
}

type MPSV3NodeConfig struct {
	ComputeMode         string `json:"computeMode,omitempty" yaml:"computeMode,omitempty"`
	Timeslice           string `json:"timeslice,omitempty" yaml:"timeslice,omitempty"`
	TimesliceYieldLevel *int   `json:"timesliceYieldLevel,omitempty" yaml:"timesliceYieldLevel,omitempty"`
}

func (c MPSV3NodeConfig) Resolve() (MPSV3NodeConfig, error) {
	if c.ComputeMode == "" {
		c.ComputeMode = MPSV3NamespaceCap
	}
	if c.ComputeMode == MPSV3NamespaceCap {
		if c.Timeslice != "" || c.TimesliceYieldLevel != nil {
			return c, fmt.Errorf("MPS timeslice settings require %s", MPSV3ServerTimeslice)
		}
		return c, nil
	}
	if c.ComputeMode != MPSV3ServerTimeslice {
		return c, fmt.Errorf("unknown MPS compute mode %q", c.ComputeMode)
	}
	if c.Timeslice == "" {
		c.Timeslice = "default"
	}
	switch c.Timeslice {
	case "default", "short", "medium", "long":
	default:
		return c, fmt.Errorf("unknown MPS timeslice %q", c.Timeslice)
	}
	if c.TimesliceYieldLevel != nil && *c.TimesliceYieldLevel != 1 && *c.TimesliceYieldLevel != 2 {
		return c, fmt.Errorf("MPS timesliceYieldLevel must be omitted, 1 or 2")
	}
	return c, nil
}

type MPSV3SMPolicy struct {
	Shareable bool   `json:"shareable,omitempty"`
	MaxChunks string `json:"maxChunks,omitempty"`
}

func MPSV3Request(annotations map[string]string) (string, int64, MPSV3SMPolicy, error) {
	mode := MPSV3NamespaceCap
	if value, ok := annotations[MPSV3ComputeModeAnnotation]; ok {
		mode = value
	}
	var policy MPSV3SMPolicy
	if mode != MPSV3NamespaceCap && mode != MPSV3ServerTimeslice {
		return mode, 0, policy, fmt.Errorf("unknown MPS compute mode %q", mode)
	}
	sms, err := MPSV3RequestedSMs(annotations)
	if err != nil {
		return mode, 0, policy, err
	}
	shareable, hasShareable := annotations[MPSV3SMShareableAnnotation]
	maxChunks, hasMaxChunks := annotations[MPSV3SMMaxChunksAnnotation]
	if (sms > 0 && mode != MPSV3NamespaceCap) || (sms == 0 && (hasShareable || hasMaxChunks)) {
		return mode, 0, policy, fmt.Errorf("SM partition options require a static SM request in namespace-cap mode")
	}
	if hasShareable {
		switch shareable {
		case "true":
			policy.Shareable = true
		case "false":
		default:
			return mode, 0, policy, fmt.Errorf("%s must be true or false", MPSV3SMShareableAnnotation)
		}
	}
	if hasMaxChunks {
		if maxChunks != "unlimited" {
			n, err := strconv.ParseUint(maxChunks, 10, 32)
			if err != nil {
				return mode, 0, policy, fmt.Errorf("%s must be 0, a positive integer or unlimited", MPSV3SMMaxChunksAnnotation)
			}
			maxChunks = ""
			if n > 0 {
				maxChunks = strconv.FormatUint(n, 10)
			}
		}
		policy.MaxChunks = maxChunks
	}
	return mode, sms, policy, nil
}

func (p MPSV3SMPolicy) Elastic() bool {
	return p.Shareable || p.MaxChunks != ""
}

func (p MPSV3SMPolicy) Validate(g MPSV3Geometry, sms int64) error {
	chunks, remainder, err := g.Partition(sms)
	if err != nil {
		return err
	}
	if p.Elastic() && remainder {
		return fmt.Errorf("elastic SM partition requires a whole number of chunks")
	}
	if p.MaxChunks != "" && p.MaxChunks != "unlimited" {
		maxChunks, err := strconv.ParseInt(p.MaxChunks, 10, 64)
		if err != nil || maxChunks < chunks || maxChunks > g.SMs/g.Chunk {
			return fmt.Errorf("SM max chunks %q outside [%d, %d]", p.MaxChunks, chunks, g.SMs/g.Chunk)
		}
	}
	return nil
}

type MPSV3Geometry struct {
	SMs   int64 `json:"sms"`
	Chunk int64 `json:"chunk"`
}

func MPSV3RequestedSMs(annotations map[string]string) (int64, error) {
	raw, ok := annotations[MPSV3SMCountAnnotation]
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", MPSV3SMCountAnnotation)
	}
	return n, nil
}

// Static SMs must be exactly representable; never substitute a percentage cap.
func (g MPSV3Geometry) Partition(sms int64) (int64, bool, error) {
	if g.SMs <= 0 || g.SMs > 100000 || g.Chunk <= 0 || sms <= 0 || sms > g.SMs || sms/g.Chunk == 0 {
		return 0, false, fmt.Errorf("SM count %d does not fit device geometry %+v", sms, g)
	}
	remainder := sms % g.Chunk
	if remainder != 0 && remainder != g.SMs%g.Chunk {
		return 0, false, fmt.Errorf("SM count %d cannot be represented in %d-SM chunks", sms, g.Chunk)
	}
	return sms / g.Chunk, remainder != 0, nil
}
func (g MPSV3Geometry) Percent(sms int64) (int64, error) {
	if _, _, err := g.Partition(sms); err != nil {
		return 0, err
	}
	return (sms*100 + g.SMs - 1) / g.SMs, nil
}

// reservedSMs returns the largest valid partition on g charged at most percent.
// g must be valid for Partition.
func (g MPSV3Geometry) reservedSMs(percent int64) int64 {
	sms := g.SMs
	if percent < 100 {
		sms = percent * g.SMs / 100
	}
	largest := sms - sms%g.Chunk
	// The other valid sizes take whole chunks and the remainder.
	if rem := g.SMs % g.Chunk; rem != 0 && sms >= g.Chunk+rem {
		largest = max(largest, sms-(sms-rem)%g.Chunk)
	}
	return largest
}

// wholeChunksOnly reports whether some partition is charged percent and every
// such partition uses whole chunks. One charge can match a whole-chunk size and
// a size that takes the remainder. g must be valid for Partition.
func (g MPSV3Geometry) wholeChunksOnly(percent int64) bool {
	sms := g.reservedSMs(percent)
	if p, err := g.Percent(sms); err != nil || p != percent || sms%g.Chunk != 0 {
		return false
	}
	if rem := g.SMs % g.Chunk; rem != 0 {
		p, err := g.Percent(sms - g.Chunk + rem)
		return err != nil || p != percent
	}
	return true
}

// takesRemainder reports whether a partition charged percent may take the
// remainder. A placed pod's SM annotation can change, so sms is used only when
// its charge is percent. g must be valid for Partition.
func (g MPSV3Geometry) takesRemainder(sms, percent int64) bool {
	if p, err := g.Percent(sms); err == nil && p == percent {
		_, remainder, _ := g.Partition(sms)
		return remainder
	}
	return !g.wholeChunksOnly(percent)
}

func MPSV3DeviceGeometry(info map[string]any) (MPSV3Geometry, error) {
	var g MPSV3Geometry
	data, err := json.Marshal(info[MPSV3GeometryKey])
	if err != nil {
		return g, err
	}
	err = json.Unmarshal(data, &g)
	if err == nil && g.SMs <= 0 {
		err = fmt.Errorf("missing MPS SM geometry")
	}
	return g, err
}

// mpsV3ModeFitsCard reports whether pod's MPS v3 compute mode is compatible
// with dev's configured mode, independent of current usage or running pods.
func mpsV3ModeFitsCard(pod *corev1.Pod, dev *device.DeviceUsage) bool {
	strategy, sms, _, err := MPSV3Request(pod.Annotations)
	if err != nil {
		return false
	}
	if !UsesMPSV3Compute(dev) {
		_, optedIn := pod.Annotations[MPSV3ComputeModeAnnotation]
		return sms == 0 && !optedIn
	}
	nodeStrategy, ok := dev.CustomInfo[MPSV3ComputeModeKey].(string)
	return ok && strategy == nodeStrategy
}

// Percentage and static SM modes must never share a physical GPU: the driver
// ignores active_thread_percentage once static partitioning is enabled.
func mpsV3Fits(pod *corev1.Pod, dev *device.DeviceUsage, count int64, selected device.ContainerDevices, cores int64, allocated *device.PodDevices) (int64, bool) {
	if !mpsV3ModeFitsCard(pod, dev) {
		return 0, false
	}
	if !UsesMPSV3Compute(dev) {
		return cores, true
	}
	strategy, sms, smPolicy, err := MPSV3Request(pod.Annotations)
	if err != nil {
		return 0, false
	}
	if allocated != nil && !mpsV3FitsPreviousSets((*allocated)[NvidiaGPUDevice], dev.ID, count, selected) {
		return 0, false
	}
	for _, p := range dev.PodInfos {
		if p == nil || p.Pod == nil {
			return 0, false
		}
		otherStrategy, other, _, err := MPSV3Request(p.Annotations)
		if err != nil || strategy != otherStrategy || (sms > 0) != (other > 0) {
			return 0, false
		}
		sets, err := mpsV3PodGPUSet(p)
		if err != nil || !mpsV3FitsPreviousSets(sets, dev.ID, count, selected) {
			return 0, false
		}
	}
	if sms > 0 {
		g, err := MPSV3DeviceGeometry(dev.CustomInfo)
		if err != nil {
			return 0, false
		}
		if err := smPolicy.Validate(g, sms); err != nil {
			return 0, false
		}
		_, remainder, _ := g.Partition(sms)
		if remainder {
			if allocated != nil && mpsV3GPUSetsContain((*allocated)[NvidiaGPUDevice], dev.ID) {
				return 0, false
			}
			for _, p := range dev.PodInfos {
				otherSMs, _ := MPSV3RequestedSMs(p.Annotations)
				sets, _ := mpsV3PodGPUSet(p)
				for _, set := range sets {
					for _, d := range set {
						if d.UUID == dev.ID && g.takesRemainder(otherSMs, d.Usedcores) {
							return 0, false
						}
					}
				}
			}
		}
		charge, err := g.Percent(sms)
		if err != nil || (cores > 0 && cores < charge) {
			return 0, false
		}
		cores = charge
	} else if cores == 0 {
		cores = 100
	}
	for _, chosen := range selected {
		if raw, ok := chosen.CustomInfo[MPSV3GPUSetKey]; ok {
			data, _ := json.Marshal(raw)
			var ids []string
			if json.Unmarshal(data, &ids) != nil || !slices.Contains(ids, dev.ID) {
				return 0, false
			}
		}
	}
	// A live named server owns one exact GPU set. Avoid scheduling an overlapping
	// set that the node cannot safely serve through another MPS server.
	if raw, ok := dev.CustomInfo[MPSV3GPUSetKey]; ok {
		data, _ := json.Marshal(raw)
		var ids []string
		if json.Unmarshal(data, &ids) != nil || int64(len(ids)) != count {
			return 0, false
		}
		for _, d := range selected {
			if !slices.Contains(ids, d.UUID) {
				return 0, false
			}
		}
	}
	return cores, true
}

// mpsV3StaticSMsFit reports whether pod's static SM partition fits next to
// those already on dev. Call it only after mpsV3Fits accepts pod on dev.
// Charges round up per partition and can pass 100 while the SMs still fit.
// static is false for other requests.
func mpsV3StaticSMsFit(pod *corev1.Pod, dev *device.DeviceUsage, allocated *device.PodDevices) (fits, static bool) {
	sms, _ := MPSV3RequestedSMs(pod.Annotations)
	if sms == 0 {
		return false, false
	}
	g, _ := MPSV3DeviceGeometry(dev.CustomInfo)
	// Count partitions by their charge: a placed pod's SM annotation can change.
	used := sms
	add := func(sets device.PodSingleDevice) {
		for _, set := range sets {
			for _, d := range set {
				if d.UUID == dev.ID {
					used += g.reservedSMs(d.Usedcores)
				}
			}
		}
	}
	if allocated != nil {
		add((*allocated)[NvidiaGPUDevice])
	}
	for _, p := range dev.PodInfos {
		// A NUMA refit lists the pod itself, whose other containers are in allocated.
		if pod.UID != "" && p.UID == pod.UID {
			continue
		}
		sets, _ := mpsV3PodGPUSet(p)
		add(sets)
	}
	return used <= g.SMs, true
}

func mpsV3FitsPreviousSets(previous device.PodSingleDevice, id string, count int64, selected device.ContainerDevices) bool {
	for _, set := range previous {
		contains := func(uuid string) bool {
			return slices.ContainsFunc(set, func(d device.ContainerDevice) bool { return d.UUID == uuid })
		}
		if !contains(id) && !slices.ContainsFunc(selected, func(d device.ContainerDevice) bool { return contains(d.UUID) }) {
			continue
		}
		if int64(len(set)) != count || !contains(id) {
			return false
		}
		for _, chosen := range selected {
			if !slices.ContainsFunc(set, func(d device.ContainerDevice) bool { return d.UUID == chosen.UUID }) {
				return false
			}
		}
	}
	return true
}

func mpsV3GPUSetsContain(previous device.PodSingleDevice, id string) bool {
	for _, set := range previous {
		if slices.ContainsFunc(set, func(d device.ContainerDevice) bool { return d.UUID == id }) {
			return true
		}
	}
	return false
}

func mpsV3PodGPUSet(pod *device.PodInfo) (device.PodSingleDevice, error) {
	if sets, ok := pod.RawDevices[NvidiaGPUDevice]; ok {
		return sets, nil
	}
	data, err := device.DecodePodDevices(map[string]string{NvidiaGPUDevice: AllocatedDevicesAnnotation}, pod.Annotations)
	return data[NvidiaGPUDevice], err
}

func mpsV3ExistingGPUSet(dev *device.DeviceUsage, allocated *device.PodDevices) ([]string, error) {
	if raw, ok := dev.CustomInfo[MPSV3GPUSetKey]; ok {
		data, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		var ids []string
		if err := json.Unmarshal(data, &ids); err != nil {
			return nil, err
		}
		slices.Sort(ids)
		return ids, nil
	}
	groups := make([]device.PodSingleDevice, 0, len(dev.PodInfos)+1)
	if allocated != nil {
		groups = append(groups, (*allocated)[NvidiaGPUDevice])
	}
	for _, p := range dev.PodInfos {
		sets, err := mpsV3PodGPUSet(p)
		if err != nil {
			return nil, err
		}
		groups = append(groups, sets)
	}
	for _, sets := range groups {
		for _, set := range sets {
			if slices.ContainsFunc(set, func(d device.ContainerDevice) bool { return d.UUID == dev.ID }) {
				ids := make([]string, 0, len(set))
				for _, d := range set {
					ids = append(ids, d.UUID)
				}
				slices.Sort(ids)
				return ids, nil
			}
		}
	}
	return nil, nil
}
