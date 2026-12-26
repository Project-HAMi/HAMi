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
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/HAMi/pkg/util/client"
)

const (
	// ServerClientLabel marks a Lupine server pod and names the UID of the
	// client pod it serves.
	ServerClientLabel = "hami.io/lupine-client"
	// serverClientAnno names the client pod as namespace/name.
	serverClientAnno = "hami.io/lupine-client-pod"

	serverPrefix    = "lupine-"
	serverContainer = "lupine-server"

	// HAMi-core reaches the server through this volume and keeps the memory
	// the server's connections share alongside it.
	libVolumeName = "hami-remote-gpu-lib"
	libMountPath  = "/hami-remote-gpu"
	libSourceGlob = "/k8s-vgpu/lib/nvidia/libvgpu.so.*"

	// serverBindGrace is how long a server may wait for its client to be
	// bound. Bind starts the server just before it binds the client.
	serverBindGrace = heldTTL

	// WebhookSkipLabel set to WebhookSkipValue keeps a pod out of HAMi's
	// admission webhook, which is what guards the annotations a server is
	// built from.
	WebhookSkipLabel = "hami.io/webhook"
	WebhookSkipValue = "ignore"
)

var errNoServerNamespace = errors.New("no namespace to run Lupine servers in: " + podNamespaceEnv + " is unset")

// serverPod builds the Lupine server a client pod's annotations ask for: on
// the node serving its cards, listening on the endpoint the scheduler
// assigned, and seeing only those cards. The name hashes everything the pod
// is built from, so a pod placed again gets a new server rather than one
// still serving its last placement.
func serverPod(namespace string, clientPod *corev1.Pod, cfg ServerConfig) (*corev1.Pod, error) {
	endpoint := clientPod.Annotations[LupineServerAnno]
	_, rawPort, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("pod has no Lupine endpoint: %w", err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("invalid Lupine endpoint %q", endpoint)
	}
	if cfg.Image == "" {
		return nil, errors.New("no Lupine server image configured")
	}
	shares := podShares(clientPod)
	var node string
	for id := range shares {
		node = serverOf(id)
		break
	}
	cards := strings.Split(clientPod.Annotations[ServerDevicesAnno], ",")
	if node == "" || len(cards) == 0 || cards[0] == "" {
		return nil, errors.New("pod has no RemoteGPU allocation")
	}
	// The server is given exactly the cards of the pod's allocation. The card
	// list only orders them, so a list naming any other card is refused
	// rather than handed to the server.
	listed := make(map[string]bool, len(cards))
	for _, uuid := range cards {
		if listed[uuid] {
			return nil, fmt.Errorf("card %q is listed twice in %s", uuid, ServerDevicesAnno)
		}
		if _, ok := shares[deviceID(node, uuid)]; !ok {
			return nil, fmt.Errorf("card %q in %s is not allocated to the pod", uuid, ServerDevicesAnno)
		}
		listed[uuid] = true
	}
	if len(listed) != len(shares) {
		return nil, fmt.Errorf("%s does not list every card allocated to the pod", ServerDevicesAnno)
	}
	env := []corev1.EnvVar{
		{Name: "NVIDIA_VISIBLE_DEVICES", Value: strings.Join(cards, ",")},
		{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "compute,utility"},
		// Clients name cards by the server's CUDA ordinals, which the
		// scheduler counted in PCI bus order.
		{Name: "CUDA_DEVICE_ORDER", Value: "PCI_BUS_ID"},
		{Name: "LUPINE_PORT", Value: rawPort},
	}
	// A card the pod shares by memory is limited to its share. The server
	// enforces it, where the workload cannot take the library out.
	var limits []corev1.EnvVar
	if RemoteGPULibImage != "" {
		for i, uuid := range cards {
			if s, ok := shares[deviceID(node, uuid)]; ok && !s.whole && s.mem > 0 {
				limits = append(limits, corev1.EnvVar{Name: fmt.Sprintf("CUDA_DEVICE_MEMORY_LIMIT_%d", i), Value: fmt.Sprintf("%dm", s.mem)})
			}
		}
	}
	ctr := corev1.Container{
		Name:            serverContainer,
		Image:           cfg.Image,
		ImagePullPolicy: cfg.ImagePullPolicy,
		Ports:           []corev1.ContainerPort{{Name: "lupine", ContainerPort: int32(port), HostPort: int32(port)}},
		SecurityContext: cfg.SecurityContext,
		Resources:       cfg.Resources,
		// Probes name the port "lupine", which is this pod's own endpoint.
		LivenessProbe:  cfg.LivenessProbe,
		ReadinessProbe: cfg.ReadinessProbe,
	}
	spec := corev1.PodSpec{
		// Assigned rather than scheduled: the cards are on this node, and the
		// scheduler has already accounted for them.
		NodeName: node,
		// Clients dial the node's InternalIP.
		HostNetwork:                  true,
		DNSPolicy:                    corev1.DNSClusterFirstWithHostNet,
		RestartPolicy:                corev1.RestartPolicyAlways,
		AutomountServiceAccountToken: new(false),
		Tolerations:                  cfg.Tolerations,
	}
	if cfg.RuntimeClassName != "" {
		spec.RuntimeClassName = new(cfg.RuntimeClassName)
	}
	for _, name := range cfg.ImagePullSecrets {
		spec.ImagePullSecrets = append(spec.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}
	if len(limits) > 0 {
		mount := corev1.VolumeMount{Name: libVolumeName, MountPath: libMountPath}
		spec.Volumes = []corev1.Volume{{Name: libVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
		spec.InitContainers = []corev1.Container{{
			Name:  libVolumeName,
			Image: RemoteGPULibImage,
			// The library is published under a version suffix, and the glob
			// keeps this from having to track the chart's image tag.
			Command:      []string{"sh", "-c", "cp " + libSourceGlob + " " + libMountPath + "/libvgpu.so"},
			VolumeMounts: []corev1.VolumeMount{mount},
		}}
		ctr.VolumeMounts = []corev1.VolumeMount{mount}
		env = append(env, corev1.EnvVar{Name: "LD_PRELOAD", Value: libMountPath + "/libvgpu.so"},
			// One server process per connection, all held to one limit.
			corev1.EnvVar{Name: "CUDA_DEVICE_MEMORY_SHARED_CACHE", Value: libMountPath + "/vgpu.cache"})
		env = append(env, limits...)
	}
	ctr.Env = append(configuredEnv(cfg.Env, env), env...)
	spec.Containers = []corev1.Container{ctr}

	h := fnv.New32a()
	fmt.Fprintf(h, "%s|%s|%s|%s", node, endpoint, clientPod.Annotations[ServerDevicesAnno], clientPod.Annotations[AllocatedAnnos])
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s%s-%08x", serverPrefix, clientPod.UID, h.Sum32()),
			Namespace: namespace,
			Labels: map[string]string{
				ServerClientLabel:              string(clientPod.UID),
				"app.kubernetes.io/component":  "hami-lupine-server",
				"app.kubernetes.io/managed-by": "hami-scheduler",
				WebhookSkipLabel:               WebhookSkipValue,
			},
			Annotations: map[string]string{
				LupineServerAnno: endpoint,
				serverClientAnno: clientPod.Namespace + "/" + clientPod.Name,
			},
		},
		Spec: spec,
	}, nil
}

// configuredEnv is the configured variables that set nothing serverPod does,
// so they cannot undo the server's GPUs, port, or memory limits. A memory
// limit for a card is left out even where serverPod sets none: it would cap a
// card the pod holds whole.
func configuredEnv(configured, set []corev1.EnvVar) []corev1.EnvVar {
	var out []corev1.EnvVar
	for _, e := range configured {
		if strings.HasPrefix(e.Name, "CUDA_DEVICE_MEMORY_LIMIT") || slices.ContainsFunc(set, func(s corev1.EnvVar) bool { return s.Name == e.Name }) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// StartServer starts the Lupine server of a client pod Filter has placed.
// Bind calls it just before it binds the pod, so the server starts while the
// client does. The pod is read back: the scheduler's cached copy may predate
// the annotations the last Filter wrote, or carry an earlier attempt's.
func (dev *RemoteGPUDevices) StartServer(ctx context.Context, clientPod *corev1.Pod) error {
	c := client.GetClient()
	if c == nil {
		return errNoClient
	}
	namespace := os.Getenv(podNamespaceEnv)
	if namespace == "" {
		return errNoServerNamespace
	}
	fresh, err := c.CoreV1().Pods(clientPod.Namespace).Get(ctx, clientPod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if fresh.UID != clientPod.UID {
		return fmt.Errorf("pod %s/%s was replaced", clientPod.Namespace, clientPod.Name)
	}
	// The server is started only from what Filter wrote. A pod that skipped
	// admission, through an excluded namespace or a webhook outage, can
	// rewrite its annotations before Bind.
	if err := dev.pool.matchesPlacement(fresh); err != nil {
		return fmt.Errorf("pod %s/%s: %w", fresh.Namespace, fresh.Name, err)
	}
	server, err := serverPod(namespace, fresh, dev.server)
	if err != nil {
		return err
	}
	// The record goes first: a server without one could not be brought back
	// if it were deleted.
	if err := recordServer(ctx, c, server); err != nil {
		return fmt.Errorf("record Lupine server %s: %w", server.Name, err)
	}
	if _, err := c.CoreV1().Pods(namespace).Create(ctx, server, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	klog.InfoS("remotegpu: started Lupine server", "pod", klog.KObj(fresh), "server", server.Name, "endpoint", server.Annotations[LupineServerAnno])
	return nil
}

// StopServer removes the Lupine servers of a client pod whose bind failed,
// so they give their port back now rather than at the next reconcile.
//
// A failed Bind call does not prove the pod is unbound: the binding may have
// been stored and only the response lost. Unless a fresh read shows the pod
// gone, replaced or still unbound, the server and its record are left to
// ReconcileServers, which keeps them for a bound pod, and StopServer reports
// that the pod may be bound.
func (dev *RemoteGPUDevices) StopServer(ctx context.Context, clientPod *corev1.Pod) (maybeBound bool) {
	c := client.GetClient()
	namespace := os.Getenv(podNamespaceEnv)
	if c == nil || namespace == "" || clientPod == nil || clientPod.UID == "" {
		return false
	}
	fresh, err := c.CoreV1().Pods(clientPod.Namespace).Get(ctx, clientPod.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		klog.ErrorS(err, "remotegpu: cannot tell whether the pod was bound, keeping its Lupine server", "pod", klog.KObj(clientPod))
		return true
	}
	if err == nil && fresh.UID == clientPod.UID && fresh.Spec.NodeName != "" {
		klog.InfoS("remotegpu: pod was bound despite the error, keeping its Lupine server", "pod", klog.KObj(clientPod))
		return true
	}
	selector := metav1.ListOptions{LabelSelector: ServerClientLabel + "=" + string(clientPod.UID)}
	servers, err := c.CoreV1().Pods(namespace).List(ctx, selector)
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list Lupine servers", "pod", klog.KObj(clientPod))
		return false
	}
	for i := range servers.Items {
		deleteServer(ctx, c, &servers.Items[i])
	}
	records, err := c.CoreV1().ConfigMaps(namespace).List(ctx, selector)
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list Lupine server records", "pod", klog.KObj(clientPod))
		return false
	}
	for i := range records.Items {
		forgetServer(ctx, c, &records.Items[i])
	}
	return false
}

// serverRecordKey is the ConfigMap key that holds a server's manifest.
const serverRecordKey = "server.json"

// recordServer keeps the manifest of a server Bind built in a ConfigMap of
// the same name in the scheduler's namespace. Tenants cannot write there, and
// it outlives a scheduler restart, so a server deleted at any time can be
// created again from what Bind built rather than from the client's
// annotations.
func recordServer(ctx context.Context, c kubernetes.Interface, server *corev1.Pod) error {
	manifest, err := json.Marshal(serverManifest(server))
	if err != nil {
		return err
	}
	record := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        server.Name,
			Namespace:   server.Namespace,
			Labels:      map[string]string{ServerClientLabel: server.Labels[ServerClientLabel]},
			Annotations: map[string]string{serverClientAnno: server.Annotations[serverClientAnno]},
		},
		Data: map[string]string{serverRecordKey: string(manifest)},
	}
	_, err = c.CoreV1().ConfigMaps(server.Namespace).Create(ctx, record, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = c.CoreV1().ConfigMaps(server.Namespace).Update(ctx, record, metav1.UpdateOptions{})
	}
	return err
}

// recordedServer returns the manifest a record holds.
func recordedServer(record *corev1.ConfigMap) (*corev1.Pod, error) {
	server := &corev1.Pod{}
	if err := json.Unmarshal([]byte(record.Data[serverRecordKey]), server); err != nil {
		return nil, fmt.Errorf("record %s: %w", record.Name, err)
	}
	return server, nil
}

// forgetServer removes the record that was listed and no other.
func forgetServer(ctx context.Context, c kubernetes.Interface, record *corev1.ConfigMap) {
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &record.UID}}
	if err := c.CoreV1().ConfigMaps(record.Namespace).Delete(ctx, record.Name, opts); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		klog.ErrorS(err, "remotegpu: failed to remove Lupine server record", "record", record.Name)
	}
}

// ReconcileServers keeps the Lupine server Bind started for each placed client
// pod, removes servers whose client is gone, finished, or was placed again,
// and creates a failed or deleted server again. Kubernetes cannot do the
// removal through an owner reference: the servers run in the scheduler's
// namespace, the clients in their own.
//
// It never builds a server from a client's annotations alone. Only Bind does,
// for a pod this scheduler placed; a pod stored with its own allocation
// annotations, say while the admission webhook was down, and placed through
// spec.nodeName never reaches Bind, so it gets no server. A failed or deleted
// server comes back from the record Bind kept of it.
//
// Only the leader should call this.
func (dev *RemoteGPUDevices) ReconcileServers(ctx context.Context) {
	// Unconfigured resource name means the feature is off, and the chart then
	// grants no access to the records; do not poll the API.
	if RemoteGPUResourceCount == "" {
		return
	}
	c := client.GetClient()
	namespace := os.Getenv(podNamespaceEnv)
	if c == nil || namespace == "" {
		return
	}
	// Both lists must succeed: acting on a partial view would remove the
	// servers of clients that are still running.
	servers, err := c.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: ServerClientLabel})
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list Lupine servers")
		return
	}
	clients, err := c.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{LabelSelector: RemoteGPUPodLabel + "=true", ResourceVersion: "0"})
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list RemoteGPU pods")
		return
	}
	// Without the records nothing can be recreated or forgotten this pass,
	// but servers are still kept and removed.
	recorded := map[string]*corev1.ConfigMap{}
	recordList, err := c.CoreV1().ConfigMaps(namespace).List(ctx, metav1.ListOptions{LabelSelector: ServerClientLabel})
	recordsListed := err == nil
	if err != nil {
		klog.ErrorS(err, "remotegpu: failed to list Lupine server records")
	} else {
		for i := range recordList.Items {
			recorded[recordList.Items[i].Name] = &recordList.Items[i]
		}
	}

	// wanted holds, by name, the server each placed client's annotations call
	// for. A server under any other name no longer matches its client and
	// goes.
	wanted := map[string]*corev1.Pod{}
	pending := map[types.UID]bool{}
	for i := range clients.Items {
		pod := &clients.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || pod.Annotations[LupineServerAnno] == "" {
			continue
		}
		if pod.Spec.NodeName == "" {
			pending[pod.UID] = true
			continue
		}
		server, err := serverPod(namespace, pod, dev.server)
		if err != nil {
			klog.V(4).InfoS("remotegpu: cannot build a Lupine server", "pod", klog.KObj(pod), "error", err)
			continue
		}
		wanted[server.Name] = server
	}

	listed := map[string]bool{}
	for i := range servers.Items {
		server := &servers.Items[i]
		listed[server.Name] = true
		if server.DeletionTimestamp != nil {
			continue
		}
		if _, ok := wanted[server.Name]; ok {
			// A server listed here was started by Bind, and its name hashes
			// the annotations it was built from. A server running from
			// before records were kept is recorded from itself, never rebuilt
			// from annotations a pod could have chosen to hash to its name.
			_, saved := recorded[server.Name]
			if !saved && recordsListed {
				if err := recordServer(ctx, c, server); err != nil {
					klog.ErrorS(err, "remotegpu: failed to record Lupine server", "server", server.Name)
				} else {
					saved = true
				}
			}
			if server.Status.Phase == corev1.PodFailed || server.Status.Phase == corev1.PodSucceeded {
				// The live server is the only copy of an unrecorded server:
				// it is kept until a later pass has saved it.
				if !saved {
					continue
				}
				deleteServer(ctx, c, server)
				dev.recreateServer(ctx, c, server.Name, recorded[server.Name], server)
			}
			continue
		}
		// Bind starts a server before it binds the client.
		if pending[types.UID(server.Labels[ServerClientLabel])] && time.Since(server.CreationTimestamp.Time) < serverBindGrace {
			continue
		}
		if dev.stillWanted(ctx, c, server) {
			continue
		}
		deleteServer(ctx, c, server)
	}

	// A server deleted while its client still runs comes back from its
	// record, never from the client's annotations: a client with no record,
	// or whose annotations no longer name it, gets none.
	for name := range wanted {
		if record, ok := recorded[name]; ok && !listed[name] {
			dev.recreateServer(ctx, c, name, record, nil)
		}
	}

	// A record is forgotten only once a fresh read of its client agrees: the
	// client list may be served from a cache that is behind.
	for name, record := range recorded {
		if _, ok := wanted[name]; ok || pending[types.UID(record.Labels[ServerClientLabel])] {
			continue
		}
		if dev.stillWanted(ctx, c, record) {
			continue
		}
		forgetServer(ctx, c, record)
	}
}

// recreateServer creates the named server again from its record, or from
// the server itself when it has none yet.
func (dev *RemoteGPUDevices) recreateServer(ctx context.Context, c kubernetes.Interface, name string, record *corev1.ConfigMap, live *corev1.Pod) {
	server := live
	if record != nil {
		var err error
		if server, err = recordedServer(record); err != nil {
			klog.ErrorS(err, "remotegpu: cannot recreate Lupine server", "server", name)
			return
		}
	}
	if server == nil {
		return
	}
	klog.InfoS("remotegpu: recreating Lupine server", "server", name)
	restartServer(ctx, c, dev.withCurrentImages(server))
}

// withCurrentImages keeps everything that places a recreated server (node,
// cards, port, environment) but takes the images and pull secrets from the
// current configuration, so a server is not brought back on an image or
// secret the operator has since replaced.
func (dev *RemoteGPUDevices) withCurrentImages(server *corev1.Pod) *corev1.Pod {
	out := serverManifest(server)
	if dev.server.Image == "" {
		return out
	}
	for i := range out.Spec.Containers {
		if out.Spec.Containers[i].Name == serverContainer {
			out.Spec.Containers[i].Image = dev.server.Image
			out.Spec.Containers[i].ImagePullPolicy = dev.server.ImagePullPolicy
		}
	}
	if RemoteGPULibImage != "" {
		for i := range out.Spec.InitContainers {
			if out.Spec.InitContainers[i].Name == libVolumeName {
				out.Spec.InitContainers[i].Image = RemoteGPULibImage
			}
		}
	}
	out.Spec.ImagePullSecrets = nil
	for _, name := range dev.server.ImagePullSecrets {
		out.Spec.ImagePullSecrets = append(out.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}
	return out
}

// stillWanted reads the client afresh for each deletion decision. Placement
// can change between removing a server and forgetting its recovery record.
func (dev *RemoteGPUDevices) stillWanted(ctx context.Context, c kubernetes.Interface, obj metav1.Object) bool {
	ns, name, ok := strings.Cut(obj.GetAnnotations()[serverClientAnno], "/")
	if !ok {
		return false
	}
	pod, err := c.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		klog.ErrorS(err, "remotegpu: cannot read the client of a Lupine server", "server", obj.GetName())
		return true
	}
	if string(pod.UID) != obj.GetLabels()[ServerClientLabel] || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	if pod.Spec.NodeName == "" {
		// A pending bind keeps the record, but only holds the live server during grace.
		server, live := obj.(*corev1.Pod)
		return !live || time.Since(server.CreationTimestamp.Time) < serverBindGrace
	}
	server, err := serverPod(obj.GetNamespace(), pod, dev.server)
	return err == nil && server.Name == obj.GetName()
}

// serverManifest is the part of a server that creates it again: its name,
// labels, annotations and spec. Fields Kubernetes fills in on a live pod are
// left out, and ephemeral containers, which create refuses, are dropped.
func serverManifest(server *corev1.Pod) *corev1.Pod {
	spec := server.Spec.DeepCopy()
	spec.EphemeralContainers = nil
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        server.Name,
			Namespace:   server.Namespace,
			Labels:      maps.Clone(server.Labels),
			Annotations: maps.Clone(server.Annotations),
		},
		Spec: *spec,
	}
}

// restartServer creates a server under its name from its manifest.
func restartServer(ctx context.Context, c kubernetes.Interface, server *corev1.Pod) {
	again := serverManifest(server)
	if _, err := c.CoreV1().Pods(server.Namespace).Create(ctx, again, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		klog.ErrorS(err, "remotegpu: failed to restart Lupine server", "server", server.Name)
	}
}

// deleteServer removes the server that was listed and no other. The UID
// precondition turns a replacement created under the same name meanwhile
// into a Conflict, which like NotFound means the listed pod is gone.
func deleteServer(ctx context.Context, c kubernetes.Interface, server *corev1.Pod) {
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &server.UID}}
	if err := c.CoreV1().Pods(server.Namespace).Delete(ctx, server.Name, opts); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		klog.ErrorS(err, "remotegpu: failed to remove Lupine server", "server", server.Name)
		return
	}
	klog.InfoS("remotegpu: removed Lupine server", "server", server.Name, "client", server.Annotations[serverClientAnno])
}
