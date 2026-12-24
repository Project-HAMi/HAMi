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

package util

const (
	AssignedTimeAnnotations = "hami.io/vgpu-time"
	AssignedNodeAnnotations = "hami.io/vgpu-node"
	BindTimeAnnotations     = "hami.io/bind-time"
	DeviceBindPhase         = "hami.io/bind-phase"

	// AllocationIDAnnotation is unique for each allocation Filter writes, so
	// two allocations of a pod on the same node in the same second, which
	// AssignedTimeAnnotations cannot tell apart, are not taken for each other.
	AllocationIDAnnotation = "hami.io/vgpu-allocation-id"

	DeviceBindAllocating = "allocating"
	DeviceBindFailed     = "failed"
	DeviceBindSuccess    = "success"

	DeviceLimit = 100
	//TimeLayout = "ANSIC"
	//DefaultTimeout = time.Second * 60.

	BestEffort string = "best-effort"
	Restricted string = "restricted"
	Guaranteed string = "guaranteed"

	// NodeNameEnvName define env var name for use get node name.
	NodeNameEnvName = "NODE_NAME"
	TaskPriority    = "CUDA_TASK_PRIORITY"
	CoreLimitSwitch = "GPU_CORE_UTILIZATION_POLICY"

	// LeaderRoleLabel is the label key used to identify the leader pod.
	HAMiRoleLabel = "hami.io/scheduler-role"
	// LeaderRoleLabelValueLeader is the label value used to identify the leader pod.
	HAMiRoleLabelValueLeader = "leader"
	// LeaderRoleLabelValueFollower is the label value used to identify the follower pod.
	HAMiRoleLabelValueFollower = "follower"

	// HAMiSchedulerLabelValue is the label key to identify the component of HAMi in Kubernetes.
	HAMiComponentLabel = "app.kubernetes.io/component"
	// HAMiComponentScheduler the label value for hami-scheduler.
	HAMiComponentScheduler = "hami-scheduler"

	// PodGroupLabel is the label used by scheduler-plugins Coscheduling to mark
	// a pod as a member of a PodGroup. See
	// https://github.com/kubernetes-sigs/scheduler-plugins/blob/master/apis/scheduling/v1alpha1/types.go
	PodGroupLabel = "scheduling.x-k8s.io/pod-group"
)

var (
	DebugMode         bool
	NodeName          string
	RuntimeSocketFlag string
)

type SchedulerPolicyName string

const (
	// NodeSchedulerPolicyBinpack is node use binpack scheduler policy.
	NodeSchedulerPolicyBinpack SchedulerPolicyName = "binpack"
	// NodeSchedulerPolicySpread is node use spread scheduler policy.
	NodeSchedulerPolicySpread SchedulerPolicyName = "spread"
	// GPUSchedulerPolicyBinpack is GPU use binpack scheduler.
	GPUSchedulerPolicyBinpack SchedulerPolicyName = "binpack"
	// GPUSchedulerPolicySpread is GPU use spread scheduler.
	GPUSchedulerPolicySpread SchedulerPolicyName = "spread"
	// GPUSchedulerPolicyTopology is GPU use topology scheduler.
	GPUSchedulerPolicyTopology SchedulerPolicyName = "topology-aware"
	// GPUSchedulerPolicyMutex is GPU use mutex scheduler, only idle GPUs are allocated.
	GPUSchedulerPolicyMutex SchedulerPolicyName = "mutex"
	// GPUSchedulerPolicyNuma is GPU use numa scheduler, chained as a sort key alongside binpack/spread.
	GPUSchedulerPolicyNuma SchedulerPolicyName = "numa"
	// NodeSchedulerPolicySuperpod is a node-level filter that converges pods
	// with the same taskid into the same superpod. It is consumed via
	// PolicyContains in the scheduler's filter stage, not as a sort key.
	NodeSchedulerPolicySuperpod SchedulerPolicyName = "superpod"
)

const (
	// NodeSchedulerPolicyAnnotationKey is user set Pod annotation to change this default node policy.
	NodeSchedulerPolicyAnnotationKey = "hami.io/node-scheduler-policy"
	// GPUSchedulerPolicyAnnotationKey is user set Pod annotation to change this default GPU policy.
	GPUSchedulerPolicyAnnotationKey = "hami.io/gpu-scheduler-policy"
	// DeviceScoringWeightsAnnotationKey configures per-Pod slot, core, and memory scoring weights.
	DeviceScoringWeightsAnnotationKey = "hami.io/device-scoring-weights"
	// NumaAlignmentAnnotationKey is a per-Pod annotation selecting how HAMi
	// reconciles the scheduler-selected GPU with the NUMA-aligned replica
	// preferred by kubelet's Topology Manager. See NumaAlignmentMode.
	NumaAlignmentAnnotationKey = "hami.io/numa-alignment"

	// TaskIDLabel groups pods of the same logical task for superpod convergence.
	TaskIDLabel = "hami.io/taskid"
	// SuperPodIDLabel is the node label identifying the superpod, usable as podAffinity topologyKey.
	SuperPodIDLabel = "hami.io/superpodid"
	// RackIDLabel is the optional node label identifying the rack within a superpod.
	RackIDLabel = "hami.io/rackid"
	// SuperpodTotalRequestLabel explicitly declares the task's total device request, overriding automatic aggregation.
	SuperpodTotalRequestLabel = "hami.io/superpod-total-request"
	// SuperpodAdmittedTotalAnnotation records the pod-count total admitted by the
	// superpod capacity check. Scheduler-owned; reservations trust this value
	// instead of the mutable hami.io/superpod-total-request label.
	SuperpodAdmittedTotalAnnotation = "hami.io/superpod-admitted-total"

	// TopologyModeAnnotationKey opts a Pod into topology-aware scheduling.
	// See TopologyModeHard and TopologyModeSoft.
	TopologyModeAnnotationKey = "hami.io/topology-mode"
	// TopologyHighestTierAnnotationKey caps how far up the interconnect
	// hierarchy a hard-mode Pod may stretch from its group (LCA tier).
	TopologyHighestTierAnnotationKey = "hami.io/topology-highest-tier-allowed"
	// TopologyGroupAnnotationKey overrides how the co-located Pod group is
	// identified; without it the scheduler derives the group from job labels
	// or the controlling owner.
	TopologyGroupAnnotationKey = "hami.io/topology-group"
	// TopologyGangSizeAnnotationKey is the number of Pods that must fit
	// together in one allowed topology domain before the first Pod binds.
	TopologyGangSizeAnnotationKey = "hami.io/topology-gang-size"
)

// Topology modes accepted by TopologyModeAnnotationKey and --topology-mode.
const (
	// TopologyModeHard rejects every node that would place the Pod outside the
	// allowed LCA tier of its group.
	TopologyModeHard = "hard"
	// TopologyModeSoft keeps every fitting node eligible and only ranks closer
	// nodes higher.
	TopologyModeSoft = "soft"
)

func (s SchedulerPolicyName) String() string {
	return string(s)
}

const (
	Weight int = 10
)
