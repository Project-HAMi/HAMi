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
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/spf13/cobra"
	klog "k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/config"
	"github.com/Project-HAMi/HAMi/pkg/scheduler/routes"
	"github.com/Project-HAMi/HAMi/pkg/tracing"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/flag"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
	"github.com/Project-HAMi/HAMi/pkg/version"
)

//var version string

var (
	sher                 *scheduler.Scheduler
	tlsKeyFile           string
	tlsCertFile          string
	enableProfiling      bool
	profilingBindAddress string
	legacyMetrics        bool
	initGlobalClient     = client.InitGlobalClient
	initDevices          = config.InitDevices
	listenTCP            = net.Listen
	rootCmd              = &cobra.Command{
		Use:   "scheduler",
		Short: "kubernetes vgpu scheduler",
		// main prints the error with klog.Fatal, so cobra does not print it
		// too. This also covers the subcommands, like validate.
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// The command line parsed, so a startup error is not about the
			// flags. Print it without the usage text.
			cmd.SilenceUsage = true
			flag.PrintPFlags(cmd.Flags())
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return start(ctx)
		},
	}
)

func init() {
	rootCmd.Flags().SortFlags = false
	rootCmd.PersistentFlags().SortFlags = false

	rootCmd.Flags().StringVar(&config.HTTPBind, "http_bind", "127.0.0.1:8080", "http server bind address, serving /webhook, /refit and the probes")
	rootCmd.Flags().StringVar(&config.ExtenderBind, "extender-bind", "127.0.0.1:9444", "bind address for the scheduler extender's /filter and /bind, called by the kube-scheduler container in this pod. Point it at a routable address only when kube-scheduler runs outside this pod.")
	rootCmd.Flags().StringVar(&tlsCertFile, "cert_file", "", "tls cert file")
	rootCmd.Flags().StringVar(&tlsKeyFile, "key_file", "", "tls key file")
	rootCmd.Flags().StringVar(&config.SchedulerName, "scheduler-name", "", "the name to be added to pod.spec.schedulerName if not empty")
	rootCmd.Flags().StringVar(&config.NodeSchedulerPolicy, "node-scheduler-policy", util.NodeSchedulerPolicyBinpack.String(), "node scheduler policy")
	rootCmd.Flags().StringVar(&device.GPUSchedulerPolicy, "gpu-scheduler-policy", util.GPUSchedulerPolicySpread.String(), "GPU scheduler policy")
	rootCmd.Flags().Float32Var(&config.NodeAffinityScoreWeight, "node-affinity-score-weight", 0.0, "Bonus added to the node score for nodes matching the pod's preferred nodeAffinity, scaled by the matched weight ratio (0 disables). HAMi still returns a single node from Filter, so other kube-scheduler score plugins remain ignored.")
	rootCmd.Flags().Float32Var(&config.TaintTolerationScoreWeight, "taint-toleration-score-weight", 0.0, "Penalty applied to the node score for PreferNoSchedule taints the pod does not tolerate, scaled by the node's untolerated taint count over the highest count among candidate nodes (0 disables). HAMi still returns a single node from Filter, so other kube-scheduler score plugins remain ignored.")
	rootCmd.Flags().StringVar(&config.MetricsBindAddress, "metrics-bind-address", ":9395", "The TCP address that the scheduler should bind to for serving prometheus metrics(e.g. 127.0.0.1:9395, :9395)")
	rootCmd.Flags().StringToStringVar(&config.NodeLabelSelector, "node-label-selector", nil, "key=value pairs separated by commas")
	rootCmd.Flags().StringVar(&config.TopologyTierLabels, "topology-tier-labels", "", "comma-separated node label keys describing the interconnect hierarchy, from the smallest domain to the largest, e.g. 'hami.io/rackid,hami.io/superpodid'. Use key=N to pin an explicit tier level. Only node labels are accepted. Empty disables the topology model.")
	rootCmd.Flags().StringVar(&config.TopologyMode, "topology-mode", util.TopologyModeSoft, "default mode for Pods that opt into topology-aware scheduling without naming one: 'hard' rejects nodes outside the allowed tier, 'soft' only ranks closer nodes higher")
	rootCmd.Flags().Float32Var(&config.TopologyScoreWeight, "topology-score-weight", config.DefaultTopologyScoreWeight, "weight of the locality bonus the topology scorer adds to a node's score (0 disables)")

	rootCmd.Flags().Float32Var(&config.QPS, "kube-qps", client.DefaultQPS, "QPS to use while talking with kube-apiserver.")
	rootCmd.Flags().IntVar(&config.Burst, "kube-burst", client.DefaultBurst, "Burst to use while talking with kube-apiserver.")
	rootCmd.Flags().IntVar(&config.Timeout, "kube-timeout", client.DefaultTimeout, "Timeout to use while talking with kube-apiserver.")
	rootCmd.Flags().BoolVar(&enableProfiling, "profiling", false, "Enable pprof profiling via HTTP server")
	rootCmd.Flags().StringVar(&profilingBindAddress, "profiling-bind-address", "127.0.0.1:6060", "Bind address for the dedicated pprof HTTP server when profiling is enabled")
	rootCmd.Flags().DurationVar(&config.NodeLockTimeout, "node-lock-timeout", nodelock.NodeLockTimeout, "timeout for node locks, a positive duration; defaults to HAMI_NODELOCK_EXPIRE, or 5m")
	rootCmd.Flags().DurationVar(&config.NodeLockRetryTimeout, "node-lock-retry-timeout", 28*time.Second, "timeout for retrying LockNode when contended by another PodGroup member (0 disables retry). Align the Extender's httpTimeout in KubeSchedulerConfiguration with this value.")
	rootCmd.Flags().BoolVar(&config.ForceOverwriteDefaultScheduler, "force-overwrite-default-scheduler", true, "Overwrite schedulerName in Pod Spec when set to the const DefaultSchedulerName in https://k8s.io/api/core/v1 package")
	rootCmd.Flags().StringVar(&config.DevicePluginNamespace, "device-plugin-namespace", "", "namespace of the device-plugin ServiceAccount allowed to call the /refit endpoint")
	rootCmd.Flags().StringVar(&config.DevicePluginServiceAccount, "device-plugin-service-account", "", "name of the device-plugin ServiceAccount allowed to call the /refit endpoint")

	rootCmd.Flags().BoolVar(&config.LeaderElect, "leader-elect", false, "The pod of hami-scheduler enable leader select")
	rootCmd.Flags().StringVar(&config.LeaderElectResourceName, "leader-elect-resource-name", "", "The name of resource object that is used for leader election")
	rootCmd.Flags().StringVar(&config.LeaderElectResourceNamespace, "leader-elect-resource-namespace", "", "The namespace of resource object that is used for leader election")
	rootCmd.Flags().BoolVar(&config.GPUReservations, "gpu-reservations", false, "Hold back the GPU shares of GPUReservation objects. Needs their CRD.")
	rootCmd.Flags().BoolVar(&legacyMetrics, "legacy-metrics", false, "Emit legacy metric names alongside new ones for backward compatibility")

	rootCmd.PersistentFlags().AddGoFlagSet(config.GlobalFlagSet())
	rootCmd.Flags().AddGoFlagSet(util.InitKlogFlags())
	rootCmd.AddCommand(version.VersionCmd)
	rootCmd.AddCommand(newValidateCommand())
}

// profilingMux keeps diagnostic handlers off the cluster and extender routers.
func profilingMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	return mux
}

func listenProfiling(enabled bool, address string) (net.Listener, error) {
	if !enabled {
		return nil, nil
	}
	warnProfilingAddress(address)
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on the profiling address %s: %w", address, err)
	}
	return listener, nil
}

// startProfilingServer returns the listener for the caller to close.
// Serving errors use the same channel as the scheduler's other HTTP servers.
func startProfilingServer(ctx context.Context, wg *sync.WaitGroup, enabled bool, address string, errCh chan<- error) (net.Listener, error) {
	listener, err := listenProfiling(enabled, address)
	if err != nil {
		return nil, err
	}
	if listener == nil {
		return nil, nil
	}
	klog.Infof("Profiling enabled, visit http://%s/debug/pprof/ to view profiles", listener.Addr())
	wg.Go(func() {
		if err := serve(ctx, listener, profilingMux(), nil); err != nil {
			errCh <- fmt.Errorf("profiling server error: %w", err)
		}
	})
	return listener, nil
}

// start initializes the scheduler, claims its HTTP listeners synchronously,
// and blocks until ctx is canceled or a supervised server reports an error,
// then shuts every server down. All acquired listeners and scheduler
// resources are released before it returns.
func start(ctx context.Context) error {
	if err := validateSchedulerOptions(); err != nil {
		return err
	}

	// Initialize node lock timeout from config
	nodelock.NodeLockTimeout = config.NodeLockTimeout
	klog.InfoS("Set node lock timeout", "timeout", nodelock.NodeLockTimeout)
	initGlobalClient(
		client.WithBurst(config.Burst),
		client.WithQPS(config.QPS),
		client.WithTimeout(config.Timeout),
	)

	initDevices()

	var err error
	config.HostName, err = os.Hostname()
	if err != nil {
		return fmt.Errorf("unable to get hostname: %v", err)
	}
	if config.HostName == "" {
		return fmt.Errorf("empty hostname returned")
	}

	shutdownTracing, err := tracing.Setup(ctx, "hami-scheduler")
	if err != nil {
		klog.ErrorS(err, "Failed to set up tracing, running without it")
		shutdownTracing = func(context.Context) error { return nil }
	}
	defer func() {
		// ctx is canceled by now, so the last spans get their own deadline.
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracing(flush); err != nil {
			klog.ErrorS(err, "Failed to shut down tracing")
		}
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sher = scheduler.NewScheduler()
	// Start waits for the informer caches on the scheduler's stop channel, not
	// on ctx, so stop the scheduler as soon as ctx is canceled.
	go func(s *scheduler.Scheduler) {
		<-ctx.Done()
		s.Stop()
	}(sher)
	go sher.RegisterFromNodeAnnotations()
	go sher.WatchAllocateTimeouts()
	err = sher.Start()
	if err != nil {
		return err
	}
	defer sher.Stop()
	if ctx.Err() != nil {
		return nil
	}

	router := clusterRouter(sher)

	warnExtenderAddress(config.ExtenderBind)

	var tlsCfg *tls.Config
	if len(tlsCertFile) > 0 && len(tlsKeyFile) > 0 {
		certWatcher, err := certwatcher.New(tlsCertFile, tlsKeyFile)
		if err != nil {
			return fmt.Errorf("failed to create cert watcher: %w", err)
		}
		tlsCfg = &tls.Config{
			GetCertificate: certWatcher.GetCertificate,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			if err := certWatcher.Start(ctx); err != nil && err != context.Canceled {
				klog.ErrorS(err, "cert watcher error")
			}
		}()
	}

	// Claim each server's port synchronously during startup, so a port already
	// in use fails startup instead of surfacing from inside a goroutine once the
	// scheduler looks healthy.
	extenderListener, err := listenTCP("tcp", config.ExtenderBind)
	if err != nil {
		return fmt.Errorf("failed to listen on the extender address %s: %w", config.ExtenderBind, err)
	}
	defer extenderListener.Close()
	clusterListener, err := listenTCP("tcp", config.HTTPBind)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", config.HTTPBind, err)
	}
	defer clusterListener.Close()
	errCh := make(chan error, 4)
	var wg sync.WaitGroup
	metricsListener, err := startMetricsServer(ctx, &wg, config.MetricsBindAddress, sher, legacyMetrics, errCh)
	if err != nil {
		return err
	}
	defer metricsListener.Close()
	profilingListener, err := startProfilingServer(ctx, &wg, enableProfiling, profilingBindAddress, errCh)
	if err != nil {
		// The metrics server is already running; stop it before returning.
		cancel()
		wg.Wait()
		return err
	}
	if profilingListener != nil {
		defer profilingListener.Close()
	}

	// Supervise metrics and profiling alongside the scheduler listeners so server failures
	// are returned to the caller instead of leaving a partially working process.
	wg.Go(func() {
		if err := serve(ctx, extenderListener, extenderRouter(sher), tlsCfg); err != nil {
			errCh <- fmt.Errorf("extender server error: %w", err)
		}
	})
	wg.Go(func() {
		if err := serve(ctx, clusterListener, router, tlsCfg); err != nil {
			errCh <- fmt.Errorf("server error: %w", err)
		}
	})
	// A signal is a normal shutdown, an error is not: return it so main exits
	// non-zero and the container reports the failure instead of Completed.
	var runErr error
	select {
	case <-ctx.Done():
		klog.InfoS("Received termination signal, shutting down")
	case runErr = <-errCh:
	}
	// Stop the scheduler before draining, so a Bind still retrying a node lock
	// gives up instead of taking one near the end of the drain.
	sher.Stop()
	cancel()
	wg.Wait()
	return runErr
}

// extenderRouter serves the scheduler extender verbs. kube-scheduler calls
// them over the loopback interface it shares with this container, so they are
// kept off the address the rest of the cluster reaches.
func extenderRouter(s *scheduler.Scheduler) *httprouter.Router {
	router := httprouter.New()
	router.POST("/filter", routes.PredicateRoute(s))
	router.POST("/bind", routes.Bind(s))
	router.POST("/preempt", routes.PreemptRoute(s))
	return router
}

// clusterRouter serves the endpoints whose callers live outside this pod:
// /webhook from kube-apiserver, /refit from the device-plugin, and the probes
// from kubelet.
func clusterRouter(s *scheduler.Scheduler) *httprouter.Router {
	router := httprouter.New()
	router.POST("/refit", routes.NumaRefit(s))
	router.POST("/webhook", routes.WebHookRoute())
	router.GET("/healthz", routes.HealthzRoute())
	router.GET("/readyz", routes.ReadyzRoute(s))
	return router
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler, tlsCfg *tls.Config) error {
	server := &http.Server{
		Handler:           handler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       60 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		if tlsCfg == nil {
			klog.InfoS("Starting HTTP server", "address", listener.Addr())
			serveErr <- server.Serve(listener)
			return
		}
		klog.InfoS("Starting HTTPS server", "address", listener.Addr())
		serveErr <- server.ServeTLS(listener, "", "")
	}()

	// Graceful shutdown on context cancellation
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		klog.ErrorS(err, "Server shutdown failed", "address", listener.Addr())
		return err
	}
	return nil
}

// isLoopbackAddr reports whether addr binds the loopback interface only. An
// empty host (":9444") binds every interface and is not loopback.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		klog.Fatal(err)
	}
}
