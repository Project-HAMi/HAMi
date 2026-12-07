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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/NVIDIA/go-nvlib/pkg/nvlib/device"
	nvinfo "github.com/NVIDIA/go-nvlib/pkg/nvlib/info"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	spec "github.com/NVIDIA/k8s-device-plugin/api/config/v1"
	"github.com/fsnotify/fsnotify"
	cli "github.com/urfave/cli/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	errorsutil "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	kubeletdevicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/info"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/nodepodinformer"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/plugin"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/rm"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/vgpucache"
	"github.com/Project-HAMi/HAMi/pkg/device-plugin/nvidiadevice/nvinternal/watch"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	flagutil "github.com/Project-HAMi/HAMi/pkg/util/flag"
	"github.com/Project-HAMi/HAMi/pkg/util/nvmlutil"
)

type options struct {
	flags         []cli.Flag
	configFile    string
	kubeletSocket string
}

const (
	autoNvidiaDriverRoot         = "auto"
	hostNvidiaDriverRoot         = "/"
	defaultVGPUCacheRoot         = "/usr/local/vgpu/containers"
	defaultVGPUCacheScanInterval = 5 * time.Second
	defaultVGPUCacheGracePeriod  = 5 * time.Minute
	vgpuCacheRootEnvName         = "HAMI_VGPU_CACHE_ROOT"
	vgpuCacheGracePeriodEnvName  = "HAMI_VGPU_CACHE_GRACE_PERIOD"
	gpuOperatorNvidiaDriverRoot  = "/run/nvidia/driver"
	toolkitContainerDriverRoot   = "/"
)

var (
	gpuOperatorDriverReadyFile = "/run/nvidia/validations/driver-ready"
	// hostContainerRoot is where the chart mounts the host root when a CDI
	// device list strategy is used with an auto-detected driver root.
	hostContainerRoot = "/host"
)

func main() {
	c := cli.NewApp()
	o := &options{}
	c.Name = "NVIDIA Device Plugin"
	c.Usage = "NVIDIA device plugin for Kubernetes"
	c.Action = func(ctx *cli.Context) error {
		flagutil.PrintCliFlags(ctx)
		return start(ctx, o)
	}
	c.Commands = []*cli.Command{
		{
			Name:  "version",
			Usage: "Show the version of NVIDIA Device Plugin",
			Action: func(c *cli.Context) error {
				fmt.Printf("%s version: %s\n", c.App.Name, info.GetVersionString())
				return nil
			},
		},
	}

	flagset := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(flagset)

	c.Before = func(ctx *cli.Context) error {
		logLevel := ctx.Int("v")
		if err := flagset.Set("v", fmt.Sprintf("%d", logLevel)); err != nil {
			return err
		}
		return nil
	}

	c.Flags = []cli.Flag{
		&cli.StringFlag{
			Name:    "mig-strategy",
			Value:   spec.MigStrategyNone,
			Usage:   "the desired strategy for exposing MIG devices on GPUs that support it:\n\t\t[none | single | mixed]",
			EnvVars: []string{"MIG_STRATEGY"},
		},
		&cli.BoolFlag{
			Name:    "fail-on-init-error",
			Value:   true,
			Usage:   "fail the plugin if an error is encountered during initialization, otherwise block indefinitely",
			EnvVars: []string{"FAIL_ON_INIT_ERROR"},
		},
		&cli.StringFlag{
			Name:    "nvidia-driver-root",
			Value:   "/",
			Usage:   "the root path for the NVIDIA driver installation (typical values are '/' or '/run/nvidia/driver')",
			EnvVars: []string{"NVIDIA_DRIVER_ROOT"},
		},
		&cli.StringFlag{
			Name:    "dev-root",
			Aliases: []string{"nvidia-dev-root"},
			Usage:   "the root path for the NVIDIA device nodes on the host (typical values are '/' or '/run/nvidia/driver')",
			EnvVars: []string{"NVIDIA_DEV_ROOT"},
		},
		&cli.BoolFlag{
			Name:    "pass-device-specs",
			Value:   false,
			Usage:   "pass the list of DeviceSpecs to the kubelet on Allocate()",
			EnvVars: []string{"PASS_DEVICE_SPECS"},
		},
		&cli.StringSliceFlag{
			Name:    "device-list-strategy",
			Value:   cli.NewStringSlice(string(spec.DeviceListStrategyEnvVar)),
			Usage:   "the desired strategy for passing the device list to the underlying runtime:\n\t\t[envvar | volume-mounts | cdi-annotations]",
			EnvVars: []string{"DEVICE_LIST_STRATEGY"},
		},
		&cli.StringFlag{
			Name:    "device-id-strategy",
			Value:   spec.DeviceIDStrategyUUID,
			Usage:   "the desired strategy for passing device IDs to the underlying runtime:\n\t\t[uuid | index]",
			EnvVars: []string{"DEVICE_ID_STRATEGY"},
		},
		&cli.BoolFlag{
			Name:    "gdrcopy-enabled",
			Usage:   "ensure that containers that request NVIDIA GPU resources are started with GDRCopy support",
			EnvVars: []string{"GDRCOPY_ENABLED"},
		},
		&cli.BoolFlag{
			Name:    "gds-enabled",
			Usage:   "ensure that containers are started with NVIDIA_GDS=enabled",
			EnvVars: []string{"GDS_ENABLED"},
		},
		&cli.BoolFlag{
			Name:    "mofed-enabled",
			Usage:   "ensure that containers are started with NVIDIA_MOFED=enabled",
			EnvVars: []string{"MOFED_ENABLED"},
		},
		&cli.StringFlag{
			Name:        "kubelet-socket",
			Value:       kubeletdevicepluginv1beta1.KubeletSocket,
			Usage:       "specify the socket for communicating with the kubelet; if this is empty, no connection with the kubelet is attempted",
			Destination: &o.kubeletSocket,
			EnvVars:     []string{"KUBELET_SOCKET"},
		},
		&cli.StringFlag{
			Name:        "config-file",
			Usage:       "the path to a config file as an alternative to command line options or environment variables",
			Destination: &o.configFile,
			EnvVars:     []string{"CONFIG_FILE"},
		},
		&cli.StringFlag{
			Name:    "cdi-annotation-prefix",
			Value:   spec.DefaultCDIAnnotationPrefix,
			Usage:   "the prefix to use for CDI container annotation keys",
			EnvVars: []string{"CDI_ANNOTATION_PREFIX"},
		},
		&cli.StringFlag{
			Name:    "nvidia-cdi-hook-path",
			Aliases: []string{"nvidia-ctk-path"},
			Value:   spec.DefaultNvidiaCTKPath,
			Usage:   "the path to use for NVIDIA CDI hooks in the generated CDI specification",
			EnvVars: []string{"NVIDIA_CDI_HOOK_PATH", "NVIDIA_CTK_PATH"},
		},
		&cli.StringFlag{
			Name:    "driver-root-ctr-path",
			Aliases: []string{"container-driver-root"},
			Value:   spec.DefaultContainerDriverRoot,
			Usage:   "the path where the NVIDIA driver root is mounted in the container; used for generating CDI specifications",
			EnvVars: []string{"DRIVER_ROOT_CTR_PATH", "CONTAINER_DRIVER_ROOT"},
		},
		&cli.StringFlag{
			Name:    "device-discovery-strategy",
			Value:   "auto",
			Usage:   "the strategy to use to discover devices: 'auto', 'nvml', or 'tegra'",
			EnvVars: []string{"DEVICE_DISCOVERY_STRATEGY"},
		},
		&cli.IntSliceFlag{
			Name:    "imex-channel-ids",
			Usage:   "A list of IMEX channels to inject.",
			EnvVars: []string{"IMEX_CHANNEL_IDS"},
		},
		&cli.BoolFlag{
			Name:    "imex-required",
			Usage:   "The specified IMEX channels are required",
			EnvVars: []string{"IMEX_REQUIRED"},
		},
		&cli.IntFlag{
			Name:  "v",
			Usage: "number for the log level verbosity",
			Value: 0,
		},
	}
	c.Flags = append(c.Flags, addFlags()...)
	o.flags = c.Flags
	err := c.Run(os.Args)
	if err != nil {
		klog.Error(err)
		os.Exit(1)
	}
}

func validateFlags(infolib nvinfo.Interface, config *spec.Config) error {
	deviceListStrategies, err := spec.NewDeviceListStrategies(*config.Flags.Plugin.DeviceListStrategy)
	if err != nil {
		return fmt.Errorf("invalid --device-list-strategy option: %v", err)
	}

	hasNvml, _ := infolib.HasNvml()
	if deviceListStrategies.AnyCDIEnabled() && !hasNvml {
		return fmt.Errorf("CDI --device-list-strategy options are only supported on NVML-based systems")
	}

	if *config.Flags.Plugin.DeviceIDStrategy != spec.DeviceIDStrategyUUID && *config.Flags.Plugin.DeviceIDStrategy != spec.DeviceIDStrategyIndex {
		return fmt.Errorf("invalid --device-id-strategy option: %v", *config.Flags.Plugin.DeviceIDStrategy)
	}

	if config.Sharing.SharingStrategy() == spec.SharingStrategyMPS {
		if *config.Flags.MigStrategy == spec.MigStrategyMixed {
			return fmt.Errorf("using --mig-strategy=mixed is not supported with MPS")
		}
		if config.Flags.MpsRoot == nil || *config.Flags.MpsRoot == "" {
			return fmt.Errorf("using MPS requires --mps-root to be specified")
		}
	}

	switch *config.Flags.DeviceDiscoveryStrategy {
	case "auto":
	case "nvml":
	case "tegra":
	default:
		return fmt.Errorf("invalid --device-discovery-strategy option %v", *config.Flags.DeviceDiscoveryStrategy)
	}

	switch *config.Flags.MigStrategy {
	case spec.MigStrategyNone:
	case spec.MigStrategySingle:
	case spec.MigStrategyMixed:
	default:
		return fmt.Errorf("unknown MIG strategy: %v", *config.Flags.MigStrategy)
	}

	if err := spec.AssertChannelIDsValid(config.Imex.ChannelIDs); err != nil {
		return fmt.Errorf("invalid IMEX channel IDs: %w", err)
	}

	return nil
}

func loadConfig(c *cli.Context, flags []cli.Flag) (*spec.Config, error) {
	config, err := spec.NewConfig(c, flags)
	if err != nil {
		return nil, fmt.Errorf("unable to finalize config: %v", err)
	}
	config.Flags.GFD = nil
	return config, nil
}

// start owns the process lifecycle, including Pod synchronization, cache GC, and plugin
// restarts.
func start(c *cli.Context, o *options) (resultErr error) {
	util.NodeName = os.Getenv(util.NodeNameEnvName)
	client.InitGlobalClient()
	processCtx, cancelProcess := context.WithCancel(c.Context)
	defer cancelProcess()

	shutdownTracing, err := tracing.Setup(processCtx, "hami-device-plugin")
	if err != nil {
		klog.ErrorS(err, "Failed to set up tracing, running without it")
		shutdownTracing = func(context.Context) error { return nil }
	}
	defer func() {
		// Use a separate timeout to flush the remaining spans without
		// blocking shutdown if the Collector is unreachable.
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flush); err != nil {
			klog.ErrorS(err, "Failed to shut down tracing")
		}
	}()

	nodePods, err := nodepodinformer.New(client.GetClient(), util.NodeName)
	if err != nil {
		return fmt.Errorf("create device-plugin node Pod informer: %w", err)
	}
	listLiveNodePods := func() ([]*corev1.Pod, error) { return nodePods.ListFresh(processCtx) }
	cacheConfig := resolveVGPUCacheConfig()
	cacheConfig.OnAbandoned = startVGPUCacheEvents(processCtx, client.GetClient(), util.NodeName)
	cacheManager, err := vgpucache.New(cacheConfig, nodePods.List, listLiveNodePods)
	if err != nil {
		return fmt.Errorf("create vGPU cache manager: %w", err)
	}
	nodePods.Start(processCtx)
	go cacheManager.Run(processCtx)

	kubeletSocketDir := filepath.Dir(o.kubeletSocket)
	klog.Infof("Starting FS watcher for %v", kubeletSocketDir)
	watcher, err := watch.Files(kubeletSocketDir)
	if err != nil {
		return fmt.Errorf("failed to create FS watcher for %s: %v", kubeletdevicepluginv1beta1.DevicePluginPath, err)
	}
	defer watcher.Close()

	hostPIDBroker, err := startHostPIDBroker()
	if err != nil {
		return fmt.Errorf("failed to start host PID broker: %w", err)
	}
	var hostPIDBrokerDone <-chan struct{}
	hostPIDBrokerFailureReported := false
	if hostPIDBroker != nil {
		hostPIDBrokerDone = hostPIDBroker.done
		defer func() {
			stopErr := hostPIDBroker.stop()
			if !hostPIDBrokerFailureReported {
				stopErr = errors.Join(stopErr, hostPIDBroker.serveErr)
			}
			resultErr = errors.Join(resultErr, stopErr)
		}()
	}

	/*Loading config files*/
	klog.Infof("Start working on node %s", util.NodeName)
	klog.Info("Starting OS watcher.")
	sigs := watch.Signals(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	var started bool
	var restartTimeout <-chan time.Time
	var plugins []plugin.Interface
restart:
	// If we are restarting, stop plugins from previous run.
	if started {
		err := stopPlugins(plugins)
		if err != nil {
			return fmt.Errorf("error stopping plugins from previous run: %v", err)
		}
	}

	klog.Info("Starting Plugins.")
	plugins, restartPlugins, err := startPlugins(processCtx, c, o, hostPIDBroker, nodePods.List, listLiveNodePods, nodePods.WaitForSync, cacheManager.Prepare)
	if err != nil {
		return fmt.Errorf("error starting plugins: %v", err)
	}
	started = true

	if restartPlugins {
		klog.Info("Failed to start one or more plugins. Retrying in 30s...")
		restartTimeout = time.After(30 * time.Second)
	}

	// Start an infinite loop, waiting for several indicators to either log
	// some messages, trigger a restart of the plugins, or exit the program.
	for {
		select {
		case <-hostPIDBrokerDone:
			hostPIDBrokerFailureReported = true
			resultErr = hostPIDBroker.failure()
			goto exit

		// If the restart timeout has expired, then restart the plugins
		case <-restartTimeout:
			goto restart

			// Detect a kubelet restart by watching for a newly created
			// 'kubeletdevicepluginv1beta1.KubeletSocket' file. When this occurs, restart this loop,
			// restarting all of the plugins in the process.
		case event := <-watcher.Events:
			if o.kubeletSocket != "" && event.Name == o.kubeletSocket && event.Op&fsnotify.Create == fsnotify.Create {
				klog.Infof("inotify: %s created, restarting.", o.kubeletSocket)
				goto restart
			}

		// Watch for any other fs errors and log them.
		case err := <-watcher.Errors:
			klog.Errorf("inotify: %s", err)

		// Watch for any signals from the OS. On SIGHUP, restart this loop,
		// restarting all of the plugins in the process. On all other
		// signals, exit the loop and exit the program.
		case s := <-sigs:
			switch s {
			case syscall.SIGHUP:
				klog.Info("Received SIGHUP, restarting.")
				goto restart
			default:
				klog.Infof("Received signal \"%v\", shutting down.", s)
				goto exit
			}
		}
	}
exit:
	if err := stopPlugins(plugins); err != nil {
		resultErr = errors.Join(resultErr,
			fmt.Errorf("error stopping plugins: %v", err))
	}
	return resultErr
}

// resolveVGPUCacheConfig resolves the shared cache root and GC grace period from the deployment
// environment.
func resolveVGPUCacheConfig() vgpucache.Config {
	root := os.Getenv(vgpuCacheRootEnvName)
	if root == "" {
		hookPath := os.Getenv("HOOK_PATH")
		if hookPath == "" {
			root = defaultVGPUCacheRoot
		} else {
			root = filepath.Join(hookPath, "vgpu", "containers")
		}
	}

	gracePeriod := defaultVGPUCacheGracePeriod
	if raw := os.Getenv(vgpuCacheGracePeriodEnvName); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			klog.Warningf("Invalid %s value %q, using default %v", vgpuCacheGracePeriodEnvName, raw, gracePeriod)
		} else {
			gracePeriod = parsed
		}
	}
	return vgpucache.Config{
		Root:         root,
		ScanInterval: defaultVGPUCacheScanInterval,
		GracePeriod:  gracePeriod,
	}
}

// startPlugins builds and starts plugins with process-scoped Pod and cache callbacks, reporting
// whether startup should retry.
func startPlugins(
	processCtx context.Context,
	c *cli.Context,
	o *options,
	hostPIDBroker *runningHostPIDBroker,
	listNodePods, listLiveNodePods func() ([]*corev1.Pod, error),
	waitForNodePodSync func(context.Context) error,
	prepareVGPUCache func(string, string) (string, error),
) ([]plugin.Interface, bool, error) {
	// Load the configuration file
	klog.Info("Loading configuration.")
	config, err := loadConfig(c, o.flags)
	if err != nil {
		return nil, false, fmt.Errorf("unable to load config: %v", err)
	}
	if err := resolveNvidiaDriverRoot(config); err != nil {
		return nil, false, fmt.Errorf("unable to resolve NVIDIA driver root: %v", err)
	}
	disableResourceRenamingInConfig(config)

	/*Loading config files*/
	//fmt.Println("NodeName=", config.NodeName)
	devConfig, err := generateDeviceConfigFromNvidia(config, c, o.flags)
	if err != nil {
		klog.Errorf("failed to load config file %s", err.Error())
		return nil, false, err
	}

	driverRoot := root(*config.Flags.Plugin.ContainerDriverRoot)
	// We construct an NVML library specifying the path to libnvidia-ml.so.1
	// explicitly so that we don't have to rely on the library path.
	nvmllib := nvml.New(
		nvml.WithLibraryPath(driverRoot.tryResolveLibrary("libnvidia-ml.so.1")),
	)
	devicelib := newDeviceLibrary(nvmllib)
	infolib := nvinfo.New(
		nvinfo.WithNvmlLib(nvmllib),
		nvinfo.WithDeviceLib(devicelib),
	)

	err = validateFlags(infolib, config)
	if err != nil {
		return nil, false, fmt.Errorf("unable to validate flags: %v", err)
	}

	// Update the configuration file with default resources.
	klog.Info("Updating config with default resource matching patterns.")
	err = rm.AddDefaultResourcesToConfig(infolib, nvmllib, devicelib, &devConfig)
	if err != nil {
		return nil, false, fmt.Errorf("unable to add default resources to config: %v", err)
	}

	// Print the config to the output.
	configJSON, err := json.MarshalIndent(devConfig, "", "  ")
	if err != nil {
		return nil, false, fmt.Errorf("failed to marshal config to JSON: %v", err)
	}
	klog.Infof("\nRunning with config:\n%v", string(configJSON))

	// Get the set of plugins.
	klog.Info("Retrieving plugins.")
	plugins, err := GetPlugins(processCtx, infolib, nvmllib, devicelib, &devConfig, listNodePods, listLiveNodePods, waitForNodePodSync, prepareVGPUCache)
	if err != nil {
		return nil, false, fmt.Errorf("error getting plugins: %v", err)
	}

	started, restartPlugins, err := startPluginServers(plugins,
		o.kubeletSocket, hostPIDBroker)
	if err != nil {
		return nil, false, err
	}
	if restartPlugins {
		return plugins, true, nil
	}

	if started == 0 {
		klog.Info("No devices found. Waiting indefinitely.")
	}

	return plugins, false, nil
}

// resolveNvidiaDriverRoot resolves the special "auto" driver root from the
// contract written by the GPU Operator validator. If the contract does not
// exist, no GPU Operator installation is assumed and host driver roots are
// used. An explicitly configured NVIDIA_DEV_ROOT is always preserved.
func resolveNvidiaDriverRoot(config *spec.Config) error {
	if config.Flags.NvidiaDriverRoot == nil || *config.Flags.NvidiaDriverRoot != autoNvidiaDriverRoot {
		return nil
	}

	driverRoot, devRoot, err := readGPUOperatorDriverRoots(gpuOperatorDriverReadyFile)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		driverRoot = hostNvidiaDriverRoot
		devRoot = hostNvidiaDriverRoot
		klog.InfoS("GPU Operator driver-ready contract not found; using host NVIDIA driver roots",
			"path", gpuOperatorDriverReadyFile,
			"driverRoot", driverRoot,
			"devRoot", devRoot)
	} else {
		klog.InfoS("Automatically resolved NVIDIA driver roots from GPU Operator",
			"path", gpuOperatorDriverReadyFile,
			"driverRoot", driverRoot,
			"devRoot", devRoot)
	}

	containerDriverRoot, err := autoContainerDriverRoot(config, driverRoot)
	if err != nil {
		return err
	}

	// Assign distinct pointers because the NVIDIA configuration loader makes
	// NvidiaDevRoot point to NvidiaDriverRoot when no dev root is specified.
	config.Flags.NvidiaDriverRoot = &driverRoot
	config.Flags.Plugin.ContainerDriverRoot = &containerDriverRoot
	if config.Flags.NvidiaDevRoot != nil && *config.Flags.NvidiaDevRoot == autoNvidiaDriverRoot {
		config.Flags.NvidiaDevRoot = &devRoot
	}
	klog.InfoS("Selected container NVIDIA driver root", "containerDriverRoot", containerDriverRoot)
	return nil
}

// autoContainerDriverRoot returns where the plugin reads the NVIDIA driver
// inside its own container. Host-side roots only describe what is returned to
// the runtime, so they do not require the host filesystem to be mounted:
// NVML initialization and GPU discovery use the driver injected into this
// container by the NVIDIA Container Toolkit. Only CDI spec generation needs to
// walk the host driver layout, because library paths inside the container may
// not match the host (for example /usr/lib64 versus /usr/lib/x86_64-linux-gnu).
func autoContainerDriverRoot(config *spec.Config, driverRoot string) (string, error) {
	cdiEnabled, err := anyCDIEnabled(config)
	if err != nil {
		return "", err
	}
	if !cdiEnabled {
		return toolkitContainerDriverRoot, nil
	}

	var containerDriverRoot string
	cleaned := filepath.Clean(driverRoot)
	switch cleaned {
	case hostNvidiaDriverRoot:
		containerDriverRoot = hostContainerRoot
	case gpuOperatorNvidiaDriverRoot:
		// GPU Operator's driver root is under the host root, so reuse the
		// single host-root mount and append the host path as a suffix.
		containerDriverRoot = filepath.Join(hostContainerRoot, strings.TrimPrefix(cleaned, "/"))
	default:
		return "", fmt.Errorf("unsupported auto-detected NVIDIA driver root %q", driverRoot)
	}
	if _, err := os.Stat(hostContainerRoot); err != nil {
		return "", fmt.Errorf("CDI device list strategies with an auto-detected NVIDIA driver root require the host root to be mounted at %s: %w", hostContainerRoot, err)
	}
	return containerDriverRoot, nil
}

func anyCDIEnabled(config *spec.Config) (bool, error) {
	if config.Flags.Plugin == nil || config.Flags.Plugin.DeviceListStrategy == nil {
		return false, nil
	}
	strategies, err := spec.NewDeviceListStrategies(*config.Flags.Plugin.DeviceListStrategy)
	if err != nil {
		return false, fmt.Errorf("invalid device list strategy: %w", err)
	}
	return strategies.AnyCDIEnabled(), nil
}

func readGPUOperatorDriverRoots(path string) (string, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}

	values := make(map[string]string)
	for lineNumber, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || value == "" {
			return "", "", fmt.Errorf("invalid GPU Operator driver-ready entry at line %d", lineNumber+1)
		}
		values[key] = value
	}

	driverRoot, ok := values["NVIDIA_DRIVER_ROOT"]
	if !ok {
		return "", "", fmt.Errorf("GPU Operator driver-ready contract is missing NVIDIA_DRIVER_ROOT")
	}
	devRoot, ok := values["NVIDIA_DEV_ROOT"]
	if !ok {
		return "", "", fmt.Errorf("GPU Operator driver-ready contract is missing NVIDIA_DEV_ROOT")
	}
	if !filepath.IsAbs(driverRoot) || !filepath.IsAbs(devRoot) {
		return "", "", fmt.Errorf("GPU Operator driver roots must be absolute: driverRoot=%q devRoot=%q", driverRoot, devRoot)
	}

	return filepath.Clean(driverRoot), filepath.Clean(devRoot), nil
}

func startPluginServers(plugins []plugin.Interface, kubeletSocket string,
	hostPIDBroker *runningHostPIDBroker) (int, bool, error) {
	started := 0
	startedPlugins := make([]plugin.Interface, 0, len(plugins))
	for _, p := range plugins {
		// Just continue if there are no devices to serve for plugin p.
		if len(p.Devices()) == 0 {
			continue
		}

		if err := hostPIDBroker.failure(); err != nil {
			return started, false,
				errors.Join(err, stopPlugins(startedPlugins))
		}

		// Start the gRPC server for plugin p and connect it with the kubelet.
		if err := p.Start(kubeletSocket); err != nil {
			klog.Errorf("Failed to start plugin: %v", err)
			return started, true, nil
		}
		startedPlugins = append(startedPlugins, p)
		if err := hostPIDBroker.failure(); err != nil {
			return started, false,
				errors.Join(err, stopPlugins(startedPlugins))
		}
		started++
	}
	return started, false, nil
}

func stopPlugins(plugins []plugin.Interface) error {
	klog.Info("Stopping plugins.")
	errs := []error{}
	for _, p := range plugins {
		err := p.Stop()
		errs = append(errs, err)
	}
	return errorsutil.NewAggregate(errs)
}

// disableResourceRenamingInConfig temporarily disable the resource renaming feature of the plugin.
// We plan to reeenable this feature in a future release.
func disableResourceRenamingInConfig(config *spec.Config) {
	// Disable resource renaming through config.Resource
	if len(config.Resources.GPUs) > 0 || len(config.Resources.MIGs) > 0 {
		klog.Infof("Customizing the 'resources' field is not yet supported in the config. Ignoring...")
	}
	config.Resources.GPUs = nil
	config.Resources.MIGs = nil

	// Disable renaming / device selection in Sharing.TimeSlicing.Resources
	renameByDefault := config.Sharing.TimeSlicing.RenameByDefault
	setsNonDefaultRename := false
	setsDevices := false
	for i, r := range config.Sharing.TimeSlicing.Resources {
		if !renameByDefault && r.Rename != "" {
			setsNonDefaultRename = true
			config.Sharing.TimeSlicing.Resources[i].Rename = ""
		}
		if renameByDefault && r.Rename != r.Name.DefaultSharedRename() {
			setsNonDefaultRename = true
			config.Sharing.TimeSlicing.Resources[i].Rename = r.Name.DefaultSharedRename()
		}
		if !r.Devices.All {
			setsDevices = true
			config.Sharing.TimeSlicing.Resources[i].Devices.All = true
			config.Sharing.TimeSlicing.Resources[i].Devices.Count = 0
			config.Sharing.TimeSlicing.Resources[i].Devices.List = nil
		}
	}
	if setsNonDefaultRename {
		klog.Warning("Setting the 'rename' field in sharing.timeSlicing.resources is not yet supported in the config. Ignoring...")
	}
	if setsDevices {
		klog.Warning("Customizing the 'devices' field in sharing.timeSlicing.resources is not yet supported in the config. Ignoring...")
	}
}

// startVGPUCacheEvents queues one warning per abandoned directory. A bounded
// worker issues no LISTs, limits reports to one per five seconds, and does not
// retry failed notifications: the cleanup decision and Error log remain valid.
func startVGPUCacheEvents(ctx context.Context, kubeClient kubernetes.Interface, nodeName string) func(string, int, error) {
	messages := make(chan string, 16)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-messages:
				if ctx.Err() != nil {
					return
				}
				reportCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				node, err := kubeClient.CoreV1().Nodes().Get(reportCtx, nodeName, metav1.GetOptions{})
				if err == nil {
					now := metav1.Now()
					_, err = kubeClient.CoreV1().Events(corev1.NamespaceDefault).Create(reportCtx, &corev1.Event{
						ObjectMeta:     metav1.ObjectMeta{GenerateName: "vgpu-cache-cleanup-", Namespace: corev1.NamespaceDefault},
						InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID},
						Type:           corev1.EventTypeWarning, Reason: "VGPUCacheCleanupAbandoned", Message: message,
						Source:         corev1.EventSource{Component: "hami-device-plugin", Host: nodeName},
						FirstTimestamp: now, LastTimestamp: now, Count: 1,
					}, metav1.CreateOptions{})
				}
				cancel()
				if err != nil {
					klog.ErrorS(err, "Failed to report abandoned vGPU cache cleanup", "node", nodeName, "message", message)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		}
	}()
	return func(path string, attempts int, err error) {
		message := fmt.Sprintf("Stopped cleaning %s after %d deletion failures: %v. Remove it manually or restart the device plugin after fixing the cause.", path, attempts, err)
		select {
		case <-ctx.Done():
		case messages <- message:
		default:
			klog.ErrorS(nil, "vGPU cache warning queue is full; notification dropped", "message", message)
		}
	}
}

// newDeviceLibrary applies the same availability checks to every startup user.
func newDeviceLibrary(lib nvml.Interface, opts ...device.Option) device.Interface {
	return nvmlutil.AvailableDevices{Interface: device.New(lib, opts...), NVML: lib, CheckMIGMode: true, DeviceOptions: opts}
}
