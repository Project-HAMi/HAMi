/*
Copyright 2025 The HAMi Authors.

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

package common

import (
	"fmt"
	"sort"
	"strings"
)

// DeviceCordonAnnotation is a node annotation holding a comma-separated list
// of device UUIDs that a backend's Fit should treat as unavailable for new
// pods, without affecting pods already running on those devices. It's a
// live, per-GPU equivalent of `kubectl cordon`, but it's only enforced by
// backends implementing device.CordonAware; other vendor backends don't
// check it. That's different from NVIDIA's
// FilterDeviceToRegister, which excludes a device from the device plugin's
// registration entirely at plugin startup; this instead takes effect after
// the scheduler's node cache observes the update, and needs no
// device-plugin restart.
const DeviceCordonAnnotation = "hami.io/device-cordon"

// CordonedDevices parses DeviceCordonAnnotation off a node's annotations into a UUID set.
func CordonedDevices(nodeAnnotations map[string]string) map[string]struct{} {
	cordoned := make(map[string]struct{})
	for uuid := range strings.SplitSeq(nodeAnnotations[DeviceCordonAnnotation], ",") {
		if uuid = strings.TrimSpace(uuid); uuid != "" {
			cordoned[uuid] = struct{}{}
		}
	}
	return cordoned
}

const (
	CardTypeMismatch                  = "CardTypeMismatch"
	CardUUIDMismatch                  = "CardUuidMismatch"
	CardTimeSlicingExhausted          = "CardTimeSlicingExhausted"
	CardComputeUnitsExhausted         = "CardComputeUnitsExhausted"
	CardInsufficientMemory            = "CardInsufficientMemory"
	CardInsufficientCore              = "CardInsufficientCore"
	CardMemoryProfileMismatch         = "CardMemoryProfileMismatch"
	CardNotHealth                     = "CardNotHealth"
	CardCordoned                      = "CardCordoned"
	NumaNotFit                        = "NumaNotFit"
	GPULinkNotFit                     = "GPULinkNotFit"
	ExclusiveDeviceAllocateConflict   = "ExclusiveDeviceAllocateConflict"
	CardNotFoundCustomFilterRule      = "CardNotFoundCustomFilterRule"
	CardMigTopologyInfeasible         = "CardMigTopologyInfeasible"
	CardMPSV3Incompatible             = "CardMPSV3Incompatible"
	CardCgroupMemoryMismatch          = "CardCgroupMemoryMismatch"
	NodeInsufficientDevice            = "NodeInsufficientDevice"
	NodeRequiresAllDevices            = "NodeRequiresAllDevices"
	AllocatedCardsInsufficientRequest = "AllocatedCardsInsufficientRequest"
	NodeUnfitPod                      = "NodeUnfitPod"
	NodeFitPod                        = "NodeFitPod"
	NodeUnregistered                  = "NodeUnregistered"
	NodeUsageUnavailable              = "NodeUsageUnavailable"
	ResourceQuotaNotFit               = "ResourceQuotaNotFit"
	ModeNotFit                        = "ModeNotFit"
	SuperpodNodeOutside               = "SuperpodNodeOutside"
	SuperpodMismatch                  = "SuperpodMismatch"
	SuperpodInsufficientCapacity      = "SuperpodInsufficientCapacity"
	SuperpodNotBestFit                = "SuperpodNotBestFit"
	HyperNodeTierNotFit               = "HyperNodeTierNotFit"
	GangTopologyNotFit                = "GangTopologyNotFit"
)

func GenReason(reasons map[string]int, cards int) string {
	var reason []string
	for r, cnt := range reasons {
		reason = append(reason, fmt.Sprintf("%d/%d %s", cnt, cards, r))
	}
	sort.Strings(reason)
	return strings.Join(reason, ", ")
}

// ParseReason reads a failure reason back as a count per reason type. It reads
// only the "<count>/<cards> <Reason>" list GenReason writes, so callers that
// report a rejection must go through GenReason to have it counted. Free-form
// internal error text reaches the same field and stays unparsed, keeping the
// device UUIDs and node names it embeds out of event reason keys.
func ParseReason(reason string) map[string]int {
	reasons := strings.Split(reason, ", ")

	reasonMap := map[string]int{}
	for _, reason := range reasons {
		cnt, key := 0, ""
		_, err := fmt.Sscanf(reason, "%d/%d %s", &cnt, new(int), &key)
		if err != nil {
			continue
		}

		reasonMap[key] = cnt
	}

	return reasonMap
}
