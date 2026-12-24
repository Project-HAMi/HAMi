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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"

	"github.com/Project-HAMi/HAMi/test/utils"
)

// registered is the part of a node's hami.io/node-amd-register entry these tests read.
type registered struct {
	ID      string `json:"id"`
	Devmem  int32  `json:"devmem"`
	Devcore int32  `json:"devcore"`
	Count   int32  `json:"count"`
	Type    string `json:"type"`
	Numa    int    `json:"numa"`
}

const (
	registerAnnotation  = "hami.io/node-amd-register"
	allocatedAnnotation = "hami.io/amd-devices-allocated"
)

// These tests need a cluster with HAMi installed and at least one node where
// amd-device-plugin registered a GPU. They are skipped on any other cluster.
var _ = ginkgo.Describe("AMD GPU E2E Tests", ginkgo.Ordered, func() {
	const namespace = "hami-amd-e2e"

	var (
		clientSet *kubernetes.Clientset
		nodeName  string
		gpu       registered
		all       []registered
		mock      = os.Getenv("AMD_E2E_MOCK") == "true"
		scheduler = envOr("HAMI_SCHEDULER_NAME", utils.HamiScheduler)
	)

	ginkgo.BeforeAll(func() {
		clientSet = utils.GetClientSet()

		nodes, err := clientSet.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		for _, n := range nodes.Items {
			raw, ok := n.Annotations[registerAnnotation]
			if !ok {
				continue
			}
			var devices []registered
			gomega.Expect(json.Unmarshal([]byte(raw), &devices)).To(gomega.Succeed(), "node %s has an undecodable %s", n.Name, registerAnnotation)
			if len(devices) > 0 {
				nodeName, gpu, all = n.Name, devices[0], devices
				break
			}
		}
		if nodeName == "" {
			ginkgo.Skip("no node registered an AMD GPU in " + registerAnnotation)
		}
		fmt.Printf("Using AMD GPU node %s, GPU %s (%s, %d MiB, %d CUs, shared %d times)\n", nodeName, gpu.ID, gpu.Type, gpu.Devmem, gpu.Devcore, gpu.Count)

		labels := map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}
		maps.Copy(labels, utils.E2ERunLabels())
		namespaces := clientSet.CoreV1().Namespaces()
		_, err = namespaces.Create(context.TODO(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: namespace, Labels: labels,
		}}, metav1.CreateOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() error {
			return namespaces.Delete(context.TODO(), namespace, metav1.DeleteOptions{})
		})
	})

	newCmdPod := func(name string, limits corev1.ResourceList, annotations map[string]string, cmd string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: corev1.PodSpec{
				SchedulerName: scheduler,
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "rocm",
					Image:           envOr("AMD_E2E_IMAGE", "rocm/dev-ubuntu-24.04:7.2.4"),
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"sh", "-c", cmd},
					Resources:       corev1.ResourceRequirements{Limits: limits},
				}},
			},
		}
	}
	const printEnv = "env | grep -E '^(HSA_CU_MASK|HIP_DEVICE_MEMORY_LIMIT[_0-9]*|LD_AUDIT)=' ; "
	// newPod prints the environment the GPU shows up with and exits.
	newPod := func(name string, limits corev1.ResourceList, annotations map[string]string) *corev1.Pod {
		return newCmdPod(name, limits, annotations, printEnv+"sleep 2")
	}
	gpus := func(extra corev1.ResourceList) corev1.ResourceList {
		limits := corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}
		maps.Copy(limits, extra)
		return limits
	}
	create := func(pod *corev1.Pod) {
		_, err := utils.CreatePod(clientSet, pod, namespace)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func() { _ = utils.DeletePod(clientSet, namespace, pod.Name) })
	}
	phaseOf := func(name string) corev1.PodPhase {
		p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return p.Status.Phase
	}
	waitFor := func(name string, phase corev1.PodPhase) {
		err := wait.PollUntilContextTimeout(context.TODO(), 3*time.Second, 5*time.Minute, true, func(context.Context) (bool, error) {
			got := phaseOf(name)
			if got == corev1.PodFailed && phase != corev1.PodFailed {
				return false, fmt.Errorf("pod %s failed", name)
			}
			return got == phase, nil
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "pod %s never reached %s", name, phase)
	}
	logs := func(name string) string {
		stream, err := clientSet.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{}).Stream(context.TODO())
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		defer func() { _ = stream.Close() }()
		b, err := io.ReadAll(stream)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return string(b)
	}
	// stuckWith waits for a pod the scheduler cannot place and returns its FailedScheduling message.
	stuckWith := func(name, reason string) {
		gomega.Eventually(func() string {
			events, err := clientSet.CoreV1().Events(namespace).List(context.TODO(), metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name + ",reason=FailedScheduling",
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			var msgs []string
			for _, e := range events.Items {
				msgs = append(msgs, e.Message)
			}
			return strings.Join(msgs, "\n")
		}, 2*time.Minute, 3*time.Second).Should(gomega.ContainSubstring(reason))
		gomega.Expect(phaseOf(name)).To(gomega.Equal(corev1.PodPending))
	}

	ginkgo.It("registers the GPU with its capacity", func() {
		gomega.Expect(gpu.ID).NotTo(gomega.BeEmpty())
		gomega.Expect(gpu.Devmem).To(gomega.BeNumerically(">", 0))
		gomega.Expect(gpu.Devcore).To(gomega.BeNumerically(">", 0))
		gomega.Expect(gpu.Count).To(gomega.BeNumerically(">", 0))
		node, err := clientSet.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		allocatable := node.Status.Allocatable["amd.com/gpu"]
		gomega.Expect(allocatable.Value()).To(gomega.BeNumerically(">", 0))
	})

	ginkgo.It("runs a whole-GPU pod without a CU mask or memory limit", func() {
		skipWithoutPlugin(mock)
		pin := map[string]string{"amd.com/use-gpu-uuid": gpu.ID}
		create(newCmdPod("amd-whole", gpus(nil), pin, printEnv+hipProbeCmd(0, 0)))
		waitFor("amd-whole", corev1.PodSucceeded)
		out := logs("amd-whole")
		gomega.Expect(out).NotTo(gomega.ContainSubstring("HIP_DEVICE_MEMORY_LIMIT"))
		gomega.Expect(out).NotTo(gomega.ContainSubstring("LD_AUDIT"))

		probe, err := parseHipProbe(out)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		// HIP reports the physical memory, the registration the scaled one.
		pods, err := clientSet.CoreV1().Pods("").List(context.TODO(), metav1.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		physical := float64(int64(gpu.Devmem)<<20) / memoryScaling(pods.Items)
		gomega.Expect(probe.Total).To(gomega.BeNumerically("~", physical, physical*0.05))
		gomega.Expect(probe.Hold).To(gomega.Equal(hipSuccess), "a whole-GPU pod must be able to allocate most of the memory")
		gomega.Expect(probe.Kernel).To(gomega.Equal(1), "the kernel must run on the GPU")
	})

	ginkgo.It("slices memory and cores", func() {
		skipWithoutPlugin(mock)
		// The second allocation fits the limit alone but not next to the first,
		// and both together still fit the memory of a small GPU.
		create(newCmdPod("amd-slice", gpus(corev1.ResourceList{
			"amd.com/gpumem":   resource.MustParse("1024"),
			"amd.com/gpucores": resource.MustParse("25"),
		}), nil, printEnv+hipProbeCmd(512, 768)))
		waitFor("amd-slice", corev1.PodSucceeded)
		out := logs("amd-slice")
		gomega.Expect(out).To(gomega.ContainSubstring("HSA_CU_MASK="))
		// older plugin builds name the variable without the device index
		gomega.Expect(out).To(gomega.MatchRegexp(`HIP_DEVICE_MEMORY_LIMIT(_0)?=1024m`))
		gomega.Expect(out).To(gomega.ContainSubstring("LD_AUDIT="))

		probe, err := parseHipProbe(out)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(probe.Total).To(gomega.BeEquivalentTo(1024 << 20))
		gomega.Expect(probe.Hold).To(gomega.Equal(hipSuccess), "an allocation below the limit must succeed")
		gomega.Expect(probe.More).To(gomega.Equal(hipErrorOutOfMemory), "an allocation past the limit must be refused")
		gomega.Expect(probe.Kernel).To(gomega.Equal(1), "the kernel must run on the GPU")

		pod, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), "amd-slice", metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		gomega.Expect(pod.Annotations[allocatedAnnotation]).To(gomega.HavePrefix(gpu.ID + ","))
	})

	ginkgo.It("books a share of the memory for gpumem-percentage", func() {
		skipWithoutPlugin(mock)
		create(newPod("amd-percentage", gpus(corev1.ResourceList{"amd.com/gpumem-percentage": resource.MustParse("25")}), nil))
		waitFor("amd-percentage", corev1.PodSucceeded)
		gomega.Expect(logs("amd-percentage")).To(gomega.MatchRegexp(fmt.Sprintf(`HIP_DEVICE_MEMORY_LIMIT(_0)?=%dm`, gpu.Devmem*25/100)))
	})

	ginkgo.It("gives two concurrent sliced pods disjoint CU masks", func() {
		skipWithoutPlugin(mock)
		if gpu.Count < 2 {
			ginkgo.Skip("the GPU is not shared")
		}
		names := []string{"amd-disjoint-a", "amd-disjoint-b"}
		for _, name := range names {
			pod := newCmdPod(name, gpus(corev1.ResourceList{
				"amd.com/gpumem":   resource.MustParse("1024"),
				"amd.com/gpucores": resource.MustParse("25"),
			}), map[string]string{"amd.com/use-gpu-uuid": gpu.ID}, printEnv+hipProbeCmd(256, 0)+" && exec sleep 600")
			pod.Spec.TerminationGracePeriodSeconds = new(int64)
			create(pod)
		}

		masks := make([]map[int]struct{}, len(names))
		want := int(gpu.Devcore) * 25 / 100
		for i, name := range names {
			waitFor(name, corev1.PodRunning)
			var probe hipProbe
			gomega.Eventually(func() (err error) {
				probe, err = parseHipProbe(logs(name))
				return err
			}, 2*time.Minute, 3*time.Second).Should(gomega.Succeed())
			gomega.Expect(probe.Kernel).To(gomega.Equal(1), "the kernel must run on the GPU")

			var err error
			masks[i], err = parseCUMask(logs(name))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(len(masks[i])).To(gomega.BeNumerically(">=", want))
			gomega.Expect(len(masks[i])).To(gomega.BeNumerically("<=", want+1))
		}
		// A finished pod frees its CUs, so the masks only compare while both run.
		for _, name := range names {
			gomega.Expect(phaseOf(name)).To(gomega.Equal(corev1.PodRunning))
		}
		gomega.Expect(cuMaskOverlap(masks[0], masks[1])).To(gomega.BeZero(), "both slices of GPU %s hold the same CUs", gpu.ID)
	})

	// allocation waits for the scheduler to write the pod's device allocation and returns one entry per device.
	allocation := func(name string) []allocated {
		var out []allocated
		gomega.Eventually(func() string {
			p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			return p.Annotations[allocatedAnnotation]
		}, 2*time.Minute, 2*time.Second).ShouldNot(gomega.BeEmpty(), "pod %s was never allocated", name)
		p, err := clientSet.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		out, err = parseAllocation(p.Annotations[allocatedAnnotation])
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		return out
	}
	numaOf := func(uuid string) int {
		for _, d := range all {
			if d.ID == uuid {
				return d.Numa
			}
		}
		return -2
	}

	ginkgo.It("records the requested memory and cores in the allocation", func() {
		create(newPod("amd-alloc", gpus(corev1.ResourceList{
			"amd.com/gpumem":   resource.MustParse("1000"),
			"amd.com/gpucores": resource.MustParse("25"),
		}), nil))
		got := allocation("amd-alloc")
		gomega.Expect(got).To(gomega.HaveLen(1))
		gomega.Expect(got[0].Mem).To(gomega.BeEquivalentTo(1000))
		// the allocation counts CUs: 25% of the GPU, rounded up to whole WGPs on RDNA
		want := int64(gpu.Devcore) * 25 / 100
		gomega.Expect(got[0].Cores).To(gomega.BeNumerically(">=", want))
		gomega.Expect(got[0].Cores).To(gomega.BeNumerically("<=", want+1))
	})

	ginkgo.It("converts gpumem-percentage into memory in the allocation", func() {
		create(newPod("amd-alloc-pct", gpus(corev1.ResourceList{"amd.com/gpumem-percentage": resource.MustParse("50")}), nil))
		got := allocation("amd-alloc-pct")
		gomega.Expect(got).To(gomega.HaveLen(1))
		gomega.Expect(got[0].Mem).To(gomega.BeEquivalentTo(gpu.Devmem * 50 / 100))
	})

	ginkgo.It("gives a two-GPU request two different GPUs", func() {
		if len(all) < 2 {
			ginkgo.Skip("the node registered fewer than two GPUs")
		}
		create(newPod("amd-two", corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}, nil))
		got := allocation("amd-two")
		gomega.Expect(got).To(gomega.HaveLen(2))
		gomega.Expect(got[0].UUID).NotTo(gomega.Equal(got[1].UUID))
	})

	ginkgo.It("keeps numa-bind GPUs on one NUMA node", func() {
		perNuma := map[int]int{}
		for _, d := range all {
			perNuma[d.Numa]++
		}
		if len(perNuma) < 2 {
			ginkgo.Skip("the node registered GPUs on fewer than two NUMA nodes")
		}
		create(newPod("amd-numa", corev1.ResourceList{"amd.com/gpu": resource.MustParse("2")}, map[string]string{"amd.com/numa-bind": "true"}))
		got := allocation("amd-numa")
		gomega.Expect(got).To(gomega.HaveLen(2))
		gomega.Expect(numaOf(got[0].UUID)).To(gomega.Equal(numaOf(got[1].UUID)))
	})

	ginkgo.It("leaves a pod pending that wants more memory than the GPU has", func() {
		create(newPod("amd-too-big", gpus(corev1.ResourceList{"amd.com/gpumem": *resource.NewQuantity(int64(gpu.Devmem)+1, resource.DecimalSI)}), nil))
		stuckWith("amd-too-big", "CardInsufficientMemory")
	})

	ginkgo.It("leaves a pod pending that asks for a GPU type nothing has", func() {
		create(newPod("amd-wrong-type", gpus(nil), map[string]string{"amd.com/use-gputype": "no-such-gpu"}))
		stuckWith("amd-wrong-type", "CardTypeMismatch")
	})

	ginkgo.It("leaves a pod pending that excludes every GPU by UUID", func() {
		ids := make([]string, 0, len(all))
		for _, d := range all {
			ids = append(ids, d.ID)
		}
		create(newPod("amd-no-uuid", gpus(nil), map[string]string{"amd.com/nouse-gpu-uuid": strings.Join(ids, ",")}))
		stuckWith("amd-no-uuid", "CardUuidMismatch")
	})
})

// skipWithoutPlugin skips specs that read what amd-device-plugin injects into a running container.
func skipWithoutPlugin(mock bool) {
	if mock {
		ginkgo.Skip("AMD_E2E_MOCK: no amd-device-plugin to inject the container environment")
	}
}

// allocated is one device of a pod's hami.io/amd-devices-allocated annotation.
type allocated struct {
	UUID  string
	Mem   int64
	Cores int64
}

// parseAllocation reads the first container of "uuid,type,mem,cores:uuid,...;" annotations.
func parseAllocation(raw string) ([]allocated, error) {
	var out []allocated
	for dev := range strings.SplitSeq(strings.SplitN(raw, ";", 2)[0], ":") {
		if dev == "" {
			continue
		}
		f := strings.Split(dev, ",")
		if len(f) < 4 {
			return nil, fmt.Errorf("device %q in %q has fewer than four fields", dev, raw)
		}
		var a allocated
		a.UUID = f[0]
		if _, err := fmt.Sscan(f[2], &a.Mem); err != nil {
			return nil, err
		}
		if _, err := fmt.Sscan(f[3], &a.Cores); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// hipError_t values the specs check.
const (
	hipSuccess          = 0
	hipErrorOutOfMemory = 2
)

// hipProbeCmd builds and runs a HIP program that allocates holdMiB (0 means 80%
// of the memory HIP reports), then moreMiB while still holding it, and checks
// the values a kernel computed on the GPU.
func hipProbeCmd(holdMiB, moreMiB int64) string {
	return fmt.Sprintf(`cat <<'EOF' > /tmp/probe.cpp
#include <hip/hip_runtime.h>
#include <cstdio>

__global__ void square(int *p) {
    int i = blockIdx.x * blockDim.x + threadIdx.x;
    p[i] = i * i;
}

int main() {
    size_t avail = 0, total = 0, hold = %dULL << 20, more = %dULL << 20;
    if (hipMemGetInfo(&avail, &total) != hipSuccess) total = 0;
    if (hold == 0) hold = total / 5 * 4;
    int *a = nullptr, *b = nullptr;
    int holdRC = hipMalloc((void **)&a, hold);
    int moreRC = hipMalloc((void **)&b, more);
    static int out[1024];
    int kernel = 0;
    if (holdRC == hipSuccess) {
        square<<<16, 64>>>(a);
        kernel = hipMemcpy(out, a, sizeof(out), hipMemcpyDeviceToHost) == hipSuccess;
        for (int i = 0; i < 1024; i++) kernel = kernel && out[i] == i * i;
    }
    printf("PROBE total=%%zu hold=%%d more=%%d kernel=%%d\n", total, holdRC, moreRC, kernel);
}
EOF
hipcc --offload-arch=native /tmp/probe.cpp -o /tmp/probe && /tmp/probe`, holdMiB, moreMiB)
}

// hipProbe is what hipProbeCmd prints: the memory HIP reports, the return codes
// of both allocations, and 1 when the kernel computed the right values.
type hipProbe struct {
	Total              int64
	Hold, More, Kernel int
}

func parseHipProbe(out string) (hipProbe, error) {
	var p hipProbe
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "PROBE ") {
			continue
		}
		_, err := fmt.Sscanf(line, "PROBE total=%d hold=%d more=%d kernel=%d", &p.Total, &p.Hold, &p.More, &p.Kernel)
		return p, err
	}
	return p, fmt.Errorf("no probe result in %q", out)
}

// parseCUMask reads the CUs of device 0 from the HSA_CU_MASK line of a pod log,
// such as "HSA_CU_MASK=0:0-3,8".
func parseCUMask(out string) (map[int]struct{}, error) {
	for line := range strings.SplitSeq(out, "\n") {
		list, ok := strings.CutPrefix(line, "HSA_CU_MASK=0:")
		if !ok {
			continue
		}
		cus := make(map[int]struct{})
		for part := range strings.SplitSeq(list, ",") {
			first, last, isRange := strings.Cut(part, "-")
			if !isRange {
				last = first
			}
			from, err := strconv.Atoi(first)
			if err != nil {
				return nil, err
			}
			to, err := strconv.Atoi(last)
			if err != nil {
				return nil, err
			}
			if to < from {
				return nil, fmt.Errorf("CU range %q runs backwards", part)
			}
			for cu := from; cu <= to; cu++ {
				cus[cu] = struct{}{}
			}
		}
		return cus, nil
	}
	return nil, fmt.Errorf("no HSA_CU_MASK for device 0 in %q", out)
}

func cuMaskOverlap(a, b map[int]struct{}) int {
	n := 0
	for cu := range a {
		if _, ok := b[cu]; ok {
			n++
		}
	}
	return n
}

var memoryScalingFlag = regexp.MustCompile(`-device_memory_scaling[= ](\S+)`)

// memoryScaling returns the factor amd-device-plugin multiplies the registered
// memory with, read from the arguments of its pod among the pods of the node.
func memoryScaling(pods []corev1.Pod) float64 {
	for _, pod := range pods {
		for _, c := range pod.Spec.Containers {
			m := memoryScalingFlag.FindStringSubmatch(strings.Join(append(slices.Clone(c.Command), c.Args...), " "))
			if m == nil {
				continue
			}
			if scale, err := strconv.ParseFloat(m[1], 64); err == nil && scale > 0 {
				return scale
			}
		}
	}
	return 1
}
