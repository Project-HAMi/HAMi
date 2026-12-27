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

package policy

import (
	"strings"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util"

	"k8s.io/klog/v2"
)

type DeviceListsScore struct {
	Device *device.DeviceUsage
	// Score recode every device user/allocate score
	Score float32
}

type DeviceUsageList struct {
	DeviceLists []*DeviceListsScore
	Policy      string
	// NumaBind groups devices by NUMA so Fit can accumulate a same-NUMA run.
	// When false, Score is the primary key and NUMA only breaks ties (#1806).
	NumaBind bool
}

func (l DeviceUsageList) Len() int {
	return len(l.DeviceLists)
}

func (l DeviceUsageList) Swap(i, j int) {
	l.DeviceLists[i], l.DeviceLists[j] = l.DeviceLists[j], l.DeviceLists[i]
}

// gpuSortKeyOrder lists the recognized sort-key policies, in the priority
// used when a caller-supplied chain doesn't disambiguate them further.
var gpuSortKeyOrder = []util.SchedulerPolicyName{
	util.GPUSchedulerPolicyBinpack,
	util.GPUSchedulerPolicySpread,
	util.GPUSchedulerPolicyNuma,
}

// gpuSortKeyChain parses policy as a comma-separated ordered list and returns
// the sort-key policies (binpack/spread/numa) it names, in the order written,
// deduplicated. mutex and topology-aware are filters consumed via
// util.PolicyContains in Fit(), not sort keys, so they're dropped here.
func gpuSortKeyChain(policy string) []util.SchedulerPolicyName {
	seen := make(map[util.SchedulerPolicyName]bool, len(gpuSortKeyOrder))
	var chain []util.SchedulerPolicyName
	for p := range strings.SplitSeq(policy, ",") {
		name := util.SchedulerPolicyName(strings.TrimSpace(p))
		for _, key := range gpuSortKeyOrder {
			if name == key && !seen[key] {
				chain = append(chain, key)
				seen[key] = true
			}
		}
	}
	return chain
}

func (l DeviceUsageList) Less(i, j int) bool {
	// The annotation validator accepts padded values and Policy is also set
	// straight from --gpu-scheduler-policy, so compare against a trimmed copy.
	// Without it a padded single value matches no branch below and silently
	// sorts as spread. The chain path trims each token for itself.
	policy := strings.TrimSpace(l.Policy)

	// Comma-separated policy: chain binpack/spread/numa as sort keys in the
	// order the caller wrote them. mutex/topology-aware are filters applied
	// in each device backend's Fit(), not sort keys, so they don't appear here.
	// Bare "numa" also routes here: it's a chain token, not a legacy value.
	if strings.Contains(policy, ",") || policy == util.GPUSchedulerPolicyNuma.String() {
		return l.lessByChain(i, j)
	}

	// Single policy value: unchanged behavior.
	si, sj := l.DeviceLists[i].Score, l.DeviceLists[j].Score
	ni, nj := l.DeviceLists[i].Device.Numa, l.DeviceLists[j].Device.Numa
	binpack := policy == util.GPUSchedulerPolicyBinpack.String()

	// mutex: busy GPUs first, idle GPUs at tail so Fit picks idle ones.
	if policy == util.GPUSchedulerPolicyMutex.String() {
		ui, uj := l.DeviceLists[i].Device.Used, l.DeviceLists[j].Device.Used
		if ui != uj {
			return ui > uj
		}
		return ni < nj
	}

	// numa-bind: keep NUMA groups contiguous for Fit's same-NUMA accumulation.
	if l.NumaBind {
		if binpack {
			if ni == nj {
				return si < sj
			}
			return ni > nj
		}
		// default policy is spread
		if ni == nj {
			return si > sj
		}
		return ni < nj
	}

	// score primary, NUMA tiebreaker (#1806).
	if binpack {
		if si != sj {
			return si < sj
		}
		return ni < nj
	}
	// default policy is spread
	if si != sj {
		return si > sj
	}
	return ni < nj
}

// lessByChain compares devices i and j by the ordered sort-key chain parsed
// from l.Policy, falling back to spread (today's default policy) when the
// comma list names no recognized sort key (e.g. "mutex,topology-aware").
func (l DeviceUsageList) lessByChain(i, j int) bool {
	chain := gpuSortKeyChain(l.Policy)
	if len(chain) == 0 {
		chain = []util.SchedulerPolicyName{util.GPUSchedulerPolicySpread}
	}
	// numa-bind requires NUMA groups to stay contiguous for Fit's same-NUMA
	// accumulation, so force numa as the primary key if the chain omits it.
	if l.NumaBind && chain[0] != util.GPUSchedulerPolicyNuma {
		withNuma := []util.SchedulerPolicyName{util.GPUSchedulerPolicyNuma}
		for _, key := range chain {
			if key != util.GPUSchedulerPolicyNuma {
				withNuma = append(withNuma, key)
			}
		}
		chain = withNuma
	}
	a, b := l.DeviceLists[i], l.DeviceLists[j]
	for _, key := range chain {
		switch key {
		case util.GPUSchedulerPolicyBinpack:
			if a.Score != b.Score {
				return a.Score < b.Score
			}
		case util.GPUSchedulerPolicySpread:
			if a.Score != b.Score {
				return a.Score > b.Score
			}
		case util.GPUSchedulerPolicyNuma:
			if a.Device.Numa != b.Device.Numa {
				return a.Device.Numa < b.Device.Numa
			}
		}
	}
	// Deterministic tiebreak when every chained key is equal.
	return a.Device.Index < b.Device.Index
}

func (l DeviceUsageList) DeepCopy() DeviceUsageList {
	var deviceLists []*DeviceListsScore
	if l.DeviceLists != nil {
		deviceLists = make([]*DeviceListsScore, len(l.DeviceLists))
		for i, ds := range l.DeviceLists {
			deviceLists[i] = ds.DeepCopy()
		}
	}
	return DeviceUsageList{
		DeviceLists: deviceLists,
		Policy:      l.Policy,
		NumaBind:    l.NumaBind,
	}
}

func (ds *DeviceListsScore) DeepCopy() *DeviceListsScore {
	if ds == nil {
		return nil
	}
	return &DeviceListsScore{
		Device: ds.Device.DeepCopy(),
		Score:  ds.Score,
	}
}

func (ds *DeviceListsScore) ComputeScore(requests device.ContainerDeviceRequests, weights util.DeviceScoringWeights) {
	if ds.Device == nil || ds.Device.Count == 0 || ds.Device.Totalcore == 0 {
		ds.Score = 0
		return
	}
	request, core, mem := int64(0), int64(0), int64(0)
	// Here we are required to use the same type device. Compare against the
	// vendor rather than the registered type: backends such as NVIDIA and
	// Cambricon register a model name ("NVIDIA A100-SXM4-40GB", "MLU370-X8")
	// as the type, while the request carries the vendor common word.
	for _, container := range requests {

		if container.Type != ds.Device.DeviceVendor {
			continue
		}

		request += 1
		if resolver, ok := device.GetDevices()[container.Type].(device.ScoringResourceRequests); ok {
			requestedMemory, requestedCores := resolver.ScoringResources(ds.Device, container)
			mem += requestedMemory
			core += requestedCores
			continue
		}
		core += container.Coresreq
		// Size the request from Memreq first and fall back to the percentage
		// only when Memreq is unset, matching how the backends that carry a
		// real memory percentage resolve it in Fit (nvidia, ascend, cambricon,
		// hygon, iluvatar, metax, mthreads). Scoring from the percentage while
		// Fit books Memreq makes the device look emptier than the allocation
		// it is about to receive.
		// Only a positive value is a percentage: Enflame sends a negative mode
		// code (-1) there, which must not be scaled into negative memory.
		if container.Memreq == 0 && container.MemPercentagereq > 0 && container.MemPercentagereq != 101 {
			mem += (ds.Device.Totalmem * container.MemPercentagereq) / 100
			continue
		}
		mem += container.Memreq
	}
	// Check the level first: the arguments are built even when the line is
	// not written, and this runs for every device of every node in Filter.
	if klogV := klog.V(2); klogV.Enabled() {
		klogV.Infof("device %s user %d, userCore %d, userMem %d,", ds.Device.ID, ds.Device.Used, ds.Device.Usedcores, ds.Device.Usedmem)
	}

	usedScore := float32(request+ds.Device.Used) / float32(ds.Device.Count)
	usedCores := device.CoreCount(ds.Device.DeviceVendor, ds.Device.Usedcores)
	totalCores := device.CoreCount(ds.Device.DeviceVendor, ds.Device.Totalcore)
	coreScore := float32(core+usedCores) / float32(totalCores)
	// Some backends (AWS Neuron) do not report device memory; leave the
	// memory term out instead of zeroing the whole score.
	memScore := float32(0)
	if ds.Device.Totalmem > 0 {
		memScore = float32(mem+ds.Device.Usedmem) / float32(ds.Device.Totalmem)
	}
	ds.Score = float32(util.Weight) * (float32(weights.Slot)*usedScore + float32(weights.Core)*coreScore + float32(weights.Memory)*memScore)
	if klogV := klog.V(2); klogV.Enabled() {
		klogV.Infof("device %s computer score is %f", ds.Device.ID, ds.Score)
	}
}
