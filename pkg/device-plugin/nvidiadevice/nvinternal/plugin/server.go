/*
 * SPDX-License-Identifier: Apache-2.0
 *
 * The HAMi Contributors require contributions made to
 * this file be licensed under the Apache-2.0 license or a
 * compatible open source license.
 */

/*
 * Licensed to NVIDIA CORPORATION under one or more contributor
 * license agreements. See the NOTICE file distributed with
 * this work for additional information regarding copyright
 * ownership. NVIDIA CORPORATION licenses this file to you under
 * the Apache License, Version 2.0 (the "License"); you may
 * not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

/*
 * Modifications Copyright The HAMi Authors. See
 * GitHub history for details.
 */

package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"dario.cat/mergo"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/cdi"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/imex"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nodepodinformer"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

// Constants for use by the 'volume-mounts' device list strategy
const (
	deviceListAsVolumeMountsHostPath          = "/dev/null"
	deviceListAsVolumeMountsContainerPathRoot = "/var/run/nvidia-container-devices"
	NodeLockNvidia                            = "hami.io/mutex.lock"
	deviceListEnvVar                          = "NVIDIA_VISIBLE_DEVICES"
)

var (
	hostHookPath                 string
	ConfigFile                   *string
	getPendingPod                = util.GetPendingPod
	enableGetPreferredAllocation bool
	// ConfigFilePath is the device config the chart mounts. A variable so tests
	// can point it at a temporary file.
	ConfigFilePath = "/config/config.json"
)

func init() {
	hostHookPath, _ = os.LookupEnv("HOOK_PATH")
}

// NvidiaDevicePlugin implements the Kubernetes device plugin API
type NvidiaDevicePlugin struct {
	kubeletdevicepluginv1beta1.UnimplementedDevicePluginServer

	lifecycleMu          sync.Mutex
	runCtx               context.Context
	cancelRun            context.CancelFunc
	workers              sync.WaitGroup
	ctx                  context.Context
	rm                   rm.ResourceManager
	config               *nvidia.DeviceConfig
	deviceListEnvvar     string
	deviceListStrategies spec.DeviceListStrategies
	socket               string
	schedulerConfig      nvidia.NvidiaConfig

	applyMutex                 sync.Mutex
	disableHealthChecks        chan bool
	ackDisableHealthChecks     chan bool
	disableWatchAndRegister    chan bool
	ackDisableWatchAndRegister chan bool

	cdiHandler          cdi.Interface
	cdiAnnotationPrefix string

	operatingMode string
	// cgroupCompute is time-slicing or mps-v3 when operatingMode is cgroup.
	// Empty for every other mode.
	cgroupCompute string
	// cgroupStartup is published only after Start registers with kubelet.
	cgroupStartup nvidia.CgroupStartup
	// cgroupCDIRoot is the directory that receives time-slicing CDI specs.
	// Empty uses /var/run/cdi.
	cgroupCDIRoot string
	mpsV3         *mpsV3Manager
	// Protected by applyMutex; only UUIDs of successfully destroyed instances.
	pendingCDIRemovals          map[string]struct{}
	pendingMIGOwnershipRemovals map[string]struct{}
	migOwnership                dynamicMIGOwnershipStore
	deviceCache                 string
	topologyScoreCache          string // the hami.io/node-nvidia-score value last patched
	listNodePods                func() ([]*corev1.Pod, error)
	listLiveNodePods            func() ([]*corev1.Pod, error)
	prepareCache                func(string, string) (string, error)

	// migMgr owns the plugin start-cycle NVML session used for MIG hardware
	// mutation (enable, allocate, disable). Construction does not initialize
	// NVML; Start/Stop pair Init and Shutdown. The annotation reconciler runs
	// only when operatingMode == "mig".
	migMgr *MigInstanceManager
	// registeredMig holds what was last registered for each MIG card. Allocate
	// checks a slice against it because the allocation annotation is not proof
	// that the scheduler chose that profile.
	registeredMigMu sync.RWMutex
	registeredMig   map[string]registeredMigCard
	// migPrimed records completed authoritative startup recovery, reset and CDI
	// publication. Cached adoption alone must not mark this work complete.
	migPrimed bool
	// Confirmation retry state is protected by applyMutex.
	migConfirmationRetry    nodepodinformer.ConfirmationBackoff
	migConfirmationInFlight bool
	confirmationNow         func() time.Time
	// migAllocationGeneration changes under applyMutex whenever Allocate starts.
	// Cleanup must discard an API confirmation spanning an allocation attempt.
	migAllocationGeneration uint64
	// migResetDeviceCount retains the startup allowlist decision for delayed
	// initialization. These lifecycle fields are protected by applyMutex.
	migResetDeviceCount int

	imexChannels imex.Channels

	unhealthy sync.Map // device IDs reported unhealthy by ListAndWatch

	server *grpc.Server
	health chan *rm.Device
	stop   chan any

	// Only the registration worker owns this set. Remote mode has no
	// kubelet ListAndWatch stream to consume device health events.
	remoteUnhealthy map[string]bool
}

func readFromConfigFile(sConfig *nvidia.NvidiaConfig, path string, nodeLabels map[string]string) (string, error) {
	jsonbyte, err := os.ReadFile(path)
	mode := "hami-core"
	if err != nil {
		return "", err
	}
	var deviceConfigs nvidia.DevicePluginConfigs
	err = json.Unmarshal(jsonbyte, &deviceConfigs)
	if err != nil {
		return "", err
	}
	klog.Infof("Device Plugin Configs: %v", fmt.Sprintf("%v", deviceConfigs))
	var filterDevice *nvidia.FilterDevice
	preferredAllocation := false
	for _, val := range selectNodeConfigs(deviceConfigs.Nodeconfig, os.Getenv(util.NodeNameEnvName), nodeLabels) {
		if val.Name != "" {
			klog.Infof("Reading config from file %s", val.Name)
		}
		defaults := val.NodeDefaultConfig
		// Select the MPS policy as a unit so omitted options in an override
		// do not inherit options from a different compute mode.
		if defaults.MPSV3 != nil {
			sConfig.MPSV3 = defaults.MPSV3
			defaults.MPSV3 = nil
		}
		// Select the cgroup policy as a unit so a later entry cannot inherit
		// a compute mode or fallback flag from an earlier one.
		if defaults.Cgroup != nil {
			sConfig.Cgroup = defaults.Cgroup
			defaults.Cgroup = nil
		}
		if err := mergo.Merge(&sConfig.NodeDefaultConfig, defaults, mergo.WithOverride); err != nil {
			return "", err
		}
		if val.FilterDevice != nil && (len(val.FilterDevice.UUID) > 0 || len(val.FilterDevice.Index) > 0) {
			filterDevice = val.FilterDevice
		}
		if len(val.OperatingMode) > 0 {
			mode = val.OperatingMode
		}
		// Only an entry that sets the field changes it, so a later selector cannot clear an earlier true.
		if val.EnableGetPreferredAllocation != nil {
			preferredAllocation = *val.EnableGetPreferredAllocation
		}
		klog.Infof("FilterDevice: %v", val.FilterDevice)
	}
	if !knownOperatingMode(mode) {
		return "", fmt.Errorf("unknown operatingmode %q (want %s, %s, %s, or %s)",
			mode, nvidia.HamiCoreMode, nvidia.MigMode, nvidia.RemoteMode, nvidia.CgroupMode)
	}
	nvidia.DevicePluginFilterDevice = filterDevice
	enableGetPreferredAllocation = preferredAllocation
	return mode, nil
}

func knownOperatingMode(mode string) bool {
	switch mode {
	case nvidia.HamiCoreMode, nvidia.MigMode, nvidia.RemoteMode, nvidia.CgroupMode:
		return true
	default:
		return false
	}
}

// selectNodeConfigs returns the nodeconfig entries for this node: every entry
// naming it, else every entry whose nodelabelselector matches its labels, else
// the entries named "*". Within a tier the entries apply in list order, so a
// later entry overrides the fields it sets, the same rule name entries have
// always followed. Entries that set both or neither of name and
// nodelabelselector, and invalid or empty selectors, are skipped.
func selectNodeConfigs(entries []nvidia.NodeConfig, nodeName string, nodeLabels map[string]string) []nvidia.NodeConfig {
	for i, entry := range entries {
		switch {
		case entry.Name != "" && entry.NodeLabelSelector != nil:
			klog.ErrorS(nil, "skipping nodeconfig entry that sets both name and nodelabelselector", "index", i, "name", entry.Name)
		case entry.Name == "" && entry.NodeLabelSelector == nil:
			klog.ErrorS(nil, "skipping nodeconfig entry that sets neither name nor nodelabelselector", "index", i)
		}
	}
	if byName := entriesNamed(entries, nodeName); len(byName) > 0 {
		return byName
	}

	var selected []nvidia.NodeConfig
	var indexes []int
	for i, entry := range entries {
		if entry.NodeLabelSelector == nil || entry.Name != "" {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(entry.NodeLabelSelector)
		if err != nil {
			klog.ErrorS(err, "skipping nodeconfig entry with an invalid nodelabelselector", "index", i)
			continue
		}
		if selector.Empty() {
			klog.ErrorS(nil, "skipping nodeconfig entry with an empty nodelabelselector, set matchLabels or matchExpressions", "index", i)
			continue
		}
		if !selector.Matches(labels.Set(nodeLabels)) {
			continue
		}
		selected = append(selected, entry)
		indexes = append(indexes, i)
		klog.InfoS("nodeconfig entry selected by nodelabelselector", "node", nodeName, "index", i, "selector", selector.String())
	}
	if len(indexes) > 1 {
		klog.Warningf("nodeconfig entries %v all select node %s by labels; they apply in list order and later entries override earlier ones", indexes, nodeName)
	}
	if len(selected) > 0 {
		return selected
	}
	return entriesNamed(entries, nvidia.NodeConfigFallbackName)
}

// entriesNamed returns the entries named name that set no nodelabelselector.
func entriesNamed(entries []nvidia.NodeConfig, name string) []nvidia.NodeConfig {
	var named []nvidia.NodeConfig
	for _, entry := range entries {
		if entry.Name != "" && entry.Name == name && entry.NodeLabelSelector == nil {
			named = append(named, entry)
		}
	}
	return named
}

func LoadNvidiaDevicePluginConfig() (*config.Config, string, error) {
	sConfig, err := config.LoadConfig(*ConfigFile)
	if err != nil {
		// Fail closed rather than aborting the process: a bad config file
		// must surface as an error the caller can act on, not a Fatalf that
		// takes the plugin (and any test binary) down with it.
		return nil, "", fmt.Errorf("load device config file %s: %w", *ConfigFile, err)
	}
	node, err := util.GetNode(util.NodeName)
	if err != nil {
		// Without the node there is no way to tell a lupine server from an
		// ordinary GPU node, and guessing the local mode would advertise to
		// kubelet the very cards lupine is serving over the network. Its
		// labels also select which nodeconfig entry applies.
		return nil, "", fmt.Errorf("read node %q while resolving the operating mode: %w", util.NodeName, err)
	}
	mode, err := readFromConfigFile(&sConfig.NvidiaConfig, ConfigFilePath, node.Labels)
	if err != nil {
		return nil, "", fmt.Errorf("load node configuration %s: %w", ConfigFilePath, err)
	}
	// The env is only a default: a reportnodecapacity read from the config
	// files decides, as it does over the flag in resolveReportNodeCapacity.
	if sConfig.NvidiaConfig.ReportNodeCapacity == nil &&
		(os.Getenv("REPORT_NODE_CAPACITY") == "true" || os.Getenv("REPORT_NODE_CAPACITY") == "1") {
		t := true
		sConfig.NvidiaConfig.ReportNodeCapacity = &t
	}
	mode = resolveOperatingMode(mode)
	if err := syncLupineServerLabel(mode, node); err != nil {
		return nil, "", fmt.Errorf("sync %s for mode %q: %w", remotegpu.LupineServerLabel, mode, err)
	}
	clearCgroupStatusLabels(mode, node)
	return sConfig, mode, nil
}

// resolveOperatingMode returns the operating mode from the per-node ConfigMap
// entry. remote sits beside hami-core and mig as a configured mode; the
// device plugin then mirrors it onto the lupine-server label the scheduler's
// pool and the chart-managed lupine DaemonSet still key on.
func resolveOperatingMode(configured string) string {
	if configured == "" {
		return nvidia.HamiCoreMode
	}
	return configured
}

// syncLupineServerLabel keeps the discovery label in lockstep with the
// configured operating mode. The pool lists lupine servers by this label and
// the chart-managed server DaemonSet selects on an empty value; a non-empty
// value names a custom port for a server managed outside the chart, so an
// already-labelled remote node keeps its value.
func syncLupineServerLabel(mode string, node *corev1.Node) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	_, labelled := node.Labels[remotegpu.LupineServerLabel]
	if mode == nvidia.RemoteMode {
		if labelled {
			return nil
		}
		klog.InfoS("applying lupine server label for remote operating mode",
			"node", node.Name, "label", remotegpu.LupineServerLabel)
		return util.PatchNodeLabels(node, map[string]string{remotegpu.LupineServerLabel: ""})
	}
	if !labelled {
		return nil
	}
	klog.InfoS("removing lupine server label; operating mode is no longer remote",
		"node", node.Name, "label", remotegpu.LupineServerLabel, "mode", mode)
	return util.RemoveNodeLabels(node, remotegpu.LupineServerLabel)
}

// resolveReportNodeCapacity lets a per-node Nodeconfig entry decide whether
// this node reports gpumem/gpucores to Node capacity, overriding the
// chart-wide --report-node-capacity/REPORT_NODE_CAPACITY default.
//
// The chart always passes --report-node-capacity explicitly (true or
// false), so chartDefault is never nil in that deployment; without this
// precedence a per-node override could never survive past it.
func resolveReportNodeCapacity(perNode, chartDefault *bool) *bool {
	if perNode != nil {
		return perNode
	}
	return chartDefault
}

// getPluginSocketPath returns the socket to use for the specified resource.
func getPluginSocketPath(resource spec.ResourceName) string {
	_, name := resource.Split()
	pluginName := "nvidia-" + name
	return filepath.Join(kubeletdevicepluginv1beta1.DevicePluginPath, pluginName) + ".sock"
}

// NewNvidiaDevicePlugin returns an initialized NvidiaDevicePlugin
func (o *options) devicePluginForResource(ctx context.Context, nvconfig *nvidia.DeviceConfig, resourceManager rm.ResourceManager, sConfig *config.Config, mode string) (Interface, error) {
	deviceListStrategies, _ := spec.NewDeviceListStrategies(*nvconfig.Flags.Plugin.DeviceListStrategy)

	klog.Infoln("reading config=", nvconfig, "resourceName", nvconfig.ResourceName, "configfile=", *ConfigFile, "sconfig=", sConfig)

	// The chart always passes this flag, including its default false. Preserve a
	// true from a custom device-config.yaml while allowing CLI/env to disable limits.
	sConfig.NvidiaConfig.DisableCoreLimit = sConfig.NvidiaConfig.DisableCoreLimit || nvconfig.DisableCoreLimit

	// Initialize devices with configuration
	if err := config.InitDevicesWithConfig(sConfig); err != nil {
		klog.Fatalf("failed to initialize devices: %v", err)
	}
	var chartDefault *bool
	if nvconfig != nil {
		chartDefault = nvconfig.ReportNodeCapacity
	}
	sConfig.NvidiaConfig.ReportNodeCapacity = resolveReportNodeCapacity(sConfig.NvidiaConfig.ReportNodeCapacity, chartDefault)
	if err := nvidia.ValidateMigProfileAllowlist(sConfig.NvidiaConfig.MigProfileAllowlist); err != nil {
		return nil, fmt.Errorf("validate MIG profile allowlist: %w", err)
	}
	return o.newNvidiaDevicePlugin(ctx, resourceManager, deviceListStrategies, sConfig.NvidiaConfig, mode, newMigInstanceManager(o.nvmllib)), nil
}

// newNvidiaDevicePlugin assembles an NvidiaDevicePlugin from the options and the
// values devicePluginForResource resolves at startup. Keeping the assembly in its
// own method lets the wiring from options into the plugin (for example the IMEX
// channels) be unit tested without initializing devices, MIG, or NVML.
func (o *options) newNvidiaDevicePlugin(
	ctx context.Context,
	resourceManager rm.ResourceManager,
	deviceListStrategies spec.DeviceListStrategies,
	schedulerConfig nvidia.NvidiaConfig,
	mode string,
	migMgr *MigInstanceManager,
) *NvidiaDevicePlugin {
	return &NvidiaDevicePlugin{
		ctx:                         ctx,
		rm:                          resourceManager,
		config:                      o.config,
		deviceListEnvvar:            "NVIDIA_VISIBLE_DEVICES",
		deviceListStrategies:        deviceListStrategies,
		applyMutex:                  sync.Mutex{},
		disableHealthChecks:         nil,
		ackDisableHealthChecks:      nil,
		disableWatchAndRegister:     nil,
		ackDisableWatchAndRegister:  nil,
		socket:                      getPluginSocketPath(resourceManager.Resource()),
		cdiHandler:                  o.cdiHandler,
		cdiAnnotationPrefix:         *o.config.Flags.Plugin.CDIAnnotationPrefix,
		schedulerConfig:             schedulerConfig,
		operatingMode:               mode,
		pendingCDIRemovals:          make(map[string]struct{}),
		pendingMIGOwnershipRemovals: make(map[string]struct{}),
		migOwnership:                newFileMIGOwnershipStore(dynamicMIGOwnershipRoot),
		migMgr:                      migMgr,
		imexChannels:                o.imexChannels,
		deviceCache:                 "",
		listNodePods:                o.listNodePods,
		listLiveNodePods:            o.listLiveNodePods,
		prepareCache:                o.prepareVGPUCache,

		// These will be reinitialized every
		// time the plugin server is restarted.
		server: nil,
		health: nil,
		stop:   nil,
	}
}

func (plugin *NvidiaDevicePlugin) initialize() {
	plugin.server = grpc.NewServer(grpc.WaitForHandlers(true))
	parent := plugin.ctx
	if parent == nil {
		parent = context.Background()
	}
	plugin.runCtx, plugin.cancelRun = context.WithCancel(parent)
	plugin.deviceCache = ""
	plugin.topologyScoreCache = ""
	plugin.cgroupStartup = nvidia.CgroupStartup{}
	plugin.health = make(chan *rm.Device)
	plugin.stop = make(chan any)
	plugin.disableHealthChecks = make(chan bool, 1)
	plugin.ackDisableHealthChecks = make(chan bool, 1)
	plugin.disableWatchAndRegister = make(chan bool, 1)
	plugin.ackDisableWatchAndRegister = make(chan bool, 1)
}

func (plugin *NvidiaDevicePlugin) cleanup() {
	// stopLocked has drained the RPC handlers and workers for this run.
	plugin.unhealthy.Clear()
	plugin.server = nil
	plugin.health = nil
	plugin.stop = nil
	plugin.disableHealthChecks = nil
	plugin.ackDisableHealthChecks = nil
	plugin.disableWatchAndRegister = nil
	plugin.ackDisableWatchAndRegister = nil
}

// Devices overlays health updates without mutating the resource manager's
// devices, which registration and kubelet can read concurrently.
func (plugin *NvidiaDevicePlugin) Devices() rm.Devices {
	inventory := plugin.rm.Devices()
	devices := make(rm.Devices, len(inventory))
	for id, d := range inventory {
		// MIG responses expose the embedded Device directly, and MPS can
		// override its health. Paths and topology are read-only here.
		snapshot := *d
		if _, unhealthy := plugin.unhealthy.Load(id); unhealthy {
			snapshot.Health = kubeletdevicepluginv1beta1.Unhealthy
		}
		devices[id] = &snapshot
	}
	return devices
}

func (plugin *NvidiaDevicePlugin) startHealthChecks() {
	plugin.workers.Add(1)
	go func() {
		defer plugin.workers.Done()
		err := plugin.rm.CheckHealth(plugin.stop, plugin.health, plugin.disableHealthChecks, plugin.ackDisableHealthChecks)
		if err != nil {
			klog.Infof("Failed to start health check: %v; continuing with health checks disabled", err)
		}
	}()
}

// Start starts the gRPC server, registers the device plugin with the Kubelet,and starts the device healthchecks.
func (plugin *NvidiaDevicePlugin) Start(kubeletSocket string) (resultErr error) {
	plugin.lifecycleMu.Lock()
	defer plugin.lifecycleMu.Unlock()
	if plugin.server != nil {
		return fmt.Errorf("device plugin is already started")
	}
	plugin.initialize()
	cgroupAttempted := plugin.operatingMode == nvidia.CgroupMode
	defer func() {
		if resultErr != nil {
			if cgroupAttempted {
				plugin.clearCgroupComputeLabel()
			}
			resultErr = errors.Join(resultErr, plugin.stopLocked())
		}
	}()
	if plugin.operatingMode == nvidia.RemoteMode {
		// lupine serves these cards over the network and the scheduler hands
		// them out cluster wide from the annotation WatchAndRegister publishes.
		// Registering with kubelet as well would advertise the same cards
		// locally, so a pod landing here could take one lupine is already
		// serving. Publish, and stay out of kubelet's device list.
		//
		// Ahead of the MIG and inventory work below, none of which a node
		// serving its cards over the network has anything to do with.
		klog.InfoS("remote mode: publishing GPUs for lupine, not advertising them to kubelet",
			"node", util.NodeName)
		plugin.remoteUnhealthy = make(map[string]bool)
		plugin.startHealthChecks()
		plugin.workers.Add(1)
		go func() {
			defer plugin.workers.Done()
			plugin.WatchAndRegister(plugin.disableWatchAndRegister, plugin.ackDisableWatchAndRegister)
		}()
		return nil
	}

	if plugin.migMgr == nil {
		return fmt.Errorf("device-plugin NVML session manager is not configured (operating mode %q)", plugin.operatingMode)
	}
	if err := plugin.migMgr.Init(); err != nil {
		return fmt.Errorf("initialize device-plugin NVML session (operating mode %q): %w", plugin.operatingMode, err)
	}

	deviceNumbers, deviceNames, err := plugin.migMgr.deviceInventory()
	if err != nil {
		return err
	}

	// Prepare the lock directory before any dynamic MIG operation. A stale
	// lock can be left behind when the previous plugin process exits midway.
	if err = CreateMigApplyLockDir(); err != nil {
		return fmt.Errorf("create MIG lock directory: %w", err)
	}
	if err = RemoveMigApplyLock(); err != nil {
		return fmt.Errorf("remove MIG apply lock: %w", err)
	}

	if plugin.operatingMode == nvidia.CgroupMode {
		if err := plugin.prepareCgroup(); err != nil {
			return err
		}
	}

	if err = plugin.applyStartupMigMode(deviceNumbers, deviceNames); err != nil {
		return err
	}

	if plugin.cgroupUsesMPS() {
		if err := plugin.startMPSV3(); err != nil {
			return err
		}
	} else if plugin.operatingMode == nvidia.CgroupMode {
		if err := plugin.startCgroupCDI(); err != nil {
			return err
		}
	}

	err = plugin.Serve()
	if err != nil {
		klog.Infof("Could not start device plugin for '%s': %s", plugin.rm.Resource(), err)
		return err
	}
	klog.Infof("Starting to serve '%s' on %s", plugin.rm.Resource(), plugin.socket)

	err = plugin.Register(kubeletSocket)
	if err != nil {
		klog.Infof("Could not register device plugin: %s", err)
		return err
	}
	klog.Infof("Registered device plugin for '%s' with Kubelet", plugin.rm.Resource())

	plugin.startHealthChecks()

	plugin.workers.Add(1)
	go func() {
		defer plugin.workers.Done()
		plugin.WatchAndRegister(plugin.disableWatchAndRegister, plugin.ackDisableWatchAndRegister)
	}()
	if plugin.operatingMode == "mig" {
		// Pod annotations are the allocation source of truth. Periodically
		// reconcile the manager with live Pods so terminal or removed Pods
		// release their exact profile+placement allocation.
		plugin.workers.Add(1)
		go func() {
			defer plugin.workers.Done()
			plugin.runMigAnnotationReconciler(5 * time.Second)
		}()
	}

	if plugin.cgroupUsesMPS() {
		plugin.workers.Add(1)
		go func() { defer plugin.workers.Done(); plugin.runMPSV3Reconciler() }()
	} else if plugin.operatingMode == nvidia.CgroupMode {
		plugin.workers.Add(1)
		go func() { defer plugin.workers.Done(); plugin.runCgroupCDIReconciler() }()
	}
	if plugin.operatingMode == nvidia.CgroupMode {
		plugin.publishCgroupStatus(plugin.cgroupStartup)
	}
	return nil
}

// activeMigAllocationKeys extracts active placement reservations, including Pending Pods, and
// rejects invalid allocation metadata.
func (plugin *NvidiaDevicePlugin) activeMigAllocationKeys(pods []*corev1.Pod) (map[migAllocationKey]struct{}, error) {
	active := make(map[migAllocationKey]struct{})
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		if util.IsPodInTerminatedState(pod) {
			continue
		}
		allocations, err := nvidia.DecodeMigAllocations(pod.Annotations[nvidia.MigAllocationsAnnotation])
		if err != nil {
			return nil, fmt.Errorf("decode MIG allocations for pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		for _, allocation := range allocations {
			gpuIndex, ok := plugin.migMgr.gpuUUIDToIndex(allocation.GPUUUID)
			if !ok {
				return nil, fmt.Errorf("resolve active MIG parent GPU %q", allocation.GPUUUID)
			}
			active[allocationKey(gpuIndex, allocation.Profile, nvml.GpuInstancePlacement{Start: allocation.Placement.Start, Size: allocation.Placement.Size})] = struct{}{}
		}
	}
	return active, nil
}

func (plugin *NvidiaDevicePlugin) annotateMigRuntimeInfo(pod *corev1.Pod) error {
	allocations, err := nvidia.DecodeMigAllocations(pod.Annotations[nvidia.MigAllocationsAnnotation])
	if err != nil {
		return err
	}
	updated := false
	for i := range allocations {
		gpuIndex, ok := plugin.migMgr.gpuUUIDToIndex(allocations[i].GPUUUID)
		if !ok {
			return fmt.Errorf("resolve MIG parent GPU %q", allocations[i].GPUUUID)
		}
		info, ok := plugin.migMgr.AllocationRuntimeInfo(gpuIndex, allocations[i].Profile, nvml.GpuInstancePlacement{Start: allocations[i].Placement.Start, Size: allocations[i].Placement.Size})
		if !ok {
			continue // A later Allocate call may own another container's allocation.
		}
		allocations[i].MigUUID = info.MigUUID
		allocations[i].GPUInstanceID = uint32Ptr(info.GIID)
		allocations[i].ComputeInstanceID = uint32Ptr(info.CIID)
		updated = true
	}
	if !updated {
		return errors.New("no realised MIG allocation found for pod")
	}
	raw, err := json.Marshal(allocations)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": pod.ResourceVersion,
			"annotations": map[string]string{
				nvidia.MigAllocationsAnnotation: string(raw),
			},
		},
	})
	if err != nil {
		return err
	}
	if _, err := client.GetClient().CoreV1().Pods(pod.Namespace).Patch(plugin.operationContext(), pod.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return err
	}
	pod.Annotations[nvidia.MigAllocationsAnnotation] = string(raw)
	return nil
}

func uint32Ptr(value uint32) *uint32 {
	return &value
}

// reconcileActiveMigAllocations serializes MIG state changes with Allocate.
// API confirmation runs without applyMutex and is discarded if Allocate intervenes.
func (plugin *NvidiaDevicePlugin) reconcileActiveMigAllocations() error {
	plugin.applyMutex.Lock()
	defer plugin.applyMutex.Unlock()
	return plugin.reconcileActiveMigAllocationsLocked()
}

// reconcileActiveMigAllocationsLocked requires applyMutex on entry and return.
// It releases the lock only for live confirmation, then revalidates allocation
// generation before resetting hardware or deleting instances.
func (plugin *NvidiaDevicePlugin) reconcileActiveMigAllocationsLocked() error {
	if plugin.migConfirmationInFlight {
		return nil
	}
	now := plugin.confirmationNow
	if now == nil {
		now = time.Now
	}

	pods, err := plugin.listNodePodSnapshot()
	if err != nil {
		return err
	}
	active, err := plugin.activeMigAllocationKeys(pods)
	if err != nil {
		return err
	}
	// Cached absence only identifies candidates. Idle reconciler ticks and
	// pending CDI removals require no API request once startup is complete.
	needsConfirmation := !plugin.migPrimed
	var candidates []migAllocationKey
	plugin.migMgr.mu.Lock()
	for key, inst := range plugin.migMgr.byAllocation {
		if _, exists := active[key]; !exists && normalizedMIGState(inst) == migInstanceActive {
			needsConfirmation = true
			candidates = append(candidates, key)
		}
	}
	plugin.migMgr.mu.Unlock()
	complete := false
	if needsConfirmation {
		if !plugin.migConfirmationRetry.Ready(now()) {
			return nil
		}
		plugin.migConfirmationInFlight = true
		defer func() {
			plugin.migConfirmationInFlight = false
			plugin.migConfirmationRetry.Finish(now(), complete)
		}()
		generation := plugin.migAllocationGeneration
		// The caller owns applyMutex. Drop it around network I/O so kubelet
		// allocation is not stalled by a slow cleanup confirmation.
		plugin.applyMutex.Unlock()
		pods, err = plugin.listLiveNodePodSnapshot()
		plugin.applyMutex.Lock()
		if generation != plugin.migAllocationGeneration {
			// A new allocation may not have been visible to the API request.
			// Retry after backoff with a new cache snapshot and confirmation.
			return nil
		}
		if err != nil {
			return err
		}
		active, err = plugin.activeMigAllocationKeys(pods)
		if err != nil {
			return err
		}
	}
	if !needsConfirmation {
		plugin.migConfirmationRetry.Reset()
	}
	if !plugin.migPrimed {
		if err := plugin.primeMigManagerFromPods(pods); err != nil {
			return fmt.Errorf("prime MIG manager from Pod snapshot: %w", err)
		}
		inUse, err := plugin.migMgr.collectInUseGPUs(pods)
		if err != nil {
			return err
		}
		owned := map[string]migOwnershipRecord(nil)
		if plugin.migOwnership != nil {
			owned, err = plugin.migOwnership.Load()
			if err != nil {
				return fmt.Errorf("load dynamic MIG ownership: %w", err)
			}
		}
		if err := plugin.migMgr.RestoreAllocations(plugin.migResetDeviceCount, inUse, plugin.servedGPUIndices(), owned, plugin.schedulerConfig.AdoptExistingMIGInstances); err != nil {
			return fmt.Errorf("restore MIG instances during initialization: %w", err)
		}
		if err := plugin.persistTrackedMIGOwnership(); err != nil {
			return err
		}
		klog.InfoS("mig init: restored startup layout", "inUseGPUs", sortedIntSetKeys(inUse))
		if plugin.deviceListStrategies.AnyCDIEnabled() {
			if err := plugin.recoverDynamicMIGCDI(); err != nil {
				return fmt.Errorf("recover dynamic MIG CDI entries: %w", err)
			}
			if err := plugin.cdiHandler.CreateSpecFile(); err != nil {
				return fmt.Errorf("create parent GPU CDI spec after MIG recovery: %w", err)
			}
		}
		plugin.migPrimed = true
	}
	err = plugin.migMgr.ReconcileActiveAllocations(active)
	reclaimed, retryErr := plugin.migMgr.RetryErrorAllocations(active)
	err = errors.Join(err, retryErr)
	plugin.removeReclaimedMIGArtifacts(reclaimed)
	err = errors.Join(err, plugin.retryMIGOwnershipRemovals())
	// A live reservation omitted by the informer is still unresolved work,
	// even when the API request and hardware reconciliation both succeeded.
	complete = err == nil
	plugin.migMgr.mu.Lock()
	for _, key := range candidates {
		if inst := plugin.migMgr.byAllocation[key]; normalizedMIGState(inst) == migInstanceActive {
			complete = false
		}
	}
	plugin.migMgr.mu.Unlock()
	if !plugin.deviceListStrategies.AnyCDIEnabled() {
		return err
	}
	handler, ok := plugin.cdiHandler.(cdi.DynamicMIGInterface)
	if !ok {
		return fmt.Errorf("dynamic MIG CDI handler is unavailable")
	}
	if plugin.pendingCDIRemovals == nil {
		plugin.pendingCDIRemovals = make(map[string]struct{})
	}
	for uuid := range plugin.pendingCDIRemovals {
		plugin.migMgr.mu.Lock()
		_, live := plugin.migMgr.byAllocationMigUUID[uuid]
		plugin.migMgr.mu.Unlock()
		if live {
			delete(plugin.pendingCDIRemovals, uuid)
			continue
		}
		if removeErr := handler.RemoveDynamicMIGDevice(uuid); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove MIG CDI entry %s: %w", uuid, removeErr))
			continue
		}
		delete(plugin.pendingCDIRemovals, uuid)
	}
	return err
}

// prepareMigAllocationsLocked adopts cached runtime identities without resetting
// GPUs, deleting instances, replacing CDI state, or querying the API server.
// The caller holds applyMutex; destructive startup work is retried separately.
func (plugin *NvidiaDevicePlugin) prepareMigAllocationsLocked() error {
	if plugin.migPrimed {
		return nil
	}
	pods, err := plugin.listNodePodSnapshot()
	if err != nil {
		return err
	}
	return plugin.primeMigManagerFromPods(pods)
}

// releaseRenamedMigAllocationsLocked marks an instance idle when pod reserves
// its placement under another name of the same profile and the API server shows
// no live Pod holding the old name. The caller holds applyMutex.
func (plugin *NvidiaDevicePlugin) releaseRenamedMigAllocationsLocked(pod *corev1.Pod) error {
	if !plugin.migPrimed {
		// Cached recovery could adopt the old name again from a stale Pod.
		return nil
	}
	reserved, err := plugin.activeMigAllocationKeys([]*corev1.Pod{pod})
	if err != nil {
		return err
	}
	renamed := plugin.migMgr.renamedActiveAllocations(reserved)
	if len(renamed) == 0 {
		return nil
	}
	pods, err := plugin.listLiveNodePodSnapshot()
	if err != nil {
		return err
	}
	active, err := plugin.activeMigAllocationKeys(pods)
	if err != nil {
		return err
	}
	for uuid, key := range renamed {
		if _, held := active[key]; !held {
			plugin.migMgr.MarkIdle(uuid)
		}
	}
	return nil
}

// listLiveNodePodSnapshot confirms Pod state for destructive MIG operations.
// Missing configuration or API failures never fall back to cached absence.
func (plugin *NvidiaDevicePlugin) listLiveNodePodSnapshot() ([]*corev1.Pod, error) {
	if plugin.listLiveNodePods == nil {
		return nil, errors.New("live node Pod confirmation is not configured")
	}
	return plugin.listLiveNodePods()
}

// listNodePodSnapshot returns cached node Pods without contacting the API server.
func (plugin *NvidiaDevicePlugin) listNodePodSnapshot() ([]*corev1.Pod, error) {
	if plugin.listNodePods == nil {
		return nil, errors.New("node Pod informer is not configured")
	}
	return plugin.listNodePods()
}

// primeMigManagerFromPods adopts active runtime allocations while allowing Pending reservations
// that have not created instances yet.
func (plugin *NvidiaDevicePlugin) primeMigManagerFromPods(pods []*corev1.Pod) error {
	for _, pod := range pods {
		if pod == nil {
			continue
		}
		if util.IsPodInTerminatedState(pod) {
			continue
		}
		allocations, err := nvidia.DecodeMigAllocations(pod.Annotations[nvidia.MigAllocationsAnnotation])
		if err != nil {
			return err
		}
		for _, allocation := range allocations {
			// A Pending Pod can have scheduler reservations before Allocate
			// creates any runtime identity. Its placement remains in active.
			// DecodeMigAllocations already rejects partially populated identity.
			if allocation.MigUUID == "" && pod.Status.Phase == corev1.PodPending {
				continue
			}
			if allocation.MigUUID == "" || allocation.GPUInstanceID == nil || allocation.ComputeInstanceID == nil {
				return fmt.Errorf("active pod %s/%s MIG allocation lacks runtime identity", pod.Namespace, pod.Name)
			}
			gpuIndex, ok := plugin.migMgr.gpuUUIDToIndex(allocation.GPUUUID)
			if !ok {
				return fmt.Errorf("resolve active MIG parent GPU %q", allocation.GPUUUID)
			}
			if err := plugin.migMgr.AdoptAllocation(
				gpuIndex,
				allocation.Profile,
				allocation.MigUUID,
				nvml.GpuInstancePlacement{Start: allocation.Placement.Start, Size: allocation.Placement.Size},
				*allocation.GPUInstanceID,
				*allocation.ComputeInstanceID,
			); err != nil {
				return fmt.Errorf("adopt pod %s/%s MIG allocation: %w", pod.Namespace, pod.Name, err)
			}
		}
	}
	return nil
}

// recoverDynamicMIGCDI republishes adopted MIG instances during initialization.
// The caller holds applyMutex, including when retrying deferred initialization.
func (plugin *NvidiaDevicePlugin) recoverDynamicMIGCDI() error {
	handler, ok := plugin.cdiHandler.(cdi.DynamicMIGInterface)
	if !ok {
		return fmt.Errorf("dynamic MIG CDI handler is unavailable")
	}
	type tracked struct {
		key  migAllocationKey
		uuid string
	}
	plugin.migMgr.mu.Lock()
	allocations := make([]tracked, 0, len(plugin.migMgr.byAllocation))
	for key, inst := range plugin.migMgr.byAllocation {
		allocations = append(allocations, tracked{key: key, uuid: inst.MigUUID})
	}
	plugin.migMgr.mu.Unlock()
	live := make([]cdi.DynamicMIGDevice, 0, len(allocations))
	for _, allocation := range allocations {
		record, err := plugin.trackedMIGRecord(allocation.key)
		if err != nil {
			return err
		}
		if record.MIGUUID != allocation.uuid {
			return fmt.Errorf("MIG UUID changed during startup recovery")
		}
		live = append(live, record)
	}
	return handler.ReplaceDynamicMIGDevices(live)
}

func (plugin *NvidiaDevicePlugin) ensureTrackedMIGCDI(migUUID string) error {
	handler, ok := plugin.cdiHandler.(cdi.DynamicMIGInterface)
	if !ok {
		return fmt.Errorf("dynamic MIG CDI handler is unavailable")
	}
	plugin.migMgr.mu.Lock()
	key, found := plugin.migMgr.byAllocationMigUUID[migUUID]
	plugin.migMgr.mu.Unlock()
	if !found {
		return fmt.Errorf("MIG device %s is not managed by HAMi dynamic MIG", migUUID)
	}
	record, err := plugin.trackedMIGRecord(key)
	if err != nil {
		return err
	}
	if record.MIGUUID != migUUID {
		return fmt.Errorf("MIG UUID changed before CDI publication")
	}
	_, err = handler.EnsureDynamicMIGDevice(record)
	return err
}

func (plugin *NvidiaDevicePlugin) trackedMIGRecord(key migAllocationKey) (cdi.DynamicMIGDevice, error) {
	gpu, ret := plugin.migMgr.nvmllib.DeviceGetHandleByIndex(key.GPUIndex)
	if ret != nvml.SUCCESS {
		return cdi.DynamicMIGDevice{}, fmt.Errorf("get parent GPU %d: %s", key.GPUIndex, nvml.ErrorString(ret))
	}
	parentUUID, ret := gpu.GetUUID()
	if ret != nvml.SUCCESS {
		return cdi.DynamicMIGDevice{}, fmt.Errorf("get parent GPU UUID: %s", nvml.ErrorString(ret))
	}
	return plugin.dynamicMIGRecord(key.GPUIndex, parentUUID, key.Profile,
		nvml.GpuInstancePlacement{Start: key.Start, Size: key.Size})
}

func (plugin *NvidiaDevicePlugin) runMigAnnotationReconciler(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-plugin.operationContext().Done():
			return
		case <-ticker.C:
			if err := plugin.reconcileActiveMigAllocations(); err != nil {
				// Reconciliation is destructive, so API or annotation errors are
				// fail-closed and leave current MIG instances untouched.
				klog.InfoS("periodic MIG reconciliation skipped", "err", err)
			}
		}
	}
}

// applyStartupMigMode converges hardware MIG state with operatingMode using
// the start-cycle NVML session. Hardware capability comes from NVML
// (GetMigMode NOT_SUPPORTED is a no-op); MigProfileAllowlist is not used here
// because it only controls exposed scheduling profiles. Enabling remains
// best-effort so a busy card can keep running instances; disabling fails the
// start cycle so hami-core is never advertised while GPUs remain in MIG.
func (plugin *NvidiaDevicePlugin) applyStartupMigMode(deviceNumbers int, deviceNames []string) error {
	if plugin.migMgr == nil {
		return fmt.Errorf("MIG manager is not configured")
	}
	plugin.applyMutex.Lock()
	defer plugin.applyMutex.Unlock()
	if plugin.operatingMode == nvidia.MigMode {
		// Init clears allocations for each NVML session. Defer both hardware
		// recovery and CDI publication until the shared Pod cache is synced.
		plugin.migPrimed = false
		plugin.migResetDeviceCount = deviceNumbers
		if err := plugin.reconcileActiveMigAllocationsLocked(); err != nil {
			// CDI recovery errors must still fail startup. An unsynced informer
			// is retried before Allocate can publish a new dynamic MIG device.
			if plugin.deviceListStrategies.AnyCDIEnabled() && !errors.Is(err, nodepodinformer.ErrNotSynced) {
				return err
			}
			klog.InfoS("mig init: initialization deferred", "err", err)
		}
		return nil
	}
	// Already non-MIG hardware needs no Pod lookup or mode mutation. In
	// particular, a delayed informer must not block ordinary HamiCore startup.
	served := plugin.servedGPUIndices()
	needsDisable, err := plugin.migMgr.needsMigDisable(deviceNumbers, served)
	if err != nil {
		return fmt.Errorf("inspect MIG state for %s: %w", plugin.operatingMode, err)
	}
	if !needsDisable {
		return nil
	}
	if plugin.operatingMode == nvidia.CgroupMode {
		return fmt.Errorf("cgroup requires MIG disabled with no pending MIG transition; drain and configure the node before enabling this backend")
	}
	pods, detectErr := plugin.listLiveNodePodSnapshot()
	var inUse map[int]struct{}
	if detectErr == nil {
		inUse, detectErr = plugin.migMgr.collectInUseGPUs(pods)
	}
	if detectErr != nil {
		// Startup reset/disable is destructive. If Kubernetes allocation
		// state cannot be read reliably, preserve every GPU rather than
		// removing an allocation that is still active.
		klog.InfoS("mig init: allocation detection failed; preserving all GPUs", "err", detectErr)
		if inUse == nil {
			inUse = make(map[int]struct{})
		}
		for i := 0; i < deviceNumbers; i++ {
			inUse[i] = struct{}{}
		}
	}
	disabled, err := plugin.migMgr.DisableIdleGPUs(deviceNumbers, inUse, served)
	if err != nil {
		if errors.Is(err, errMigModeNeedsReset) {
			klog.ErrorS(err, "MIG disable needs manual operator action",
				"mode", plugin.operatingMode)
		}
		return fmt.Errorf("disable MIG for %s: %w", plugin.operatingMode, err)
	}
	klog.InfoS("mig init: disabled idle GPUs for non-MIG mode",
		"mode", plugin.operatingMode,
		"inUseGPUs", sortedIntSetKeys(inUse),
		"disabledGPUs", disabled)
	return nil
}

// servedGPUIndices returns the NVML indices of the GPUs in the resource map,
// which kubelet is told about. A MIG device index "gpu:mig" counts its parent.
func (plugin *NvidiaDevicePlugin) servedGPUIndices() map[int]struct{} {
	served := map[int]struct{}{}
	for _, d := range plugin.rm.Devices() {
		parent, _, _ := strings.Cut(d.Index, ":")
		if i, err := strconv.Atoi(parent); err == nil {
			served[i] = struct{}{}
		}
	}
	return served
}

// operationContext belongs to one start cycle; ctx remains the parent.
func (plugin *NvidiaDevicePlugin) operationContext() context.Context {
	if plugin.runCtx != nil {
		return plugin.runCtx
	}
	if plugin.ctx != nil {
		return plugin.ctx
	}
	return context.Background()
}

// Stop drains the current start cycle before releasing its NVML session.
func (plugin *NvidiaDevicePlugin) Stop() error {
	if plugin == nil {
		return nil
	}
	plugin.lifecycleMu.Lock()
	defer plugin.lifecycleMu.Unlock()
	return plugin.stopLocked()
}

func (plugin *NvidiaDevicePlugin) stopLocked() error {
	if plugin.cancelRun != nil {
		plugin.cancelRun()
	}
	if plugin.stop != nil {
		close(plugin.stop)
	}
	if plugin.server != nil {
		// WaitForHandlers also waits for Allocate cleanup after RPC cancellation.
		plugin.server.Stop()
	}
	plugin.workers.Wait()
	if plugin.mpsV3 != nil {
		plugin.mpsV3.close()
		plugin.mpsV3 = nil
	}
	if plugin.migMgr != nil {
		plugin.migMgr.Shutdown()
	}
	var err error
	if plugin.server != nil {
		err = os.Remove(plugin.socket)
		if os.IsNotExist(err) {
			err = nil
		}
	}
	plugin.cleanup()
	return err
}

// Serve starts the gRPC server of the device plugin.
func (plugin *NvidiaDevicePlugin) Serve() error {
	os.Remove(plugin.socket)
	sock, err := net.Listen("unix", plugin.socket)
	if err != nil {
		return err
	}

	kubeletdevicepluginv1beta1.RegisterDevicePluginServer(plugin.server, plugin)

	server := plugin.server
	plugin.workers.Add(1)
	go func() {
		defer plugin.workers.Done()
		lastCrashTime := time.Now()
		restartCount := 0
		for {
			// restart if it has not been too often
			// i.e. if server has crashed more than 5 times and it didn't last more than one hour each time
			if restartCount > 5 {
				// Stop must run outside this worker: it waits for workers and
				// for any startup rollback to finish before releasing NVML.
				go func() {
					if err := plugin.Stop(); err != nil {
						klog.ErrorS(err, "cleanup after repeated gRPC failure")
					}
					klog.Fatalf("GRPC server for '%s' has repeatedly crashed recently. Quitting", plugin.rm.Resource())
				}()
				return
			}

			klog.Infof("Starting GRPC server for '%s'", plugin.rm.Resource())
			err := server.Serve(sock)
			if err == nil || errors.Is(err, grpc.ErrServerStopped) {
				break
			}

			klog.Infof("GRPC server for '%s' crashed with error: %v", plugin.rm.Resource(), err)

			timeSinceLastCrash := time.Since(lastCrashTime).Seconds()
			lastCrashTime = time.Now()
			if timeSinceLastCrash > 3600 {
				// it has been one hour since the last crash.. reset the count
				// to reflect on the frequency
				restartCount = 0
			} else {
				restartCount++
			}
		}
	}()

	// Wait for server to start by launching a blocking connection
	conn, err := plugin.dial(plugin.socket, 5*time.Second)
	if err != nil {
		return err
	}
	conn.Close()

	return nil
}

// Register registers the device plugin for the given resourceName with Kubelet.
func (plugin *NvidiaDevicePlugin) Register(kubeletSocket string) error {
	if kubeletSocket == "" {
		klog.Info("Skipping registration with Kubelet")
		return nil
	}

	conn, err := plugin.dial(kubeletSocket, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()

	client := kubeletdevicepluginv1beta1.NewRegistrationClient(conn)
	reqt := &kubeletdevicepluginv1beta1.RegisterRequest{
		Version:      kubeletdevicepluginv1beta1.Version,
		Endpoint:     path.Base(plugin.socket),
		ResourceName: string(plugin.rm.Resource()),
		Options: &kubeletdevicepluginv1beta1.DevicePluginOptions{
			GetPreferredAllocationAvailable: enableGetPreferredAllocation,
		},
	}

	ctx, cancel := context.WithTimeout(plugin.operationContext(), 5*time.Second)
	defer cancel()
	_, err = client.Register(ctx, reqt)
	if err != nil {
		return err
	}
	return nil
}

// GetDevicePluginOptions returns the values of the optional settings for this plugin
func (plugin *NvidiaDevicePlugin) GetDevicePluginOptions(context.Context, *kubeletdevicepluginv1beta1.Empty) (*kubeletdevicepluginv1beta1.DevicePluginOptions, error) {
	options := &kubeletdevicepluginv1beta1.DevicePluginOptions{
		GetPreferredAllocationAvailable: enableGetPreferredAllocation,
	}
	return options, nil
}

// ListAndWatch lists devices and update that list according to the health status
func (plugin *NvidiaDevicePlugin) ListAndWatch(e *kubeletdevicepluginv1beta1.Empty, s kubeletdevicepluginv1beta1.DevicePlugin_ListAndWatchServer) error {
	lastHealth := make(map[string]string)
	send := func(onlyChanged bool) error {
		devices := plugin.apiDevices()
		health := make(map[string]string, len(devices))
		for _, d := range devices {
			health[d.ID] = d.Health
		}
		if onlyChanged && maps.Equal(lastHealth, health) {
			return nil
		}
		lastHealth = health
		return s.Send(&kubeletdevicepluginv1beta1.ListAndWatchResponse{Devices: devices})
	}
	err := send(false)
	if err != nil {
		klog.Errorf("Failed to send ListAndWatch response: %v", err)
		return err
	}

	var mpsTick <-chan time.Time
	if plugin.mpsV3 != nil {
		timer := time.NewTicker(5 * time.Second)
		defer timer.Stop()
		mpsTick = timer.C
	}
	for {
		select {
		case <-plugin.stop:
			return nil
		case <-mpsTick:
			if err := send(true); err != nil {
				return err
			}
		case d := <-plugin.health:
			// FIXME: there is no way to recover from the Unhealthy state.
			plugin.unhealthy.Store(d.ID, struct{}{})
			klog.Infof("'%s' device marked unhealthy: %s", plugin.rm.Resource(), d.ID)
			if err := send(false); err != nil {
				klog.Errorf("Failed to send health-update ListAndWatch response: %v", err)
				return nil
			}
		}
	}
}

// GetPreferredAllocation returns the preferred allocation from the set of devices specified in the request
func (plugin *NvidiaDevicePlugin) GetPreferredAllocation(ctx context.Context, r *kubeletdevicepluginv1beta1.PreferredAllocationRequest) (*kubeletdevicepluginv1beta1.PreferredAllocationResponse, error) {
	response := &kubeletdevicepluginv1beta1.PreferredAllocationResponse{}

	var annotatedRequests device.PodSingleDevice
	var pendingPod *corev1.Pod
	nodename := os.Getenv(util.NodeNameEnvName)
	if nodename != "" {
		current, err := getPendingPod(ctx, nodename)
		if err == nil && current != nil {
			pendingPod = current
			if podRequests, decodeErr := device.DecodePodDevices(device.InRequestDevices, current.Annotations); decodeErr == nil {
				annotatedRequests = podRequests[nvidia.NvidiaGPUDevice]
			}
		}
	}

	// Filter out empty annotations to match kubelet's ContainerRequests order.
	// Kubelet only sends requests for containers that need GPUs, but annotations
	// include all containers (init + regular), some of which may be empty.
	// annotationIndices keeps each entry's original PodDevices container
	// position, which the NUMA refit protocol requires.
	var nonEmptyAnnotations []device.ContainerDevices
	var annotationIndices []int
	for i, ann := range annotatedRequests {
		if len(ann) > 0 {
			nonEmptyAnnotations = append(nonEmptyAnnotations, ann)
			annotationIndices = append(annotationIndices, i)
		}
	}

	for idx, req := range r.ContainerRequests {
		if idx < len(nonEmptyAnnotations) {
			devices, err := plugin.selectPreferredDeviceIDsFromAnnotatedDevices(req.AvailableDeviceIDs, req.MustIncludeDeviceIDs, nonEmptyAnnotations[idx],
				reusableInitGPUs(pendingPod, podContainerNameAt(pendingPod, annotationIndices[idx])), int(req.AllocationSize))
			if err == nil {
				klog.V(5).Infof("selectPreferredDevice: %v", devices)
				response.ContainerResponses = append(response.ContainerResponses, &kubeletdevicepluginv1beta1.ContainerPreferredAllocationResponse{
					DeviceIDs: devices,
				})
			} else {
				klog.Warningf("err: %v", err)
				refitDevices, refitErr := plugin.tryNumaRefit(ctx, pendingPod, annotationIndices[idx], req, err)
				switch {
				case refitErr != nil:
					// Strict mode, or a committed refit kubelet cannot
					// honor: fail the pod's admission rather than running
					// misaligned or diverging from accounting. Mark the
					// bind failed so the node lock is released instead of
					// blocking the node until the lock timeout.
					if nodename != "" && pendingPod != nil {
						PodAllocationFailed(nodename, pendingPod, NodeLockNvidia)
					}
					return nil, refitErr
				case len(refitDevices) > 0:
					response.ContainerResponses = append(response.ContainerResponses, &kubeletdevicepluginv1beta1.ContainerPreferredAllocationResponse{
						DeviceIDs: refitDevices,
					})
				default:
					plugin.reportAnnotatedDeviceMismatch(pendingPod, idx, err)
				}
			}
		}
	}
	return response, nil
}

// errAnnotatedDeviceUnavailable indicates kubelet's available device set
// contains no replica of a scheduler-annotated GPU, typically because the
// Topology Manager restricted the allocation to a different NUMA node.
var errAnnotatedDeviceUnavailable = errors.New("no available slice device found for annotated GPU")

// reportAnnotatedDeviceMismatch surfaces an annotated-GPU mismatch for Pods
// that opt into NUMA alignment via the hami.io/numa-alignment annotation.
// Detection only: the preferred allocation response is left unchanged, so
// kubelet still falls back to its own device selection. The NUMA refit that
// acts on this condition is tracked in issue #2080.
func (plugin *NvidiaDevicePlugin) reportAnnotatedDeviceMismatch(pod *corev1.Pod, containerRequest int, err error) {
	if pod == nil || plugin.operatingMode == nvidia.MigMode || !errors.Is(err, errAnnotatedDeviceUnavailable) {
		return
	}

	mode, parseErr := util.GetNumaAlignmentModeByPod(pod)
	if parseErr != nil {
		klog.Warningf("ignoring invalid numa-alignment annotation on pod %s/%s: %v", pod.Namespace, pod.Name, parseErr)
		return
	}
	if mode == util.NumaAlignmentNone {
		return
	}

	const message = "scheduler-annotated GPU has no replica in kubelet's available devices and the NUMA refit did not handle it, so kubelet will select a device on its own"
	if mode == util.NumaAlignmentStrict {
		klog.ErrorS(err, message, "pod", klog.KObj(pod), "containerRequest", containerRequest, "numaAlignment", string(mode))
		return
	}
	klog.InfoS(message, "err", err, "pod", klog.KObj(pod), "containerRequest", containerRequest, "numaAlignment", string(mode))
}

// reusableInitGPUs returns the GPUs of the init containers that finish before
// the named container starts. Kubelet gives their replicas to the containers
// after them before it takes any other, whichever GPU the scheduler chose.
func reusableInitGPUs(pod *corev1.Pod, containerName string) map[string]bool {
	allocated, err := device.DecodePodDevices(device.SupportDevices, pod.Annotations)
	if err != nil {
		klog.ErrorS(err, "failed to decode the GPUs of the init containers", "pod", klog.KObj(pod))
		return nil
	}
	device.AlignLegacyInitSlots(pod, allocated)
	rows := allocated[nvidia.NvidiaGPUDevice]
	gpus := make(map[string]bool)
	for i := range pod.Spec.InitContainers {
		if i >= len(rows) || pod.Spec.InitContainers[i].Name == containerName {
			break
		}
		// A sidecar keeps running, so kubelet does not reuse its replicas.
		if util.IsSidecarContainer(&pod.Spec.InitContainers[i]) {
			continue
		}
		for _, dev := range rows[i] {
			gpus[physicalDeviceID(dev.UUID)] = true
		}
	}
	return gpus
}

// selectPreferredDeviceIDsFromAnnotatedDevices picks replicas of the annotated
// GPUs. A required replica on another GPU is accepted only if it is reused from
// an init container: it then stands in for one annotated GPU, which Allocate
// gives to the container anyway.
func (plugin *NvidiaDevicePlugin) selectPreferredDeviceIDsFromAnnotatedDevices(available, required []string, desired device.ContainerDevices, reusable map[string]bool, allocationSize int) ([]string, error) {
	if len(desired) < allocationSize {
		return nil, fmt.Errorf("annotated devices %d smaller than requested allocation size %d", len(desired), allocationSize)
	}

	requiredSet := make(map[string]bool, len(required))
	requiredByPhysical := make(map[string]int, len(required))
	availableByPhysical := make(map[string][]string)
	selected := make([]string, 0, allocationSize)

	for _, id := range required {
		requiredSet[id] = true
		requiredByPhysical[physicalDeviceID(id)]++
		selected = append(selected, id)
	}

	for _, id := range available {
		if requiredSet[id] {
			continue
		}
		availableByPhysical[physicalDeviceID(id)] = append(availableByPhysical[physicalDeviceID(id)], id)
	}

	missing := make([]string, 0, allocationSize)
	for _, dev := range desired[:allocationSize] {
		physicalID := physicalDeviceID(dev.UUID)
		if requiredByPhysical[physicalID] > 0 {
			requiredByPhysical[physicalID]--
			continue
		}
		missing = append(missing, physicalID)
	}
	need := len(missing)
	for physicalID, count := range requiredByPhysical {
		if reusable[physicalID] {
			need -= count
		}
	}

	unavailable := ""
	for _, physicalID := range missing {
		if need == 0 {
			break
		}
		candidates := availableByPhysical[physicalID]
		if len(candidates) == 0 {
			unavailable = physicalID
			continue
		}
		selected = append(selected, candidates[0])
		availableByPhysical[physicalID] = candidates[1:]
		need--
	}
	if need > 0 {
		return nil, fmt.Errorf("%w %s", errAnnotatedDeviceUnavailable, unavailable)
	}

	if len(selected) != allocationSize {
		// This can also indicate kubelet-vs-scheduler divergence, for
		// example MustIncludeDeviceIDs carrying replicas of a GPU the
		// scheduler never annotated. Classifying that case is deferred to
		// the NUMA refit (issue #2080).
		return nil, fmt.Errorf("preferred allocation selected %d devices, want %d", len(selected), allocationSize)
	}

	return selected, nil
}

func physicalDeviceID(id string) string {
	if strings.Contains(id, "::") {
		return rm.AnnotatedID(id).GetID()
	}
	// Handle virtual device format: GPU-UUID-N -> GPU-UUID
	// NVIDIA GPU UUID has exactly 5 dashes (GPU-xxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx)
	// Virtual devices append "-N" suffix, resulting in exactly 6 dashes
	if strings.Count(id, "-") == 6 {
		lastDash := strings.LastIndex(id, "-")
		if lastDash != -1 && lastDash < len(id)-1 {
			if _, err := strconv.Atoi(id[lastDash+1:]); err == nil {
				return id[:lastDash]
			}
		}
	}
	return id
}

func (plugin *NvidiaDevicePlugin) alignContainerDevicesWithAllocatedIDs(devreq device.ContainerDevices, deviceIDs []string, reusable map[string]bool) (device.ContainerDevices, error) {
	if len(devreq) != len(deviceIDs) {
		return nil, errors.New("device number not matched")
	}

	// Kubelet reports device IDs in its own order, so pair each ID with the
	// annotated entry for the same physical device. Positional pairing kept
	// the annotation order for Usedmem and Usedcores, which attached the
	// per device CUDA memory limit to the wrong GPU whenever the orders
	// diverged on devices with different requested memory.
	aligned := make(device.ContainerDevices, len(deviceIDs))
	matched := make([]bool, len(deviceIDs))
	used := make([]bool, len(devreq))
	for i, id := range deviceIDs {
		phys := physicalDeviceID(id)
		for j := range devreq {
			if !used[j] && physicalDeviceID(devreq[j].UUID) == phys {
				aligned[i] = devreq[j]
				aligned[i].UUID = phys
				matched[i] = true
				used[j] = true
				break
			}
		}
	}
	// Entries without a UUID match keep the previous behavior: adopt the
	// kubelet selected device in annotation order. A replica reused from an
	// init container is no selection for this container, so the entry keeps the
	// GPU on which the scheduler accounts for it.
	next := 0
	for i := range aligned {
		if matched[i] {
			continue
		}
		for used[next] {
			next++
		}
		aligned[i] = devreq[next]
		aligned[i].UUID = physicalDeviceID(deviceIDs[i])
		if reusable[aligned[i].UUID] {
			aligned[i].UUID = physicalDeviceID(devreq[next].UUID)
		}
		used[next] = true
	}

	return aligned, nil
}

// Allocate which return list of devices.
func (plugin *NvidiaDevicePlugin) Allocate(ctx context.Context, reqs *kubeletdevicepluginv1beta1.AllocateRequest) (_ *kubeletdevicepluginv1beta1.AllocateResponse, err error) {
	// Kubelet may issue Allocate calls concurrently. The pending-pod
	// annotation protocol and dynamic MIG preparation are node-global, so keep
	// pod selection, GI/CI creation, and annotation consumption atomic.
	plugin.applyMutex.Lock()
	defer plugin.applyMutex.Unlock()
	plugin.migAllocationGeneration++
	allocationCompleted := false
	var mpsRollback []string
	var cgroupRollback []string
	defer func() {
		if allocationCompleted {
			return
		}
		if len(mpsRollback) > 0 {
			plugin.rollbackMPSV3(mpsRollback)
		}
		if len(cgroupRollback) > 0 {
			plugin.rollbackCgroupCDI(cgroupRollback)
		}
	}()
	nodename := os.Getenv(util.NodeNameEnvName)

	klog.InfoS("Allocate", "request", reqs)
	responses := kubeletdevicepluginv1beta1.AllocateResponse{}
	current, err := getPendingPod(ctx, nodename)
	if err != nil {
		//nodelock.ReleaseNodeLock(nodename, NodeLockNvidia, current)
		return &responses, err
	}
	klog.Infof("Allocate pod name is %s/%s, annotation is %+v", current.Namespace, current.Name, current.Annotations)
	if plugin.operatingMode == nvidia.CgroupMode && !plugin.cgroupUsesMPS() {
		if err := rejectMPSV3OnTimeSlicing(current); err != nil {
			PodAllocationFailed(nodename, current, NodeLockNvidia)
			return &responses, err
		}
	}
	ctx, span := startAllocateSpan(ctx, current, nodename)
	defer func() {
		if err != nil {
			tracing.SetError(span, err.Error())
		}
		span.End()
	}()

	if plugin.operatingMode == nvidia.MigMode && plugin.migMgr != nil {
		// Adopt existing instances before recording the rollback baseline;
		// a later allocation failure must never release recovered workloads.
		if err := plugin.prepareMigAllocationsLocked(); err != nil {
			PodAllocationFailed(nodename, current, NodeLockNvidia)
			return nil, fmt.Errorf("recover MIG allocations before allocation: %w", err)
		}
		if err := plugin.releaseRenamedMigAllocationsLocked(current); err != nil {
			// The old name stays active, so EnsureAllocation refuses the placement.
			klog.ErrorS(err, "failed to confirm the release of renamed MIG allocations", "pod", klog.KObj(current))
		}
		plugin.migMgr.mu.Lock()
		before := make(map[string]migInstanceState, len(plugin.migMgr.byAllocationMigUUID))
		for uuid, key := range plugin.migMgr.byAllocationMigUUID {
			before[uuid] = normalizedMIGState(plugin.migMgr.byAllocation[key])
		}
		plugin.migMgr.mu.Unlock()
		defer func() {
			if allocationCompleted {
				return
			}
			plugin.migMgr.mu.Lock()
			var created, reused []string
			for uuid := range plugin.migMgr.byAllocationMigUUID {
				state, existed := before[uuid]
				if !existed {
					created = append(created, uuid)
				} else if state == migInstanceIdle {
					reused = append(reused, uuid)
				}
			}
			plugin.migMgr.mu.Unlock()
			for _, uuid := range created {
				if err := plugin.migMgr.Release(uuid); err != nil {
					klog.ErrorS(err, "failed to roll back MIG allocation", "uuid", uuid)
					continue
				}
				plugin.removeReclaimedMIGArtifacts([]string{uuid})
			}
			for _, uuid := range reused {
				plugin.migMgr.MarkIdle(uuid)
			}
		}()
	}

	podSingleDev, err := decodePodSingleDevice(nvidia.NvidiaGPUDevice, current)
	if err != nil {
		PodAllocationFailed(nodename, current, NodeLockNvidia)
		return &responses, err
	}

	var deviceIDs []string
	for idx, req := range reqs.ContainerRequests {
		if len(req.DevicesIds) == 0 {
			PodAllocationFailed(nodename, current, NodeLockNvidia)
			return nil, fmt.Errorf("invalid allocation request with no devices requested")
		}

		// If the devices being allocated are replicas, then (conditionally)
		// error out if more than one resource is being allocated.

		if strings.Contains(req.DevicesIds[0], "MIG") {
			if failRequestsGreaterThanOne := plugin.config.Sharing.TimeSlicing.FailRequestsGreaterThanOne; failRequestsGreaterThanOne != nil && *failRequestsGreaterThanOne && rm.AnnotatedIDs(req.DevicesIds).AnyHasAnnotations() {
				if len(req.DevicesIds) > 1 {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, fmt.Errorf("request for '%v: %v' too large: maximum request size for shared resources is 1", plugin.rm.Resource(), len(req.DevicesIds))
				}
			}

			for _, id := range req.DevicesIds {
				if !plugin.rm.Devices().Contains(id) {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, fmt.Errorf("invalid allocation request for '%s': unknown device: %s", plugin.rm.Resource(), id)
				}
			}
			if plugin.operatingMode == nvidia.MigMode && plugin.deviceListStrategies.AnyCDIEnabled() {
				for _, id := range req.DevicesIds {
					if err := plugin.ensureTrackedMIGCDI(rm.AnnotatedID(id).GetID()); err != nil {
						PodAllocationFailed(nodename, current, NodeLockNvidia)
						return nil, err
					}
				}
			}

			response, err := plugin.getAllocateResponse(req.DevicesIds)
			if err != nil {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return nil, fmt.Errorf("failed to get allocate response: %v", err)
			}
			responses.ContainerResponses = append(responses.ContainerResponses, response)
			for _, id := range req.DevicesIds {
				deviceIDs = append(deviceIDs, rm.AnnotatedID(id).GetID())
			}
		} else {
			currentCtr, devreq, err := popNextContainerDevices(current, podSingleDev)
			klog.Infoln("deviceAllocateFromAnnotation=", devreq)
			if err != nil {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return &kubeletdevicepluginv1beta1.AllocateResponse{}, err
			}
			if len(devreq) != len(reqs.ContainerRequests[idx].DevicesIds) {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return &kubeletdevicepluginv1beta1.AllocateResponse{}, errors.New("device number not matched")
			}
			if enableGetPreferredAllocation && plugin.operatingMode != "mig" {
				alignedDevreq, err := plugin.alignContainerDevicesWithAllocatedIDs(devreq, reqs.ContainerRequests[idx].DevicesIds, reusableInitGPUs(current, currentCtr.Name))
				if err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return &kubeletdevicepluginv1beta1.AllocateResponse{}, err
				}
				devreq = alignedDevreq
			}
			// After alignment, so a share is measured against the card the
			// container actually gets: alignment can move an unmatched entry onto
			// the device the kubelet picked while carrying its memory across, and
			// that memory is what the limits below are built from.
			if err := plugin.validateContainerAllocation(&currentCtr, devreq); err != nil {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return &kubeletdevicepluginv1beta1.AllocateResponse{}, err
			}
			if plugin.operatingMode == "mig" {
				if err := plugin.validateMigAllocation(current, &currentCtr); err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return &kubeletdevicepluginv1beta1.AllocateResponse{}, err
				}
			}
			requestIDs, err := plugin.GetContainerDeviceStrArray(devreq, current, currentCtr.Name)
			if err != nil {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return nil, fmt.Errorf("resolve allocated NVIDIA devices: %w", err)
			}
			if plugin.operatingMode == "mig" {
				if err := plugin.annotateMigRuntimeInfo(current); err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, fmt.Errorf("record MIG runtime placement: %w", err)
				}
			}
			response, err := plugin.getAllocateResponse(requestIDs)
			if err != nil {
				PodAllocationFailed(nodename, current, NodeLockNvidia)
				return nil, fmt.Errorf("failed to get allocate response: %v", err)
			}

			if plugin.cgroupUsesMPS() {
				key, created, err := plugin.allocateMPSV3(ctx, current, &currentCtr, devreq, response)
				if created {
					mpsRollback = append(mpsRollback, key)
				}
				if err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, err
				}
			} else if plugin.operatingMode == nvidia.CgroupMode {
				// time-slicing: hard memory limit only. Do not start MPS and do not mount libvgpu.
				name, created, err := plugin.allocateCgroup(current, &currentCtr, devreq, response)
				if created {
					cgroupRollback = append(cgroupRollback, name)
				}
				if err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, err
				}
			} else if plugin.operatingMode != "mig" {
				for i, dev := range devreq {
					limitKey := fmt.Sprintf("CUDA_DEVICE_MEMORY_LIMIT_%v", i)
					response.Envs[limitKey] = fmt.Sprintf("%vm", dev.Usedmem)
				}
				response.Envs["CUDA_DEVICE_SM_LIMIT"] = fmt.Sprint(devreq[0].Usedcores)
				response.Envs["CUDA_DEVICE_MEMORY_SHARED_CACHE"] = fmt.Sprintf("%s/vgpu/%s", hostHookPath, sharedCacheName)
				if plugin.schedulerConfig.DeviceMemoryScaling != nil && *plugin.schedulerConfig.DeviceMemoryScaling > 1 {
					response.Envs["CUDA_OVERSUBSCRIBE"] = "true"
				}
				if plugin.schedulerConfig.LogLevel != nil && *plugin.schedulerConfig.LogLevel != "" {
					response.Envs["LIBCUDA_LOG_LEVEL"] = string(*plugin.schedulerConfig.LogLevel)
				}
				if plugin.schedulerConfig.DisableCoreLimit {
					response.Envs[util.CoreLimitSwitch] = "disable"
				}
				if plugin.prepareCache == nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, errors.New("vGPU cache manager is not configured")
				}
				cacheFileHostDirectory, err := plugin.prepareCache(string(current.UID), currentCtr.Name)
				if err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, fmt.Errorf("prepare vGPU cache directory: %w", err)
				}
				if err := prepareHostPIDLockParentForAllocation(); err != nil {
					PodAllocationFailed(nodename, current, NodeLockNvidia)
					return nil, fmt.Errorf(
						"failed to prepare host PID lock parent: %w", err)
				}
				response.Mounts = append(response.Mounts,
					&kubeletdevicepluginv1beta1.Mount{ContainerPath: fmt.Sprintf("%s/vgpu/libvgpu.so", hostHookPath),
						HostPath: GetLibPath(),
						ReadOnly: true},
					&kubeletdevicepluginv1beta1.Mount{ContainerPath: fmt.Sprintf("%s/vgpu", hostHookPath),
						HostPath: cacheFileHostDirectory,
						ReadOnly: false},
				)
				configureHostPIDLockParentMount(response)
				configureHostPIDBroker(response)
				if resolveLimitDelivery(current, plugin.schedulerConfig.LimitDelivery) == nvidia.LimitDeliveryFile {
					limitsFile, err := writeContainerLimits(cacheFileHostDirectory, response.Envs, &currentCtr)
					if err != nil {
						PodAllocationFailed(nodename, current, NodeLockNvidia)
						return nil, fmt.Errorf("write GPU limits file: %w", err)
					}
					response.Mounts = append(response.Mounts, &kubeletdevicepluginv1beta1.Mount{
						ContainerPath: overrideEnvContainerPath,
						HostPath:      limitsFile,
						ReadOnly:      true,
					})
				}
				found := false
				userSpecified := false
				for _, val := range currentCtr.Env {
					if strings.Compare(val.Name, "CUDA_DISABLE_CONTROL") == 0 {
						userSpecified = true
						// if env existed but is set to false or can not be parsed, ignore
						t, _ := strconv.ParseBool(val.Value)
						if !t {
							continue
						}
						// only env existed and set to true, we mark it "found"
						found = true
						break
					}
				}
				// auto-inject CUDA_DISABLE_CONTROL=true only when the user hasn't
				// set it explicitly and every allocated device is a whole GPU
				if !userSpecified && plugin.wholeGPUDisableHAMiCoreAllowed() {
					isWhole := isWholeGPUAllocation(devreq, plugin.rm)
					if isWhole {
						response.Envs["CUDA_DISABLE_CONTROL"] = "true"
						klog.Infof("whole-GPU allocation: injecting CUDA_DISABLE_CONTROL=true (pod=%s/%s, container=%s)",
							current.Namespace, current.Name, currentCtr.Name)
						// mark found so the ld.so.preload mount below is skipped
						found = true
					}
				}
				if !found {
					response.Mounts = append(response.Mounts, &kubeletdevicepluginv1beta1.Mount{ContainerPath: "/etc/ld.so.preload",
						HostPath: hostHookPath + "/vgpu/ld.so.preload",
						ReadOnly: true},
					)
				}
				_, err = os.Stat(fmt.Sprintf("%s/vgpu/license", hostHookPath))
				if err == nil {
					response.Mounts = append(response.Mounts, &kubeletdevicepluginv1beta1.Mount{
						ContainerPath: "/tmp/license",
						HostPath:      fmt.Sprintf("%s/vgpu/license", hostHookPath),
						ReadOnly:      true,
					})
					response.Mounts = append(response.Mounts, &kubeletdevicepluginv1beta1.Mount{
						ContainerPath: "/usr/bin/vgpuvalidator",
						HostPath:      fmt.Sprintf("%s/vgpu/vgpuvalidator", hostHookPath),
						ReadOnly:      true,
					})
				}
			}
			responses.ContainerResponses = append(responses.ContainerResponses, response)
			deviceIDs = append(deviceIDs, requestIDs...)
		}
	}

	if err := patchErasedAnnotation(current, nvidia.NvidiaGPUDevice, podSingleDev); err != nil {
		klog.Errorf("erase allocated containers annotation error: %v", err)
		PodAllocationFailed(nodename, current, NodeLockNvidia)
		return &kubeletdevicepluginv1beta1.AllocateResponse{}, err
	}

	klog.InfoS("Allocate Response", tracing.WithTraceID(span, "pod", klog.KObj(current), "responses", responses.ContainerResponses)...)
	span.SetAttributes(tracing.DeviceUUIDsKey.StringSlice(deviceIDs))
	PodAllocationTrySuccess(nodename, nvidia.NvidiaGPUDevice, NodeLockNvidia, current)
	allocationCompleted = true
	return &responses, nil
}

func (plugin *NvidiaDevicePlugin) getAllocateResponse(requestIds []string) (*kubeletdevicepluginv1beta1.ContainerAllocateResponse, error) {
	deviceIDs := plugin.uniqueDeviceIDsFromAnnotatedDeviceIDs(requestIds)

	// Create an empty response that will be updated as required below.
	response := &kubeletdevicepluginv1beta1.ContainerAllocateResponse{
		Envs: make(map[string]string),
	}
	if plugin.deviceListStrategies.AnyCDIEnabled() {
		responseID := uuid.New().String()
		cdiIDs := deviceIDs
		if plugin.operatingMode == nvidia.MigMode {
			seen := make(map[string]struct{}, len(requestIds))
			cdiIDs = nil
			for _, id := range rm.AnnotatedIDs(requestIds).GetIDs() {
				if _, duplicate := seen[id]; duplicate {
					continue
				}
				seen[id] = struct{}{}
				cdiIDs = append(cdiIDs, id)
			}
		}
		if err := plugin.updateResponseForCDI(response, responseID, cdiIDs...); err != nil {
			return nil, fmt.Errorf("failed to get allocate response for CDI: %v", err)
		}
	}
	// The following modifications are only made if at least one non-CDI device
	// list strategy is selected.
	if plugin.deviceListStrategies.AllCDIEnabled() {
		return response, nil
	}

	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyEnvVar) {
		plugin.updateResponseForDeviceListEnvVar(response, deviceIDs...)
		plugin.updateResponseForImexChannelsEnvVar(response)
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyVolumeMounts) {
		plugin.updateResponseForDeviceMounts(response, deviceIDs...)
	}
	if plugin.config.Flags.Plugin.PassDeviceSpecs != nil && *plugin.config.Flags.Plugin.PassDeviceSpecs {
		response.Devices = append(response.Devices, plugin.apiDeviceSpecs(*plugin.config.Flags.NvidiaDevRoot, requestIds)...)
	}
	if plugin.config.Flags.GDRCopyEnabled != nil && *plugin.config.Flags.GDRCopyEnabled {
		response.Envs["NVIDIA_GDRCOPY"] = "enabled"
	}
	if plugin.config.Flags.GDSEnabled != nil && *plugin.config.Flags.GDSEnabled {
		response.Envs["NVIDIA_GDS"] = "enabled"
	}
	if plugin.config.Flags.MOFEDEnabled != nil && *plugin.config.Flags.MOFEDEnabled {
		response.Envs["NVIDIA_MOFED"] = "enabled"
	}
	return response, nil
}

// updateResponseForCDI updates the specified response for the given device IDs.
// This response contains the annotations required to trigger CDI injection in the container engine or nvidia-container-runtime.
func (plugin *NvidiaDevicePlugin) updateResponseForCDI(response *kubeletdevicepluginv1beta1.ContainerAllocateResponse, responseID string, deviceIDs ...string) error {
	var devices []string
	for _, id := range deviceIDs {
		if plugin.operatingMode == nvidia.MigMode && strings.HasPrefix(id, "MIG-") {
			name, err := cdi.DynamicMIGName(id)
			if err != nil {
				return err
			}
			devices = append(devices, plugin.cdiHandler.QualifiedName(cdi.DynamicMIGClass, name))
		} else {
			devices = append(devices, plugin.cdiHandler.QualifiedName("gpu", id))
		}
	}
	for _, channel := range plugin.imexChannels {
		devices = append(devices, plugin.cdiHandler.QualifiedName("imex-channel", channel.ID))
	}

	devices = append(devices, plugin.cdiHandler.AdditionalDevices()...)

	if len(devices) == 0 {
		return nil
	}

	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDIAnnotations) {
		annotations, err := plugin.getCDIDeviceAnnotations(responseID, devices...)
		if err != nil {
			return err
		}
		response.Annotations = annotations
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDICRI) {
		for _, device := range devices {
			cdiDevice := kubeletdevicepluginv1beta1.CDIDevice{
				Name: device,
			}
			response.CdiDevices = append(response.CdiDevices, &cdiDevice)
		}
	}

	return nil
}

func (plugin *NvidiaDevicePlugin) getCDIDeviceAnnotations(id string, devices ...string) (map[string]string, error) {
	annotations, err := cdiapi.UpdateAnnotations(map[string]string{}, "nvidia-device-plugin", id, devices)
	if err != nil {
		return nil, fmt.Errorf("failed to add CDI annotations: %v", err)
	}

	if plugin.cdiAnnotationPrefix == spec.DefaultCDIAnnotationPrefix {
		return annotations, nil
	}

	// update annotations if a custom CDI prefix is configured
	updatedAnnotations := make(map[string]string)
	for k, v := range annotations {
		newKey := plugin.cdiAnnotationPrefix + strings.TrimPrefix(k, spec.DefaultCDIAnnotationPrefix)
		updatedAnnotations[newKey] = v
	}

	return updatedAnnotations, nil
}

// PreStartContainer is unimplemented for this plugin
func (plugin *NvidiaDevicePlugin) PreStartContainer(context.Context, *kubeletdevicepluginv1beta1.PreStartContainerRequest) (*kubeletdevicepluginv1beta1.PreStartContainerResponse, error) {
	return &kubeletdevicepluginv1beta1.PreStartContainerResponse{}, nil
}

// dial establishes the gRPC communication with the registered device plugin.
func (plugin *NvidiaDevicePlugin) dial(unixSocketPath string, timeout time.Duration) (*grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(plugin.operationContext(), timeout)
	defer cancel()
	//nolint:staticcheck  // TODO: Switch to grpc.NewClient
	c, err := grpc.DialContext(ctx, unixSocketPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		//nolint:staticcheck  // TODO: WithBlock is deprecated.
		grpc.WithBlock(),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		}),
	)
	if err != nil {
		return nil, err
	}

	return c, nil
}

func (plugin *NvidiaDevicePlugin) uniqueDeviceIDsFromAnnotatedDeviceIDs(ids []string) []string {
	var deviceIDs []string
	if *plugin.config.Flags.Plugin.DeviceIDStrategy == spec.DeviceIDStrategyUUID {
		deviceIDs = rm.AnnotatedIDs(ids).GetIDs()
	}
	if *plugin.config.Flags.Plugin.DeviceIDStrategy == spec.DeviceIDStrategyIndex {
		deviceIDs = plugin.rm.Devices().Subset(ids).GetIndices()
	}
	var uniqueIDs []string
	seen := make(map[string]bool)
	for _, id := range deviceIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		uniqueIDs = append(uniqueIDs, id)
	}
	return uniqueIDs
}

// updateResponseForDeviceListEnvVar sets the environment variable for the requested devices.
func (plugin *NvidiaDevicePlugin) updateResponseForDeviceListEnvVar(response *kubeletdevicepluginv1beta1.ContainerAllocateResponse, deviceIDs ...string) {
	response.Envs[deviceListEnvVar] = strings.Join(deviceIDs, ",")
}

// updateResponseForImexChannelsEnvVar sets the environment variable for the requested IMEX channels.
func (plugin *NvidiaDevicePlugin) updateResponseForImexChannelsEnvVar(response *kubeletdevicepluginv1beta1.ContainerAllocateResponse) {
	var channelIDs []string
	for _, channel := range plugin.imexChannels {
		channelIDs = append(channelIDs, channel.ID)
	}
	if len(channelIDs) > 0 {
		response.Envs[spec.ImexChannelEnvVar] = strings.Join(channelIDs, ",")
	}
}

// updateResponseForDeviceMounts sets the mounts required to request devices if volume mounts are used.
func (plugin *NvidiaDevicePlugin) updateResponseForDeviceMounts(response *kubeletdevicepluginv1beta1.ContainerAllocateResponse, deviceIDs ...string) {
	plugin.updateResponseForDeviceListEnvVar(response, deviceListAsVolumeMountsContainerPathRoot)

	for _, id := range deviceIDs {
		mount := &kubeletdevicepluginv1beta1.Mount{
			HostPath:      deviceListAsVolumeMountsHostPath,
			ContainerPath: filepath.Join(deviceListAsVolumeMountsContainerPathRoot, id),
		}
		response.Mounts = append(response.Mounts, mount)
	}
	for _, channel := range plugin.imexChannels {
		mount := &kubeletdevicepluginv1beta1.Mount{
			HostPath:      deviceListAsVolumeMountsHostPath,
			ContainerPath: filepath.Join(deviceListAsVolumeMountsContainerPathRoot, "imex", channel.ID),
		}
		response.Mounts = append(response.Mounts, mount)
	}
}

func (plugin *NvidiaDevicePlugin) apiDeviceSpecs(devRoot string, ids []string) []*kubeletdevicepluginv1beta1.DeviceSpec {
	optional := map[string]bool{
		"/dev/nvidiactl":        true,
		"/dev/nvidia-uvm":       true,
		"/dev/nvidia-uvm-tools": true,
		"/dev/nvidia-modeset":   true,
	}

	paths := plugin.rm.GetDevicePaths(ids)

	var specs []*kubeletdevicepluginv1beta1.DeviceSpec
	for _, p := range paths {
		if optional[p] {
			if _, err := os.Stat(p); err != nil {
				continue
			}
		}
		spec := &kubeletdevicepluginv1beta1.DeviceSpec{
			ContainerPath: p,
			HostPath:      filepath.Join(devRoot, p),
			Permissions:   "rw",
		}
		specs = append(specs, spec)
	}

	for _, channel := range plugin.imexChannels {
		spec := &kubeletdevicepluginv1beta1.DeviceSpec{
			ContainerPath: channel.Path,
			// TODO: The HostPath property for a channel is not the correct value to use here.
			// The `devRoot` there represents the devRoot in the current container when discovering devices
			// and is set to "{{ .*config.Flags.Plugin.ContainerDriverRoot }}/dev".
			// The devRoot in this context is the {{ .config.Flags.NvidiaDevRoot }} and defines the
			// root for device nodes on the host. This is usually / or /run/nvidia/driver when the
			// driver container is used.
			HostPath:    filepath.Join(devRoot, channel.Path),
			Permissions: "rw",
		}
		specs = append(specs, spec)
	}

	return specs
}

func (plugin *NvidiaDevicePlugin) apiDevices() []*kubeletdevicepluginv1beta1.Device {
	numaTopology := plugin.schedulerConfig.EnableNUMATopology != nil && *plugin.schedulerConfig.EnableNUMATopology
	deviceSplitCount := uint(10)
	if plugin.schedulerConfig.DeviceSplitCount != nil {
		deviceSplitCount = *plugin.schedulerConfig.DeviceSplitCount
	}
	devices := plugin.Devices().GetPluginDevices(deviceSplitCount, numaTopology)
	if plugin.mpsV3 != nil {
		for _, d := range devices {
			if !plugin.mpsV3.gpuHealthy(physicalDeviceID(d.ID)) {
				d.Health = kubeletdevicepluginv1beta1.Unhealthy
			}
		}
	}
	return devices
}

// wholeGPUDisableHAMiCore turns on injecting CUDA_DISABLE_CONTROL=true
// instead of the ld.so.preload mount for whole-GPU allocations.
var wholeGPUDisableHAMiCore = os.Getenv("DISABLE_HAMI_CORE_FOR_WHOLE_GPU") == "true"

// wholeGPUDisableHAMiCoreAllowed reports whether the interception hook may be
// disabled for whole-GPU allocations on this node: a scaled device needs the
// hook to enforce the scaling, so it never qualifies.
func (plugin *NvidiaDevicePlugin) wholeGPUDisableHAMiCoreAllowed() bool {
	return wholeGPUDisableHAMiCore &&
		*plugin.schedulerConfig.DeviceMemoryScaling == 1 &&
		*plugin.schedulerConfig.DeviceCoreScaling == 1
}

// isWholeGPUAllocation reports whether every allocated device is whole: full
// memory, and cores fully requested or unrequested (annotation Usedcores 0
// means unbounded). Usedmem is MiB, TotalMemory bytes. On any doubt (empty
// devreq, nil rm, unknown device) it fails closed to the ld.so.preload path.
func isWholeGPUAllocation(devreq device.ContainerDevices, rm rm.ResourceManager) bool {
	if len(devreq) == 0 {
		return false
	}
	if rm == nil {
		return false
	}
	allDevices := rm.Devices()
	for _, dev := range devreq {
		deviceInfo := allDevices.GetByID(dev.UUID)
		if deviceInfo == nil {
			return false
		}
		totalMiB := deviceInfo.TotalMemory / (1024 * 1024)
		if uint64(dev.Usedmem) != totalMiB || (dev.Usedcores != 0 && dev.Usedcores != nvidia.WholeGPUUsedCores) {
			return false
		}
	}
	return true
}
