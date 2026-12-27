/*
Copyright 2026 The HAMi Authors.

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

package remotegpu

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	yamlv2 "go.yaml.in/yaml/v2"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

var testServer = ServerConfig{Image: "lupine-server:test"}

// placedPod is a client pod Filter placed on gpu-a: container a shares GPU-1
// by memory, container b takes GPU-2 whole.
func placedPod(uid string) *corev1.Pod {
	alloc := device.EncodePodSingleDevice(device.PodSingleDevice{
		{{UUID: "gpu-a/GPU-1", Type: RemoteGPUCommonWord, Usedmem: 3000}},
		{{UUID: "gpu-a/GPU-2", Type: RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
	})
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker-" + uid, Namespace: "team", UID: types.UID(uid),
			Labels: map[string]string{RemoteGPUPodLabel: "true"},
			Annotations: map[string]string{
				AllocatedAnnos:    alloc,
				LupineServerAnno:  "10.0.0.5:14834",
				ServerDevicesAnno: "GPU-1,GPU-2",
			},
		},
		Spec: corev1.PodSpec{NodeName: "cpu-1", Containers: []corev1.Container{{Name: "a"}, {Name: "b"}}},
	}
}

func serverEnv(t *testing.T, pod *corev1.Pod) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	return env
}

// The server sees only the pod's cards and listens on the pod's endpoint. A
// card shared by memory is limited to the pod's share; a whole card is not.
func TestServerPod_SeesOnlyThePodsCards(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	server, err := serverPod("hami", placedPod("uid-a"), testServer)
	assert.NilError(t, err)
	assert.Equal(t, server.Namespace, "hami")
	assert.Equal(t, server.Spec.NodeName, "gpu-a")
	assert.Assert(t, server.Spec.HostNetwork)
	assert.Equal(t, server.Labels[ServerClientLabel], "uid-a")
	assert.Equal(t, server.Labels["hami.io/webhook"], "ignore", "the webhook must not treat the server as a GPU workload")
	assert.Equal(t, server.Annotations[LupineServerAnno], "10.0.0.5:14834")
	assert.Equal(t, server.Annotations[serverClientAnno], "team/worker-uid-a")
	assert.Equal(t, *server.Spec.AutomountServiceAccountToken, false)

	ctr := server.Spec.Containers[0]
	assert.Equal(t, ctr.Image, "lupine-server:test")
	assert.Equal(t, ctr.Ports[0].HostPort, int32(14834), "kubelet then refuses a second server on the port")
	env := serverEnv(t, server)
	assert.Equal(t, env["NVIDIA_VISIBLE_DEVICES"], "GPU-1,GPU-2")
	assert.Equal(t, env["LUPINE_PORT"], "14834")
	assert.Equal(t, env["CUDA_DEVICE_ORDER"], "PCI_BUS_ID")
	assert.Equal(t, env["LD_PRELOAD"], libMountPath+"/libvgpu.so")
	assert.Equal(t, env["CUDA_DEVICE_MEMORY_LIMIT_0"], "3000m")
	_, limited := env["CUDA_DEVICE_MEMORY_LIMIT_1"]
	assert.Assert(t, !limited, "a whole card is not limited")
	_, fallback := env["CUDA_DEVICE_MEMORY_LIMIT"]
	assert.Assert(t, !fallback, "a fallback limit would cap the whole card too")
	assert.Equal(t, server.Spec.InitContainers[0].Image, "projecthami/hami:test")
}

// Containers of the pod sharing a card are held to their shares together.
func TestServerPod_AddsUpThePodsSharesOfACard(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	pod := placedPod("uid-a")
	pod.Annotations[AllocatedAnnos] = device.EncodePodSingleDevice(device.PodSingleDevice{
		{{UUID: "gpu-a/GPU-1", Type: RemoteGPUCommonWord, Usedmem: 3000}},
		{{UUID: "gpu-a/GPU-1", Type: RemoteGPUCommonWord, Usedmem: 2000}},
	})
	pod.Annotations[ServerDevicesAnno] = "GPU-1"
	server, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	assert.Equal(t, serverEnv(t, server)["CUDA_DEVICE_MEMORY_LIMIT_0"], "5000m")
}

// Whole cards, or no library to enforce a share with, need no HAMi-core.
func TestServerPod_NoLibraryWithoutAShare(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	pod := placedPod("uid-a")
	pod.Annotations[AllocatedAnnos] = device.EncodePodSingleDevice(device.PodSingleDevice{
		{{UUID: "gpu-a/GPU-2", Type: RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
	})
	pod.Annotations[ServerDevicesAnno] = "GPU-2"
	server, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	assert.Equal(t, len(server.Spec.InitContainers), 0)
	_, preload := serverEnv(t, server)["LD_PRELOAD"]
	assert.Assert(t, !preload)

	cfg := testConfig()
	cfg.LibImage = ""
	InitRemoteGPUDevice(cfg)
	t.Cleanup(func() { InitRemoteGPUDevice(testConfig()) })
	server, err = serverPod("hami", placedPod("uid-a"), testServer)
	assert.NilError(t, err)
	assert.Equal(t, len(server.Spec.InitContainers), 0)
}

// A pod placed again gets a new server, so the old one is told apart and
// removed rather than left serving the last placement.
func TestServerPod_NameFollowsThePlacement(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	pod := placedPod("uid-a")
	first, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	again, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	assert.Equal(t, first.Name, again.Name)
	pod.Annotations[LupineServerAnno] = "10.0.0.5:14835"
	moved, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	assert.Assert(t, moved.Name != first.Name)
	assert.Assert(t, len(moved.Name) <= 63, moved.Name)
}

func TestServerPod_RefusesAnIncompletePlacement(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	for name, mutate := range map[string]func(*corev1.Pod){
		"no endpoint": func(p *corev1.Pod) { delete(p.Annotations, LupineServerAnno) },
		"bad port":    func(p *corev1.Pod) { p.Annotations[LupineServerAnno] = "10.0.0.5:0" },
		"no cards":    func(p *corev1.Pod) { delete(p.Annotations, ServerDevicesAnno) },
		"no alloc":    func(p *corev1.Pod) { delete(p.Annotations, AllocatedAnnos) },
		// The card list must name the allocation's cards and nothing else:
		// the server would otherwise expose a card no share limits.
		"unallocated card": func(p *corev1.Pod) { p.Annotations[ServerDevicesAnno] = "GPU-1,GPU-2,GPU-3" },
		"missing card":     func(p *corev1.Pod) { p.Annotations[ServerDevicesAnno] = "GPU-1" },
		"repeated card":    func(p *corev1.Pod) { p.Annotations[ServerDevicesAnno] = "GPU-1,GPU-1" },
	} {
		t.Run(name, func(t *testing.T) {
			pod := placedPod("uid-a")
			mutate(pod)
			_, err := serverPod("hami", pod, testServer)
			assert.Assert(t, err != nil)
		})
	}
	// Each wrong card list is reported for what it is.
	for list, want := range map[string]string{
		"GPU-1,GPU-2,GPU-3": `card "GPU-3" in hami.io/lupine-server-devices is not allocated to the pod`,
		"GPU-1,GPU-1":       `card "GPU-1" is listed twice in hami.io/lupine-server-devices`,
		"GPU-2":             "hami.io/lupine-server-devices does not list every card allocated to the pod",
	} {
		pod := placedPod("uid-a")
		pod.Annotations[ServerDevicesAnno] = list
		_, err := serverPod("hami", pod, testServer)
		assert.Error(t, err, want)
	}
	_, err := serverPod("hami", placedPod("uid-a"), ServerConfig{})
	assert.ErrorContains(t, err, "image")
}

// The chart renders Kubernetes types by their field names.
func TestServerConfig_ReadsKubernetesFieldNames(t *testing.T) {
	var cfg RemoteGPUConfig
	err := yamlv2.UnmarshalStrict([]byte(`
server:
  image: lupine-server:test
  imagePullPolicy: Always
  imagePullSecrets: [regcred]
  runtimeClassName: nvidia
  tolerations:
  - key: gpu
    operator: Exists
    effect: NoSchedule
  securityContext:
    capabilities:
      add: [IPC_LOCK]
  resources:
    limits:
      memory: 4Gi
  env:
  - name: LD_LIBRARY_PATH
    value: /usr/local/nvidia/lib64
  livenessProbe:
    tcpSocket:
      port: lupine
    periodSeconds: 10
  readinessProbe:
    httpGet:
      path: /metrics
      port: lupine
`), &cfg)
	assert.NilError(t, err)
	assert.Equal(t, cfg.Server.Image, "lupine-server:test")
	assert.Equal(t, cfg.Server.ImagePullPolicy, corev1.PullAlways)
	assert.Equal(t, cfg.Server.Tolerations[0].Operator, corev1.TolerationOpExists)
	assert.Equal(t, cfg.Server.SecurityContext.Capabilities.Add[0], corev1.Capability("IPC_LOCK"))
	assert.Assert(t, cfg.Server.Resources.Limits.Memory().Equal(resource.MustParse("4Gi")))
	assert.DeepEqual(t, cfg.Server.Env, []corev1.EnvVar{{Name: "LD_LIBRARY_PATH", Value: "/usr/local/nvidia/lib64"}})
	assert.Equal(t, cfg.Server.LivenessProbe.TCPSocket.Port.String(), "lupine")
	assert.Equal(t, cfg.Server.LivenessProbe.PeriodSeconds, int32(10))
	assert.Equal(t, cfg.Server.ReadinessProbe.HTTPGet.Path, "/metrics")
	assert.Equal(t, cfg.Server.ReadinessProbe.HTTPGet.Port.String(), "lupine")

	err = yamlv2.UnmarshalStrict([]byte("server:\n  imag: typo\n"), &cfg)
	assert.ErrorContains(t, err, "imag")
}

// Configured variables reach the server, but none can undo the cards, port, or
// memory limits HAMi set for it.
func TestServerPod_AddsConfiguredEnv(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	cfg := testServer
	cfg.Env = []corev1.EnvVar{
		{Name: "LD_LIBRARY_PATH", Value: "/usr/local/nvidia/lib64"},
		{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
		{Name: "LUPINE_PORT", Value: "1"},
		{Name: "CUDA_DEVICE_MEMORY_LIMIT_0", Value: "99999m"},
		{Name: "CUDA_DEVICE_MEMORY_LIMIT_1", Value: "1m"},
		{Name: "CUDA_DEVICE_MEMORY_LIMIT", Value: "1m"},
	}
	server, err := serverPod("hami", placedPod("uid-a"), cfg)
	assert.NilError(t, err)
	seen := map[string]int{}
	for _, e := range server.Spec.Containers[0].Env {
		seen[e.Name]++
	}
	for name, n := range seen {
		assert.Equal(t, n, 1, "%s set twice", name)
	}
	env := serverEnv(t, server)
	assert.Equal(t, env["LD_LIBRARY_PATH"], "/usr/local/nvidia/lib64")
	assert.Equal(t, env["NVIDIA_VISIBLE_DEVICES"], "GPU-1,GPU-2")
	assert.Equal(t, env["LUPINE_PORT"], "14834")
	assert.Equal(t, env["CUDA_DEVICE_MEMORY_LIMIT_0"], "3000m")
	_, limited := env["CUDA_DEVICE_MEMORY_LIMIT_1"]
	assert.Assert(t, !limited, "a whole card is not limited")
	_, fallback := env["CUDA_DEVICE_MEMORY_LIMIT"]
	assert.Assert(t, !fallback)
}

// The server container carries the configured probes, and they reach its
// endpoint through the port name.
func TestServerPod_CarriesTheProbes(t *testing.T) {
	InitRemoteGPUDevice(testConfig())
	cfg := testServer
	cfg.LivenessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("lupine")}}}
	cfg.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/metrics", Port: intstr.FromString("lupine")}}}
	server, err := serverPod("hami", placedPod("uid-a"), cfg)
	assert.NilError(t, err)
	ctr := server.Spec.Containers[0]
	assert.Equal(t, ctr.Ports[0].Name, "lupine")
	assert.DeepEqual(t, ctr.LivenessProbe, cfg.LivenessProbe)
	assert.DeepEqual(t, ctr.ReadinessProbe, cfg.ReadinessProbe)

	server, err = serverPod("hami", placedPod("uid-a"), testServer)
	assert.NilError(t, err)
	assert.Assert(t, server.Spec.Containers[0].LivenessProbe == nil)
	assert.Assert(t, server.Spec.Containers[0].ReadinessProbe == nil)
}

func serverScene(t *testing.T, objs ...runtime.Object) (*RemoteGPUDevices, *fake.Clientset) {
	t.Helper()
	cfg := testConfig()
	cfg.Server = testServer
	dev := InitRemoteGPUDevice(cfg)
	c := fake.NewSimpleClientset(objs...)
	prev := client.GetClient()
	client.KubeClient = c
	t.Setenv(podNamespaceEnv, "hami")
	t.Cleanup(func() { client.KubeClient = prev })
	return dev, c
}

func serverNames(t *testing.T, c *fake.Clientset) []string {
	t.Helper()
	list, err := c.CoreV1().Pods("hami").List(context.Background(), metav1.ListOptions{LabelSelector: ServerClientLabel})
	assert.NilError(t, err)
	var names []string
	for _, p := range list.Items {
		names = append(names, p.Name)
	}
	sort.Strings(names)
	return names
}

func mustServer(t *testing.T, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	s, err := serverPod("hami", pod, testServer)
	assert.NilError(t, err)
	return s
}

// Bind starts the server from the annotations Filter wrote, which the
// scheduler's cached copy of the pod may not have yet, or may have from an
// earlier attempt.
func TestStartServer_ReadsTheAnnotationsFilterWrote(t *testing.T) {
	live := placedPod("uid-a")
	live.Spec.NodeName = ""
	dev, c := serverScene(t, live)
	placeAsFilter(dev, live)
	cached := live.DeepCopy()
	cached.Annotations[LupineServerAnno] = "10.0.0.5:14899"
	assert.NilError(t, dev.StartServer(context.Background(), cached))
	assert.DeepEqual(t, serverNames(t, c), []string{mustServer(t, live).Name})
	assert.NilError(t, dev.StartServer(context.Background(), live), "a server already started is no error")
	replaced := live.DeepCopy()
	replaced.UID = "uid-old"
	assert.ErrorContains(t, dev.StartServer(context.Background(), replaced), "replaced")

	dev.StopServer(context.Background(), live)
	assert.Equal(t, len(serverNames(t, c)), 0)
}

// placeAsFilter records the pod's server annotations the way Filter does when
// it writes them.
func placeAsFilter(dev *RemoteGPUDevices, pod *corev1.Pod) {
	dev.pool.place(podKey(pod), placement{
		allocation: pod.Annotations[AllocatedAnnos],
		endpoint:   pod.Annotations[LupineServerAnno],
		cards:      pod.Annotations[ServerDevicesAnno],
	})
}

// A pod that skipped admission, in an excluded namespace or while the webhook
// was down, can rewrite its annotations after Filter. Bind starts a server
// only from what Filter wrote, so any change, or no Filter at all, starts
// nothing.
func TestStartServer_StartsOnlyWhatFilterWrote(t *testing.T) {
	for name, tc := range map[string]struct {
		anno, value string
		noFilter    bool
	}{
		"allocation rewritten": {anno: AllocatedAnnos, value: device.EncodePodSingleDevice(device.PodSingleDevice{
			{{UUID: "gpu-a/GPU-3", Type: RemoteGPUCommonWord, Usedmem: 40000, Usedcores: 100}},
		})},
		"endpoint rewritten":  {anno: LupineServerAnno, value: "10.0.0.5:14999"},
		"card list rewritten": {anno: ServerDevicesAnno, value: "GPU-2,GPU-1"},
		"never filtered":      {noFilter: true},
	} {
		t.Run(name, func(t *testing.T) {
			pod := placedPod("uid-a")
			pod.Spec.NodeName = ""
			if tc.anno != "" {
				pod.Annotations[tc.anno] = tc.value
			}
			dev, c := serverScene(t, pod)
			if !tc.noFilter {
				placeAsFilter(dev, placedPod("uid-a"))
			}
			assert.Assert(t, dev.StartServer(context.Background(), pod) != nil)
			assert.Equal(t, len(serverNames(t, c)), 0)
		})
	}
}

func TestStartServer_NeedsANamespace(t *testing.T) {
	dev, _ := serverScene(t, placedPod("uid-a"))
	t.Setenv(podNamespaceEnv, "")
	assert.ErrorIs(t, dev.StartServer(context.Background(), placedPod("uid-a")), errNoServerNamespace)
}

func TestReconcileServers(t *testing.T) {
	running := placedPod("running")
	finished := placedPod("finished")
	finished.Status.Phase = corev1.PodSucceeded
	pending := placedPod("pending")
	pending.Spec.NodeName = ""
	stale := placedPod("stale-pending")
	stale.Spec.NodeName = ""
	moved := placedPod("moved")
	crashed := placedPod("crashed")

	old := mustServer(t, moved)
	moved.Annotations[LupineServerAnno] = "10.0.0.5:14840"
	failed := mustServer(t, crashed)
	failed.Status.Phase = corev1.PodFailed
	starting := mustServer(t, pending)
	starting.CreationTimestamp = metav1.Now()
	abandoned := mustServer(t, stale)
	abandoned.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * serverBindGrace))
	orphan := mustServer(t, placedPod("deleted"))
	done := mustServer(t, finished)
	dev, c := serverScene(t, running, finished, pending, stale, moved, crashed,
		old, failed, starting, abandoned, orphan, done)
	dev.ReconcileServers(context.Background())

	// The failed server is restarted under the same name. Neither the running
	// client without a server nor the moved one gets a new server: only Bind
	// starts one, so annotations a pod wrote itself never start a server.
	want := []string{starting.Name, failed.Name}
	sort.Strings(want)
	assert.DeepEqual(t, serverNames(t, c), want)
	replaced, err := c.CoreV1().Pods("hami").Get(context.Background(), failed.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, replaced.Status.Phase, corev1.PodPhase(""))
	assert.DeepEqual(t, replaced.Spec, failed.Spec)

	dev.ReconcileServers(context.Background())
	assert.DeepEqual(t, serverNames(t, c), want)
}

// A failed list must not read as "no clients", which would remove every
// server.
func TestReconcileServers_KeepsServersWhenClientsCannotBeListed(t *testing.T) {
	server := mustServer(t, placedPod("uid-a"))
	dev, c := serverScene(t, server)
	c.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == metav1.NamespaceAll {
			return true, nil, errNoServerMetrics
		}
		return false, nil, nil
	})
	dev.ReconcileServers(context.Background())
	assert.DeepEqual(t, serverNames(t, c), []string{server.Name})
}

// The scheduler registers the RemoteGPU backend even when the chart leaves
// remotegpu out, and the chart then grants no access to the records. An
// unconfigured backend must not call the API, as GetNodeDevices does not.
func TestReconcileServers_DisabledWhenUnconfigured(t *testing.T) {
	c := fake.NewSimpleClientset()
	prev := client.GetClient()
	client.KubeClient = c
	t.Setenv(podNamespaceEnv, "hami")
	t.Cleanup(func() { client.KubeClient = prev })
	dev := InitRemoteGPUDevice(RemoteGPUConfig{})
	t.Cleanup(func() { InitRemoteGPUDevice(testConfig()) })

	dev.ReconcileServers(context.Background())
	assert.Equal(t, len(c.Actions()), 0)
}

// recordNames lists the server records in the scheduler's namespace.
func recordNames(t *testing.T, c *fake.Clientset) []string {
	t.Helper()
	list, err := c.CoreV1().ConfigMaps("hami").List(context.Background(), metav1.ListOptions{LabelSelector: ServerClientLabel})
	assert.NilError(t, err)
	var names []string
	for _, cm := range list.Items {
		names = append(names, cm.Name)
	}
	sort.Strings(names)
	return names
}

// recordOf keeps server's manifest the way Bind does.
func recordOf(t *testing.T, server *corev1.Pod) *corev1.ConfigMap {
	t.Helper()
	c := fake.NewSimpleClientset()
	assert.NilError(t, recordServer(context.Background(), c, server))
	cm, err := c.CoreV1().ConfigMaps(server.Namespace).Get(context.Background(), server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	return cm
}

// Bind records the server it starts, and a server deleted while its client
// runs comes back from that record with the same name and spec.
func TestReconcileServers_RecreatesADeletedServer(t *testing.T) {
	ctx := context.Background()
	live := placedPod("uid-a")
	live.Spec.NodeName = ""
	dev, c := serverScene(t, live)
	placeAsFilter(dev, live)
	assert.NilError(t, dev.StartServer(ctx, live))
	started := mustServer(t, live)
	assert.DeepEqual(t, recordNames(t, c), []string{started.Name})

	live.Spec.NodeName = "cpu-1"
	_, err := c.CoreV1().Pods(live.Namespace).Update(ctx, live, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, c.CoreV1().Pods("hami").Delete(ctx, started.Name, metav1.DeleteOptions{}))

	dev.ReconcileServers(ctx)
	again, err := c.CoreV1().Pods("hami").Get(ctx, started.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, again.Spec, started.Spec)
	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, serverNames(t, c), []string{started.Name})
	assert.DeepEqual(t, recordNames(t, c), []string{started.Name})
}

// The record lives in the cluster, so a server deleted while the scheduler
// was down still comes back after it restarts.
func TestReconcileServers_RecreatesAServerDeletedWhileTheSchedulerWasDown(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	dev, c := serverScene(t, pod, recordOf(t, server))

	dev.ReconcileServers(ctx)
	again, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, again.Spec, server.Spec)
}

// A server running from before records were kept gets one, so it too comes
// back once deleted.
func TestReconcileServers_RecordsAServerStartedBeforeRecords(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	dev, c := serverScene(t, pod, server)

	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, recordNames(t, c), []string{server.Name})
	assert.NilError(t, c.CoreV1().Pods("hami").Delete(ctx, server.Name, metav1.DeleteOptions{}))
	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, serverNames(t, c), []string{server.Name})
}

// A client whose annotations no longer name its server, that finished, or
// that is gone gets nothing back, and its record is dropped.
func TestReconcileServers_ForgetsServersNoClientWants(t *testing.T) {
	ctx := context.Background()
	changed, finished := placedPod("changed"), placedPod("finished")
	changed.Annotations[LupineServerAnno] = "10.0.0.5:14999"
	finished.Status.Phase = corev1.PodSucceeded
	dev, c := serverScene(t, changed, finished,
		recordOf(t, mustServer(t, placedPod("changed"))),
		recordOf(t, mustServer(t, placedPod("finished"))),
		recordOf(t, mustServer(t, placedPod("deleted"))))

	dev.ReconcileServers(ctx)
	assert.Equal(t, len(serverNames(t, c)), 0)
	assert.Equal(t, len(recordNames(t, c)), 0)
}

// The client list may come from a cache that is behind. A record is kept
// unless a fresh read of its client agrees it is no longer wanted.
func TestReconcileServers_ConfirmsWithAFreshReadBeforeForgetting(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	dev, c := serverScene(t, pod, server, recordOf(t, server))
	stale := pod.DeepCopy()
	stale.Status.Phase = corev1.PodSucceeded
	c.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != metav1.NamespaceAll {
			return false, nil, nil
		}
		return true, &corev1.PodList{Items: []corev1.Pod{*stale}}, nil
	})

	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, recordNames(t, c), []string{server.Name})
}

func TestReconcileServers_RechecksPlacementBeforeForgetting(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	moved := pod.DeepCopy()
	moved.Annotations[LupineServerAnno] = "10.0.0.5:14999"
	dev, c := serverScene(t, moved, server, recordOf(t, server))
	// Restore the endpoint between deleting the server and checking its record.
	c.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		err := c.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), pod, pod.Namespace)
		assert.NilError(t, err)
		return false, nil, nil
	})

	dev.ReconcileServers(ctx)
	assert.Equal(t, len(serverNames(t, c)), 0)
	assert.DeepEqual(t, recordNames(t, c), []string{server.Name})
	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, serverNames(t, c), []string{server.Name})
}

func TestReconcileServers_ConfirmsOrphansBeforeDeleting(t *testing.T) {
	bound := placedPod("uid-a")
	replacement := bound.DeepCopy()
	replacement.UID = "uid-b"
	pending := bound.DeepCopy()
	pending.Spec.NodeName = ""
	// The cached list predates Filter writing the client's placement.
	stale := pending.DeepCopy()
	stale.Annotations = nil

	for _, tc := range []struct {
		name       string
		client     *corev1.Pod
		age        time.Duration
		getErr     error
		keepServer bool
		keepRecord bool
	}{
		{"bound", bound, 0, nil, true, true},
		{"deleted", nil, 0, nil, false, false},
		{"replaced", replacement, 0, nil, false, false},
		{"binding", pending, 0, nil, true, true},
		{"expired", pending, 2 * serverBindGrace, nil, false, true},
		{"read error", bound, 0, errors.New("temporary failure"), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := mustServer(t, bound)
			server.CreationTimestamp = metav1.NewTime(time.Now().Add(-tc.age))
			server.Status.Phase = corev1.PodRunning
			objects := []runtime.Object{server, recordOf(t, server)}
			if tc.client != nil {
				objects = append(objects, tc.client)
			}
			dev, c := serverScene(t, objects...)
			c.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() != metav1.NamespaceAll {
					return false, nil, nil
				}
				return true, &corev1.PodList{Items: []corev1.Pod{*stale}}, nil
			})
			reads := 0
			c.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				get, ok := action.(k8stesting.GetActionImpl)
				assert.Assert(t, ok)
				assert.Equal(t, get.GetGetOptions().ResourceVersion, "")
				return tc.getErr != nil, nil, tc.getErr
			})

			dev.ReconcileServers(context.Background())
			assert.Equal(t, len(serverNames(t, c)) == 1, tc.keepServer)
			assert.Equal(t, len(recordNames(t, c)) == 1, tc.keepRecord)
			// The server and its record each require a fresh client read.
			assert.Equal(t, reads, 2)
		})
	}
}

// A recorded manifest that carries ephemeral containers, which create
// refuses, still comes back without them.
func TestReconcileServers_RecreatesWithoutEphemeralContainers(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	debugged := server.DeepCopy()
	debugged.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox"}}}
	dev, c := serverScene(t, pod, recordOf(t, debugged))

	dev.ReconcileServers(ctx)
	again, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(again.Spec.EphemeralContainers), 0)
}

// When Bind fails after starting a server, StopServer removes the server and
// its record.
func TestStopServer_RemovesTheRecord(t *testing.T) {
	ctx := context.Background()
	live := placedPod("uid-a")
	live.Spec.NodeName = ""
	dev, c := serverScene(t, live)
	placeAsFilter(dev, live)
	assert.NilError(t, dev.StartServer(ctx, live))
	dev.StopServer(ctx, live)
	assert.Equal(t, len(serverNames(t, c)), 0)
	assert.Equal(t, len(recordNames(t, c)), 0)
}

// A server with no record is recorded and restarted from its own spec, never
// rebuilt from the client's annotations, which a pod could choose so that they
// hash to the server's name.
func TestReconcileServers_KeepsTheSpecOfAServerWithoutARecord(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	server.Spec.Containers[0].Env = append(server.Spec.Containers[0].Env, corev1.EnvVar{Name: "STARTED_BY", Value: "bind"})
	server.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox"},
	}}
	server.Status.Phase = corev1.PodFailed
	dev, c := serverScene(t, pod, server)

	dev.ReconcileServers(ctx)
	want := server.Spec.DeepCopy()
	want.EphemeralContainers = nil
	again, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, again.Spec, *want)
	record, err := c.CoreV1().ConfigMaps("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	kept, err := recordedServer(record)
	assert.NilError(t, err)
	assert.DeepEqual(t, kept.Spec, *want)
	assert.Equal(t, kept.Status.Phase, corev1.PodPhase(""))
}

// failedUnrecorded is a failed server from before records were kept, which
// only the live pod describes.
func failedUnrecorded(t *testing.T) (*corev1.Pod, *corev1.Pod) {
	t.Helper()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	server.UID = "server-uid"
	server.Status.Phase = corev1.PodFailed
	return pod, server
}

// A failed server whose record cannot be saved is the only copy of its
// manifest, so it is kept until a later pass saves it, then replaced.
func TestReconcileServers_KeepsAnUnrecordedServerItCannotSave(t *testing.T) {
	ctx := context.Background()
	pod, server := failedUnrecorded(t)
	dev, c := serverScene(t, pod, server)
	saving := errors.New("configmaps unavailable")
	c.PrependReactor("create", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return saving != nil, nil, saving
	})

	dev.ReconcileServers(ctx)
	kept, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, kept.UID, server.UID)
	assert.Equal(t, len(recordNames(t, c)), 0)

	saving = nil
	dev.ReconcileServers(ctx)
	assert.DeepEqual(t, recordNames(t, c), []string{server.Name})
	again, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, again.UID != server.UID)
}

// Without the record list there is no telling whether a failed server is
// recorded, so it is kept for a pass that can tell.
func TestReconcileServers_KeepsAFailedServerWhenRecordsCannotBeListed(t *testing.T) {
	ctx := context.Background()
	pod, server := failedUnrecorded(t)
	dev, c := serverScene(t, pod, server)
	c.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("configmaps unavailable")
	})

	dev.ReconcileServers(ctx)
	kept, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, kept.UID, server.UID)
}

// A failed Bind call may still have bound the pod. If a fresh read shows it
// bound, or cannot be made, the server and its record stay for
// ReconcileServers; a pod that is unbound or gone gives them up.
func TestStopServer_KeepsTheServerOfAPodThatMayBeBound(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		after func(t *testing.T, c *fake.Clientset, live *corev1.Pod)
		keeps bool
	}{
		{"bound despite the error", func(t *testing.T, c *fake.Clientset, live *corev1.Pod) {
			bound := live.DeepCopy()
			bound.Spec.NodeName = "cpu-1"
			_, err := c.CoreV1().Pods(live.Namespace).Update(ctx, bound, metav1.UpdateOptions{})
			assert.NilError(t, err)
		}, true},
		{"cannot be read", func(t *testing.T, c *fake.Clientset, live *corev1.Pod) {
			c.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver unavailable")
			})
		}, true},
		{"still unbound", func(*testing.T, *fake.Clientset, *corev1.Pod) {}, false},
		{"deleted", func(t *testing.T, c *fake.Clientset, live *corev1.Pod) {
			assert.NilError(t, c.CoreV1().Pods(live.Namespace).Delete(ctx, live.Name, metav1.DeleteOptions{}))
		}, false},
		{"replaced", func(t *testing.T, c *fake.Clientset, live *corev1.Pod) {
			assert.NilError(t, c.CoreV1().Pods(live.Namespace).Delete(ctx, live.Name, metav1.DeleteOptions{}))
			other := live.DeepCopy()
			other.UID = "uid-b"
			other.Spec.NodeName = "cpu-1"
			_, err := c.CoreV1().Pods(live.Namespace).Create(ctx, other, metav1.CreateOptions{})
			assert.NilError(t, err)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := placedPod("uid-a")
			live.Spec.NodeName = ""
			dev, c := serverScene(t, live)
			placeAsFilter(dev, live)
			assert.NilError(t, dev.StartServer(ctx, live))
			started := mustServer(t, live)
			tc.after(t, c, live)

			dev.StopServer(ctx, live)
			if tc.keeps {
				assert.DeepEqual(t, serverNames(t, c), []string{started.Name})
				assert.DeepEqual(t, recordNames(t, c), []string{started.Name})
			} else {
				assert.Equal(t, len(serverNames(t, c)), 0)
				assert.Equal(t, len(recordNames(t, c)), 0)
			}
		})
	}
}

// A recreated server keeps its placement from the record but runs the image
// and pull secrets configured now, not ones the operator has since retired.
func TestReconcileServers_RecreatesWithTheCurrentImage(t *testing.T) {
	ctx := context.Background()
	pod := placedPod("uid-a")
	server := mustServer(t, pod)
	old := server.DeepCopy()
	old.Spec.Containers[0].Image = "lupine-server:retired"
	old.Spec.Containers[0].ImagePullPolicy = corev1.PullAlways
	old.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "retired-secret"}}
	dev, c := serverScene(t, pod, recordOf(t, old))
	dev.server.ImagePullPolicy = corev1.PullIfNotPresent
	dev.server.ImagePullSecrets = []string{"current-secret"}

	dev.ReconcileServers(ctx)
	again, err := c.CoreV1().Pods("hami").Get(ctx, server.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, again.Spec.Containers[0].Image, testServer.Image)
	assert.Equal(t, again.Spec.Containers[0].ImagePullPolicy, corev1.PullIfNotPresent)
	assert.DeepEqual(t, again.Spec.ImagePullSecrets, []corev1.LocalObjectReference{{Name: "current-secret"}})
	assert.Equal(t, again.Spec.NodeName, old.Spec.NodeName)
	assert.DeepEqual(t, again.Spec.Containers[0].Env, old.Spec.Containers[0].Env)
	assert.DeepEqual(t, again.Spec.Containers[0].Ports, old.Spec.Containers[0].Ports)
}
