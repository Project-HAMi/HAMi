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
package device

import (
	"bytes"
	"math/bits"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

type MockDevices struct {
	resourceNames ResourceNames
}

func (m *MockDevices) CommonWord() string {
	return "mock"
}

func (m *MockDevices) MutateAdmission(ctr *corev1.Container, pod *corev1.Pod) (bool, error) {
	return true, nil
}

func (m *MockDevices) CheckHealth(devType string, n *corev1.Node) (bool, bool) {
	return true, true
}

func (m *MockDevices) NodeCleanUp(nn string) error {
	return nil
}

func (m *MockDevices) GetResourceNames() ResourceNames {
	return m.resourceNames
}

func (m *MockDevices) GetNodeDevices(n corev1.Node) ([]*DeviceInfo, error) {
	return []*DeviceInfo{}, nil
}

func (m *MockDevices) LockNode(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (m *MockDevices) ReleaseNodeLock(n *corev1.Node, p *corev1.Pod) error {
	return nil
}

func (m *MockDevices) GenerateResourceRequests(ctr *corev1.Container) (ContainerDeviceRequest, error) {
	return ContainerDeviceRequest{}, nil
}

func (m *MockDevices) PatchAnnotations(pod *corev1.Pod, annoinput *map[string]string, pd PodDevices) map[string]string {
	return map[string]string{}
}

func (m *MockDevices) ScoreNode(node *corev1.Node, podDevices PodSingleDevice, previous []*DeviceUsage, policy string) float32 {
	return 1.0
}

func (m *MockDevices) AddResourceUsage(pod *corev1.Pod, n *DeviceUsage, ctr *ContainerDevice) error {
	return nil
}

func (m *MockDevices) Fit(devices []*DeviceUsage, request ContainerDeviceRequest, pod *corev1.Pod, nodeInfo *NodeInfo, allocated *PodDevices) (bool, map[string]ContainerDevices, string) {
	return true, nil, ""
}

type PodDeviceInfo struct {
	Usedmem   int
	Usedcores int
}

type TestPodDevices map[string]map[string][]PodDeviceInfo

func initTest() {
	// The quota manager is shared, so a previous test may have left entries.
	NewQuotaManager().Reset()
	DevicesMap = make(map[string]Devices)
	DevicesMap["NVIDIA"] = &MockDevices{
		resourceNames: ResourceNames{
			ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName:   "nvidia.com/gpucore",
		},
	}
}

// initScaledTest adds a backend that records memory at 256 MiB per unit, like
// Cambricon.
func initScaledTest() {
	initTest()
	DevicesMap["MLU"] = &MockDevices{
		resourceNames: ResourceNames{
			ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
			ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
			MemoryFactor:       256,
		},
	}
}

func TestNewQuotaManagerSingleton(t *testing.T) {
	var wg sync.WaitGroup
	var managers [2]*QuotaManager

	wg.Add(2)
	go func() {
		managers[0] = NewQuotaManager()
		wg.Done()
	}()
	go func() {
		managers[1] = NewQuotaManager()
		wg.Done()
	}()
	wg.Wait()

	if managers[0] != managers[1] {
		t.Error("NewQuotaManager should return the same instance (singleton)")
	}
}

func TestHypotheticalQuotaIsIsolatedToTheCaller(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "hypo-ns"
	memName := "nvidia.com/gpumem"
	qm.Quotas[ns] = &DeviceQuota{
		memName: &Quota{Used: 0, Limit: 100, LimitSet: true},
	}
	t.Cleanup(func() { delete(qm.Quotas, ns) })
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, UID: "hypo-pod"}}

	hypo := qm.OpenHypothetical(pod)
	hypo.Add(pod, PodDevices{"NVIDIA": {{{Usedmem: 60}}}})

	if qm.FitQuotaForPod(pod, 50, 0, "NVIDIA") {
		t.Fatal("a simulated pod must see the simulated usage")
	}
	if !qm.FitQuotaForPod(pod.DeepCopy(), 50, 0, "NVIDIA") {
		t.Fatal("any other pod object must keep reading live usage")
	}
	hypo.Close()
	if !qm.FitQuotaForPod(pod, 50, 0, "NVIDIA") {
		t.Fatal("closing the simulation must drop its usage")
	}
}

// nsPod returns a pod in ns that no scoped quota matches by its fields alone.
func nsPod(ns string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "fit", Namespace: ns}}
}

func TestFitQuota(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "testns"
	deviceName := "NVIDIA"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	qm.Quotas[ns] = &DeviceQuota{
		memName:  &Quota{Used: 1000, Limit: 2000, LimitSet: true},
		coreName: &Quota{Used: 200, Limit: 400, LimitSet: true},
	}

	// Should fit
	if !qm.FitQuotaForPod(nsPod(ns), 500, 100, deviceName) {
		t.Error("FitQuotaForPod should return true when within limits")
	}
	// Should not fit memory
	if qm.FitQuotaForPod(nsPod(ns), 1500, 100, deviceName) {
		t.Error("FitQuotaForPod should return false when memory exceeds limit")
	}
	// Should not fit core
	if qm.FitQuotaForPod(nsPod(ns), 500, 300, deviceName) {
		t.Error("FitQuotaForPod should return false when core exceeds limit")
	}
	// Should fit if namespace not present
	if !qm.FitQuotaForPod(nsPod("otherns"), 1500, 100, deviceName) {
		t.Error("FitQuotaForPod should return true if namespace not present")
	}
	// Should fit if device not present
	if !qm.FitQuotaForPod(nsPod(ns), 1000, 100, "unknown-device") {
		t.Error("FitQuotaForPod should return true if device not present")
	}
}

func TestFitQuotaExplicitZeroBlocks(t *testing.T) {
	initTest()
	qm := &QuotaManager{Quotas: make(map[string]*DeviceQuota)}
	ns := "team-zero"
	memName := "nvidia.com/gpumem"

	// An operator sets a ResourceQuota of "0" to block all GPU memory in the namespace.
	rq := &corev1.ResourceQuota{}
	rq.Namespace = ns
	rq.Spec.Hard = corev1.ResourceList{
		corev1.ResourceName("limits." + memName): *resource.NewQuantity(0, resource.DecimalSI),
	}
	qm.AddQuota(rq)

	// The explicit zero must block any positive request, not be read as "unlimited".
	if qm.FitQuotaForPod(nsPod(ns), 500, 0, "NVIDIA") {
		t.Error(`FitQuotaForPod admitted a 500 request under limits.nvidia.com/gpumem: "0"; an explicit zero quota must block`)
	}
}

// Usage can be above a limit, for example after the limit is lowered. A pod
// that asks for no cores must not be refused by the core quota then.
func TestFitQuotaZeroCoreRequest(t *testing.T) {
	const (
		dev = "NVIDIA"
		ns  = "zero-cores"
	)
	for _, tt := range []struct {
		name      string
		mem       Quota
		cores     Quota
		simulated int64
		memreq    int64
		coresreq  int64
		want      bool
	}{
		{name: "no cores, usage over the limit", cores: Quota{Used: 80, Limit: 50}, memreq: 100, want: true},
		{name: "one core, usage over the limit", cores: Quota{Used: 80, Limit: 50}, memreq: 100, coresreq: 1},
		{name: "one core, quota used up", cores: Quota{Used: 50, Limit: 50}, memreq: 100, coresreq: 1},
		{name: "one core, limit of 0", memreq: 100, coresreq: 1},
		{name: "no cores, simulated usage goes over the limit", cores: Quota{Used: 30, Limit: 50}, simulated: 30, memreq: 100, want: true},
		{name: "one core, simulated usage goes over the limit", cores: Quota{Used: 30, Limit: 50}, simulated: 30, memreq: 100, coresreq: 1},
		{name: "no cores, memory over the limit", mem: Quota{Used: 950}, cores: Quota{Used: 80, Limit: 50}, memreq: 100},
		{name: "no memory amount, memory usage over the limit", mem: Quota{Used: 1100}, cores: Quota{Limit: 50}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			initTest()
			qm := NewQuotaManager()
			t.Cleanup(qm.Reset)
			tt.mem.Limit, tt.mem.LimitSet, tt.cores.LimitSet = 1000, true, true
			qm.Quotas[ns] = &DeviceQuota{
				"nvidia.com/gpumem":  &tt.mem,
				"nvidia.com/gpucore": &tt.cores,
			}
			pod := nsPod(ns)
			if tt.simulated > 0 {
				hypo := qm.OpenHypothetical(pod)
				defer hypo.Close()
				hypo.Add(pod, PodDevices{dev: {{{Usedcores: tt.simulated}}}})
			}
			if got := qm.FitQuotaForPod(pod, tt.memreq, tt.coresreq, dev); got != tt.want {
				t.Errorf("FitQuotaForPod() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFitQuotaUsesScaledLimit(t *testing.T) {
	initScaledTest()
	qm := NewQuotaManager()
	ns := "team-scaled-fit"
	memName := "cambricon.com/mlu.smlu.vmemory"

	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "scaled", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(100, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(rq)

	// 100 units are 25600 MiB, and requests arrive already scaled
	// Should fit at the scaled limit
	if !qm.FitQuotaForPod(nsPod(ns), 25600, 0, "MLU") {
		t.Error("FitQuotaForPod should return true when memory equals the scaled limit")
	}
	// Should not fit above the scaled limit
	if qm.FitQuotaForPod(nsPod(ns), 25601, 0, "MLU") {
		t.Error("FitQuotaForPod should return false when memory exceeds the scaled limit")
	}
}

func TestAddUsageAndRmUsage(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "testns"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}
	podDev := PodDevices{
		"NVIDIA": PodSingleDevice{
			[]ContainerDevice{
				{
					Idx:       0,
					UUID:      "GPU0",
					Usedmem:   1000,
					Usedcores: 100,
				},
			},
		},
	}

	qm.Quotas[ns] = &DeviceQuota{}
	qm.AddUsage(pod, podDev)

	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	if (*qm.Quotas[ns])[memName].Used != 1000 {
		t.Errorf("AddUsage: expected Used memory 1000, got %d", (*qm.Quotas[ns])[memName].Used)
	}
	if (*qm.Quotas[ns])[coreName].Used != 100 {
		t.Errorf("AddUsage: expected Used core 100, got %d", (*qm.Quotas[ns])[coreName].Used)
	}

	qm.RmUsage(pod, podDev)
	if _, ok := qm.Quotas[ns]; ok {
		t.Errorf("RmUsage: expected namespace without usage or limits to be dropped, got %+v", *qm.Quotas[ns])
	}

	// remove more than tracked: Used must not go below zero
	qm.RmUsage(pod, podDev)
	qm.AddUsage(pod, podDev)
	if (*qm.Quotas[ns])[memName].Used != 1000 {
		t.Errorf("RmUsage: expected Used memory 1000 after removing more than tracked, got %d", (*qm.Quotas[ns])[memName].Used)
	}
	if (*qm.Quotas[ns])[coreName].Used != 100 {
		t.Errorf("RmUsage: expected Used core 100 after removing more than tracked, got %d", (*qm.Quotas[ns])[coreName].Used)
	}
	qm.RmUsage(pod, podDev)
}

// A namespace gets an entry when its first device pod is counted, quota or
// not. Once its pods and quotas are gone the entry must go too, or Quotas and
// the quota metrics keep every namespace that ever ran a device pod.
func TestIdleNamespaceIsDropped(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	qm.Reset()
	t.Cleanup(qm.Reset)
	memName := "nvidia.com/gpumem"
	podDev := PodDevices{"NVIDIA": PodSingleDevice{{{UUID: "GPU0", Usedmem: 1000, Usedcores: 10}}}}
	newQuota := func(ns string) *corev1.ResourceQuota {
		return &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "gpu", Namespace: ns},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(5000, resource.DecimalSI),
			}},
		}
	}

	t.Run("no quota", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ci-1", Name: "p"}}
		qm.AddUsage(pod, podDev)
		qm.RmUsage(pod, podDev)
		if _, ok := qm.GetResourceQuota()["ci-1"]; ok {
			t.Errorf("namespace without quota still tracked after its last pod: %+v", *qm.Quotas["ci-1"])
		}
	})

	t.Run("quota deleted before the pod", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ci-2", Name: "p"}}
		quota := newQuota("ci-2")
		qm.AddQuota(quota)
		qm.AddUsage(pod, podDev)
		qm.DelQuota(quota)
		if got := (*qm.Quotas["ci-2"])[memName]; got == nil || got.Used != 1000 || got.LimitSet {
			t.Fatalf("expected usage 1000 without a limit while the pod runs, got %+v", got)
		}
		qm.RmUsage(pod, podDev)
		if _, ok := qm.GetResourceQuota()["ci-2"]; ok {
			t.Errorf("namespace still tracked after its quota and pod are gone: %+v", *qm.Quotas["ci-2"])
		}
	})

	t.Run("pod deleted before the quota", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ci-3", Name: "p"}}
		quota := newQuota("ci-3")
		qm.AddQuota(quota)
		qm.AddUsage(pod, podDev)
		qm.RmUsage(pod, podDev)
		got := (*qm.Quotas["ci-3"])[memName]
		if got == nil || got.Used != 0 || !got.LimitSet || got.Limit != 5000 {
			t.Fatalf("expected the quota limit to stay with no usage, got %+v", got)
		}
		if qm.FitQuotaForPod(pod, 6000, 0, "NVIDIA") {
			t.Errorf("quota of 5000 admitted a request of 6000 after the namespace went idle")
		}
		qm.DelQuota(quota)
		if _, ok := qm.GetResourceQuota()["ci-3"]; ok {
			t.Errorf("namespace still tracked after its pod and quota are gone: %+v", *qm.Quotas["ci-3"])
		}
	})
}

func TestIsManagedQuota(t *testing.T) {
	initTest()
	if !IsManagedQuota("nvidia.com/gpumem") {
		t.Error("IsManagedQuota should return true for managed memory quota")
	}
	if !IsManagedQuota("nvidia.com/gpucore") {
		t.Error("IsManagedQuota should return true for managed core quota")
	}
	if IsManagedQuota("other-resource") {
		t.Error("IsManagedQuota should return false for unmanaged quota")
	}
}

func TestAddQuotaAndDelQuota(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "testns"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	rq := &corev1.ResourceQuota{}
	rq.Namespace = ns
	rq.Spec.Hard = corev1.ResourceList{
		corev1.ResourceName("limits." + memName):  *resource.NewQuantity(100, resource.DecimalSI),
		corev1.ResourceName("limits." + coreName): *resource.NewQuantity(10, resource.DecimalSI),
	}

	qm.AddQuota(rq)
	if (*qm.Quotas[ns])[memName].Limit != 100 {
		t.Errorf("AddQuota: expected memory limit 100, got %d", (*qm.Quotas[ns])[memName].Limit)
	}
	if (*qm.Quotas[ns])[coreName].Limit != 10 {
		t.Errorf("AddQuota: expected core limit 10, got %d", (*qm.Quotas[ns])[coreName].Limit)
	}

	qm.DelQuota(rq)
	if _, ok := qm.Quotas[ns]; ok {
		t.Errorf("DelQuota: expected namespace without usage or limits to be dropped, got %+v", *qm.Quotas[ns])
	}
}

func TestAddQuotaScalesMemoryLimit(t *testing.T) {
	initScaledTest()
	qm := NewQuotaManager()
	ns := "team-scaled-limit"
	memName := "cambricon.com/mlu.smlu.vmemory"
	coreName := "cambricon.com/mlu.smlu.vcore"
	nvMemName := "nvidia.com/gpumem"

	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "scaled", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):   *resource.NewQuantity(100, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName):  *resource.NewQuantity(50, resource.DecimalSI),
				corev1.ResourceName("limits." + nvMemName): *resource.NewQuantity(2000, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(rq)

	// Used is recorded after memoryFactor, so the limit is stored the same way
	if got := (*qm.Quotas[ns])[memName].Limit; got != 100*256 {
		t.Errorf("expected memory limit %d, got %d", 100*256, got)
	}
	if got := (*qm.Quotas[ns])[coreName].Limit; got != 50 {
		t.Errorf("expected core limit 50 (cores are not scaled), got %d", got)
	}
	if got := (*qm.Quotas[ns])[nvMemName].Limit; got != 2000 {
		t.Errorf("expected memory limit 2000 for a backend without memoryFactor, got %d", got)
	}
}

func TestAddQuotaIgnoresOverflowingLimit(t *testing.T) {
	initScaledTest()
	var buf bytes.Buffer
	klog.SetOutput(&buf)
	klog.LogToStderr(false)
	defer klog.LogToStderr(true)

	ns := "team-overflow-limit"
	memName := "cambricon.com/mlu.smlu.vmemory"
	qm := NewQuotaManager()
	t.Cleanup(func() { delete(qm.Quotas, ns) })

	quotaWith := func(mem int64) *corev1.ResourceQuota {
		return &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(mem, resource.DecimalSI),
			}},
		}
	}
	const msg = "quota limit overflows int64 after applying memory factor"

	// A limit that overflows int64 once scaled is ignored and logged.
	old := quotaWith(40000000000000000)
	qm.AddQuota(old)
	if dq := qm.Quotas[ns]; dq != nil {
		if q := (*dq)[memName]; q != nil && q.LimitSet {
			t.Errorf("expected no memory limit, got %d", q.Limit)
		}
	}
	if !strings.Contains(buf.String(), msg) {
		t.Errorf("AddQuota did not log the overflowing limit")
	}

	// A status-only update keeps the same limits and does not log again.
	buf.Reset()
	statusOnly := old.DeepCopy()
	statusOnly.Status.Used = corev1.ResourceList{corev1.ResourceName("limits." + memName): resource.MustParse("1")}
	qm.UpdateQuota(old, statusOnly)
	if strings.Contains(buf.String(), msg) {
		t.Errorf("a status-only update logged the overflow again")
	}

	// Changing the limits logs again.
	buf.Reset()
	qm.UpdateQuota(statusOnly, quotaWith(50000000000000000))
	if !strings.Contains(buf.String(), msg) {
		t.Errorf("an update that changes the limits did not log the overflow")
	}
}

func TestUpdateQuotaScalesMemoryLimit(t *testing.T) {
	initScaledTest()
	ns := "update-scaled"
	memName := "cambricon.com/mlu.smlu.vmemory"
	qm := NewQuotaManager()
	t.Cleanup(func() { delete(qm.Quotas, ns) })

	quotaWith := func(mem int64) *corev1.ResourceQuota {
		return &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns},
			Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(mem, resource.DecimalSI),
			}},
		}
	}

	old := quotaWith(100)
	qm.AddQuota(old)

	// Raising the limit scales the new value too.
	qm.UpdateQuota(old, quotaWith(200))
	if got := (*qm.Quotas[ns])[memName].Limit; got != 200*256 {
		t.Errorf("memory limit = %d, want %d", got, 200*256)
	}

	// Deleting the quota releases the scaled limit.
	qm.DelQuota(quotaWith(200))
	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("namespace without usage or limits still tracked after delete: %+v", *dq)
	}

	// Updating a limit to one that overflows int64 once scaled drops it.
	qm.AddQuota(old)
	qm.UpdateQuota(old, quotaWith(40000000000000000))
	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("namespace without usage or limits still tracked once the scaled limit overflows: %+v", *dq)
	}
}

func TestDelQuotaNonLimitsKey(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "testns"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-with-limits", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):  *resource.NewQuantity(100, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName): *resource.NewQuantity(10, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(rq)
	t.Cleanup(func() { qm.DelQuota(rq) })

	// Quota with non-limits keys (including 7-character prefix key).
	unrelatedQuota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-without-limits", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("requests." + memName): *resource.NewQuantity(50, resource.DecimalSI),
				corev1.ResourceName("0123456" + memName):   *resource.NewQuantity(50, resource.DecimalSI),
			},
		},
	}

	// DelQuota on non-limits keys should NOT reset active quota limits.
	qm.DelQuota(unrelatedQuota)
	if (*qm.Quotas[ns])[memName].Limit != 100 {
		t.Errorf("DelQuota: expected memory limit 100 after deleting non-limits quota, got %d", (*qm.Quotas[ns])[memName].Limit)
	}
}

// A ResourceQuota update must never leave the limits zeroed, even briefly.
// FitQuotaForPod reads a zero limit as no limit, so a check landing mid-update would
// be waved through. The kube quota controller rewrites status.used on every pod
// event, so updates arrive exactly when pods are being scheduled.
func TestUpdateQuotaKeepsLimitEnforced(t *testing.T) {
	initTest()
	ns := "update-window"
	qm := NewQuotaManager()
	t.Cleanup(func() { delete(qm.Quotas, ns) })

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits.nvidia.com/gpumem"): *resource.NewQuantity(1000, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(quota)
	// The namespace is already at its limit, so every answer below must be false.
	(*qm.Quotas[ns])["nvidia.com/gpumem"].Used = 1000

	var wrongAdmits int64
	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				qm.UpdateQuota(quota, quota)
			}
		}
	})

	wg.Go(func() {
		for range 50000 {
			if qm.FitQuotaForPod(nsPod(ns), 1, 0, "NVIDIA") {
				atomic.AddInt64(&wrongAdmits, 1)
			}
		}
		close(stop)
	})

	wg.Wait()
	if wrongAdmits > 0 {
		t.Errorf("quota went unenforced for %d checks while updates were in flight", wrongAdmits)
	}
}

func TestUpdateQuota(t *testing.T) {
	initTest()
	ns := "update-apply"
	qm := NewQuotaManager()
	t.Cleanup(func() { delete(qm.Quotas, ns) })

	quotaWith := func(mem, core int64) *corev1.ResourceQuota {
		hard := corev1.ResourceList{}
		if mem > 0 {
			hard["limits.nvidia.com/gpumem"] = *resource.NewQuantity(mem, resource.DecimalSI)
		}
		if core > 0 {
			hard["limits.nvidia.com/gpucore"] = *resource.NewQuantity(core, resource.DecimalSI)
		}
		return &corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns},
			Spec:       corev1.ResourceQuotaSpec{Hard: hard},
		}
	}

	old := quotaWith(1000, 100)
	qm.AddQuota(old)

	// Raising the memory limit and dropping the core one entirely.
	qm.UpdateQuota(old, quotaWith(2000, 0))

	if got := (*qm.Quotas[ns])["nvidia.com/gpumem"].Limit; got != 2000 {
		t.Errorf("memory limit = %d, want 2000", got)
	}
	// A key the new quota no longer carries is released, not left at its old value.
	if got := (*qm.Quotas[ns])["nvidia.com/gpucore"]; got != nil {
		t.Errorf("core limit = %+v, want the unused entry dropped now that the new quota drops it", got)
	}

	// Usage already recorded survives an update.
	(*qm.Quotas[ns])["nvidia.com/gpumem"].Used = 500
	qm.UpdateQuota(quotaWith(2000, 0), quotaWith(3000, 0))
	if got := (*qm.Quotas[ns])["nvidia.com/gpumem"].Used; got != 500 {
		t.Errorf("used = %d, want 500 preserved across the update", got)
	}
	if got := (*qm.Quotas[ns])["nvidia.com/gpumem"].Limit; got != 3000 {
		t.Errorf("memory limit = %d, want 3000", got)
	}
}

func TestReplaceUsage(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "replacens"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}

	oldDev := PodDevices{
		"NVIDIA": PodSingleDevice{
			[]ContainerDevice{
				{Idx: 0, UUID: "GPU0", Usedmem: 1000, Usedcores: 100},
			},
		},
	}

	newDev := PodDevices{
		"NVIDIA": PodSingleDevice{
			[]ContainerDevice{
				{Idx: 0, UUID: "GPU0", Usedmem: 2000, Usedcores: 200},
			},
		},
	}

	qm.Quotas[ns] = &DeviceQuota{}
	qm.AddUsage(pod, oldDev)

	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	if got := (*qm.Quotas[ns])[memName].Used; got != 1000 {
		t.Fatalf("AddUsage: expected Used memory 1000, got %d", got)
	}

	qm.ReplaceUsage(pod, oldDev, newDev)

	if got := (*qm.Quotas[ns])[memName].Used; got != 2000 {
		t.Errorf("ReplaceUsage: expected Used memory 2000, got %d", got)
	}
	if got := (*qm.Quotas[ns])[coreName].Used; got != 200 {
		t.Errorf("ReplaceUsage: expected Used core 200, got %d", got)
	}

	// Replacing empty devices should be a no-op
	qm.ReplaceUsage(pod, PodDevices{}, PodDevices{})
	if got := (*qm.Quotas[ns])[memName].Used; got != 2000 {
		t.Errorf("ReplaceUsage with empty devices modified used memory: got %d", got)
	}
}

func TestGetResourceQuota(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "copyns"

	qm.Quotas[ns] = &DeviceQuota{
		"nvidia.com/gpumem":  &Quota{Used: 500, Limit: 1000, LimitSet: true},
		"nvidia.com/gpucore": &Quota{Used: 50, Limit: 100, LimitSet: true},
	}

	copyMap := qm.GetResourceQuota()

	if _, ok := copyMap[ns]; !ok {
		t.Fatalf("GetResourceQuota: namespace %s missing from copied map", ns)
	}

	memQuota, ok := (*copyMap[ns])["nvidia.com/gpumem"]
	if !ok || memQuota.Used != 500 || memQuota.Limit != 1000 || !memQuota.LimitSet {
		t.Errorf("GetResourceQuota: invalid memory quota copy: %+v", memQuota)
	}

	// Mutate the returned copy to verify deep-copy isolation
	memQuota.Used = 9999
	memQuota.Limit = 8888

	originalMem := (*qm.Quotas[ns])["nvidia.com/gpumem"]
	if originalMem.Used != 500 || originalMem.Limit != 1000 {
		t.Errorf("GetResourceQuota: mutating copied quota affected internal state: %+v", originalMem)
	}
}

func TestMultipleResourceQuotasEnforceMinLimit(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "team-multi-quota"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	strict := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "strict", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):  *resource.NewQuantity(1000, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName): *resource.NewQuantity(50, resource.DecimalSI),
			},
		},
	}

	loose := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "loose", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):  *resource.NewQuantity(5000, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName): *resource.NewQuantity(200, resource.DecimalSI),
			},
		},
	}

	// Add loose first, then strict
	qm.AddQuota(loose)
	if got := (*qm.Quotas[ns])[memName].Limit; got != 5000 {
		t.Fatalf("expected memory limit 5000, got %d", got)
	}

	qm.AddQuota(strict)
	// Strictest limit (minimum) must be enforced
	if got := (*qm.Quotas[ns])[memName].Limit; got != 1000 {
		t.Errorf("expected memory limit 1000 (min of 1000, 5000), got %d", got)
	}
	if got := (*qm.Quotas[ns])[coreName].Limit; got != 50 {
		t.Errorf("expected core limit 50 (min of 50, 200), got %d", got)
	}

	// Deleting strict quota should raise limit back to loose quota
	qm.DelQuota(strict)
	if got := (*qm.Quotas[ns])[memName].Limit; got != 5000 {
		t.Errorf("expected memory limit 5000 after deleting strict, got %d", got)
	}
	if got := (*qm.Quotas[ns])[coreName].Limit; got != 200 {
		t.Errorf("expected core limit 200 after deleting strict, got %d", got)
	}

	// Deleting loose quota should clear limit, and with no usage the entry
	qm.DelQuota(loose)
	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("expected no entry after deleting all quotas with no usage, got %+v", *dq)
	}
}

func TestDelQuotaWithStaleSpec(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "team-stale-del"
	memName := "nvidia.com/gpumem"

	rq := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-stale", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(2000, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(rq)

	// Delete event carries an empty Spec.Hard
	staleDel := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "quota-stale", Namespace: ns},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{}},
	}
	qm.DelQuota(staleDel)

	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("expected no entry after deleting quota with empty spec, got %+v", *dq)
	}
}

func TestUnrelatedQuotaLeavesNoEntry(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "team-unrelated"

	unrelated := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-only", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("requests.cpu"):    *resource.NewQuantity(4, resource.DecimalSI),
				corev1.ResourceName("requests.memory"): *resource.NewQuantity(1024, resource.BinarySI),
			},
		},
	}

	qm.AddQuota(unrelated)
	if qm.objectLimits[ns] != nil {
		t.Errorf("expected no objectLimits map for quota without managed keys, got: %+v", qm.objectLimits[ns])
	}
}

func TestScopedQuotaIgnored(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "team-scoped-quota"
	memName := "nvidia.com/gpumem"
	coreName := "nvidia.com/gpucore"

	unscoped := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "unscoped-baseline", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):  *resource.NewQuantity(2000, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName): *resource.NewQuantity(100, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(unscoped)
	if got := (*qm.Quotas[ns])[memName].Limit; got != 2000 {
		t.Fatalf("expected memory limit 2000, got %d", got)
	}

	// Scoped quota with BestEffort scope and explicit 0 limits should be ignored
	// so it does not clamp non-best-effort pods in the namespace.
	scopedBestEffort := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "scoped-besteffort", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			Scopes: []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeBestEffort},
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName):  *resource.NewQuantity(0, resource.DecimalSI),
				corev1.ResourceName("limits." + coreName): *resource.NewQuantity(0, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(scopedBestEffort)

	// Memory limit must remain at unscoped quota's value (2000), not clamped to 0
	if got := (*qm.Quotas[ns])[memName].Limit; got != 2000 {
		t.Errorf("expected memory limit 2000 to remain, but scoped quota clamped it to %d", got)
	}
	if got := (*qm.Quotas[ns])[coreName].Limit; got != 100 {
		t.Errorf("expected core limit 100 to remain, but scoped quota clamped it to %d", got)
	}

	// Scoped quota with ScopeSelector should also be ignored
	scopedSelector := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "scoped-selector", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			ScopeSelector: &corev1.ScopeSelector{
				MatchExpressions: []corev1.ScopedResourceSelectorRequirement{
					{
						ScopeName: corev1.ResourceQuotaScopePriorityClass,
						Operator:  corev1.ScopeSelectorOpIn,
						Values:    []string{"low-priority"},
					},
				},
			},
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(500, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(scopedSelector)

	if got := (*qm.Quotas[ns])[memName].Limit; got != 2000 {
		t.Errorf("expected memory limit 2000 to remain, but scoped selector quota clamped it to %d", got)
	}

	// Deleting scoped quotas should have no adverse effect
	qm.DelQuota(scopedBestEffort)
	qm.DelQuota(scopedSelector)
	if got := (*qm.Quotas[ns])[memName].Limit; got != 2000 {
		t.Errorf("expected memory limit 2000 after deleting scoped quotas, got %d", got)
	}

	// Deleting the unscoped quota leaves no entry, as nothing uses it
	qm.DelQuota(unscoped)
	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("expected no entry after deleting unscoped quota, got %+v", *dq)
	}
}

func TestEmptyScopeSelectorTreatedAsUnscoped(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	ns := "team-empty-selector"
	memName := "nvidia.com/gpumem"

	// A ResourceQuota with a non-nil ScopeSelector that has empty MatchExpressions
	// and no Scopes should be treated as unscoped and enforced.
	emptySelectorQuota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "empty-selector", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{
			ScopeSelector: &corev1.ScopeSelector{
				MatchExpressions: []corev1.ScopedResourceSelectorRequirement{},
			},
			Hard: corev1.ResourceList{
				corev1.ResourceName("limits." + memName): *resource.NewQuantity(1500, resource.DecimalSI),
			},
		},
	}
	qm.AddQuota(emptySelectorQuota)

	if got := (*qm.Quotas[ns])[memName].Limit; got != 1500 {
		t.Fatalf("expected memory limit 1500 for quota with empty ScopeSelector, got %d", got)
	}
	if !(*qm.Quotas[ns])[memName].LimitSet {
		t.Fatalf("expected LimitSet true for quota with empty ScopeSelector")
	}

	qm.DelQuota(emptySelectorQuota)
	if dq := qm.Quotas[ns]; dq != nil {
		t.Errorf("expected no entry after deleting quota with empty ScopeSelector, got %+v", *dq)
	}
}

func TestFitPodQuota(t *testing.T) {
	initTest()
	qm := NewQuotaManager()
	const dev = "NVIDIA"
	sidecar := corev1.ContainerRestartPolicyAlways
	for _, tt := range []struct {
		name      string
		init      []corev1.Container
		allocated PodDevices
		tentative ContainerDevices
		candidate ContainerDevice
		want      bool
	}{
		{name: "candidate_exact", candidate: ContainerDevice{Usedmem: 8192}, want: true},
		{name: "candidate_over", candidate: ContainerDevice{Usedmem: 8193}},
		{name: "earlier_container_counts", allocated: PodDevices{dev: {{{Usedmem: 4096}}}}, candidate: ContainerDevice{Usedmem: 4097}},
		{name: "tentative_counts", tentative: ContainerDevices{{Usedmem: 4096}}, candidate: ContainerDevice{Usedmem: 4097}},
		{name: "other_device_type_ignored", allocated: PodDevices{"MLU": {{{Usedmem: 8192}}}}, candidate: ContainerDevice{Usedmem: 8192}, want: true},
		{name: "app_reuses_init_peak", init: []corev1.Container{{Name: "init"}}, allocated: PodDevices{dev: {{{Usedmem: 8192}}}}, candidate: ContainerDevice{Usedmem: 8192}, want: true},
		{name: "sidecar_runs_with_app", init: []corev1.Container{{Name: "sidecar", RestartPolicy: &sidecar}}, allocated: PodDevices{dev: {{{Usedmem: 4096}}}}, candidate: ContainerDevice{Usedmem: 4097}},
		{name: "cores_over", tentative: ContainerDevices{{Usedcores: 60}}, candidate: ContainerDevice{Usedcores: 41}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: t.Name()}, Spec: corev1.PodSpec{InitContainers: tt.init}}
			qm.Quotas[pod.Namespace] = &DeviceQuota{
				"nvidia.com/gpumem":  &Quota{Limit: 8192, LimitSet: true},
				"nvidia.com/gpucore": &Quota{Limit: 100, LimitSet: true},
			}
			t.Cleanup(func() { delete(qm.Quotas, pod.Namespace) })
			// Spare capacity detects appends that write past the caller's slice.
			tentative := append(append(ContainerDevices{}, tt.tentative...), ContainerDevice{UUID: "sentinel"})[:len(tt.tentative)]
			allocatedLen := len(tt.allocated[dev])

			if got := FitPodQuota(pod, &tt.allocated, dev, tentative, tt.candidate); got != tt.want {
				t.Errorf("FitPodQuota() = %v, want %v", got, tt.want)
			}
			if tentative[:cap(tentative)][len(tentative)].UUID != "sentinel" {
				t.Error("FitPodQuota wrote into the tentative slice")
			}
			if len(tt.allocated[dev]) != allocatedLen {
				t.Error("FitPodQuota changed the allocated devices")
			}
		})
	}
	if !FitPodQuota(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "no-quota"}}, nil, dev, nil, ContainerDevice{Usedmem: 1 << 30}) {
		t.Error("FitPodQuota should fit when the namespace has no quota")
	}
}

type binaryMemoryDevice struct{ *MockDevices }

func (*binaryMemoryDevice) MemoryQuotaMiB(quantity resource.Quantity) (int64, bool) {
	bytes, ok := quantity.AsInt64()
	return bytes / (1 << 20), ok
}

func TestBinaryMemoryQuotaOptIn(t *testing.T) {
	old := DevicesMap
	t.Cleanup(func() { DevicesMap = old })
	initScaledTest()
	DevicesMap["binary"] = &binaryMemoryDevice{&MockDevices{resourceNames: ResourceNames{
		ResourceMemoryName: "example.com/memory", MemoryFactor: 1024,
	}}}
	limits := managedLimits(&corev1.ResourceQuota{Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
		"requests.example.com/memory":             resource.MustParse("1Gi"),
		"requests.cambricon.com/mlu.smlu.vmemory": resource.MustParse("1Gi"),
	}}}, false)
	if limits["example.com/memory"] != 1024 || limits["cambricon.com/mlu.smlu.vmemory"] != 256<<30 {
		t.Fatalf("unexpected memory limits: %v", limits)
	}
}

func TestPodQuotaUsageWithContainerSlot(t *testing.T) {
	initTest()
	const dev = "NVIDIA"
	always := corev1.ContainerRestartPolicyAlways
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "slot-ns"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{Name: "sidecar", RestartPolicy: &always},
				{Name: "init-1"},
			},
			Containers: []corev1.Container{{Name: "app-0"}},
		},
	}
	// Slot 1 (init-1) is cleared while being refitted onto GPU-b (shared with app-0).
	allocated := PodDevices{dev: {
		{{UUID: "GPU-a", Usedmem: 4000, Usedcores: 10}},
		nil,
		{{UUID: "GPU-b", Usedmem: 4000, Usedcores: 10}},
	}}
	candidate := ContainerDevice{UUID: "GPU-b", Usedmem: 4000, Usedcores: 10}

	release := WithQuotaContainerSlot(pod, 1)
	defer release()

	// At slot 1 (init-1 on GPU-b), init-1 and app-0 collapse to max(4000, 4000) = 4000
	// on GPU-b plus sidecar (4000) on GPU-a = 8000.
	mem, core := PodQuotaUsage(pod, &allocated, dev, nil, candidate)
	if mem != 8000 || core != 20 {
		t.Fatalf("PodQuotaUsage with container slot 1 = (%d, %d), want (8000, 20)", mem, core)
	}
	if allocated[dev][1] != nil {
		t.Fatal("PodQuotaUsage mutated allocated slice")
	}

	// Unrelated pod pointers are unaffected and append candidate as an app slot (4000+4000 on GPU-b -> 12000).
	otherPod := pod.DeepCopy()
	otherMem, otherCore := PodQuotaUsage(otherPod, &allocated, dev, nil, candidate)
	if otherMem != 12000 || otherCore != 30 {
		t.Fatalf("otherPod unexpectedly saw pod's slot: got (%d, %d), want (12000, 30)", otherMem, otherCore)
	}

	release()
	if GetLocalCache().slotN.Load() != 0 {
		t.Fatalf("slotN = %d after release, want 0", GetLocalCache().slotN.Load())
	}
	// Releasing twice is idempotent and must not underflow slotN.
	release()
	if GetLocalCache().slotN.Load() != 0 {
		t.Fatalf("slotN = %d after duplicate release, want 0", GetLocalCache().slotN.Load())
	}
}

type coreMaskMockDevices struct{ *MockDevices }

func (*coreMaskMockDevices) AccumulateCores(used, allocated int64) int64 { return used | allocated }

func (*coreMaskMockDevices) CountAllocatedCores(allocated int64) int64 {
	return int64(bits.OnesCount64(uint64(allocated)))
}

func TestPodQuotaUsageCoreMaskAccounting(t *testing.T) {
	oldDevices := DevicesMap
	t.Cleanup(func() { DevicesMap = oldDevices })

	const dev = "AWSNeuron"
	DevicesMap = map[string]Devices{
		dev: &coreMaskMockDevices{&MockDevices{resourceNames: ResourceNames{
			ResourceCoreName: "aws.amazon.com/neuroncore",
		}}},
	}

	qm := NewQuotaManager()
	for _, tt := range []struct {
		name      string
		init      []corev1.Container
		allocated PodDevices
		tentative ContainerDevices
		candidate ContainerDevice
		limit     int64
		wantCores int64
		wantFit   bool
	}{
		{
			name:      "high bitmask counts set bits not mask value",
			candidate: ContainerDevice{UUID: "dev-0", Usedcores: 0b1100},
			limit:     2,
			wantCores: 2,
			wantFit:   true,
		},
		{
			name:      "high bitmask over limit rejected",
			candidate: ContainerDevice{UUID: "dev-0", Usedcores: 0b1110},
			limit:     2,
			wantCores: 3,
			wantFit:   false,
		},
		{
			name:      "multi-device bitmasks summed by popcount",
			tentative: ContainerDevices{{UUID: "dev-0", Usedcores: 0b1100}},
			candidate: ContainerDevice{UUID: "dev-1", Usedcores: 0b0111},
			limit:     5,
			wantCores: 5,
			wantFit:   true,
		},
		{
			name:      "init and app sharing same core bit count once",
			init:      []corev1.Container{{Name: "init"}},
			allocated: PodDevices{dev: {{{UUID: "dev-0", Usedcores: 0b0001}}}},
			candidate: ContainerDevice{UUID: "dev-0", Usedcores: 0b0001},
			limit:     1,
			wantCores: 1,
			wantFit:   true,
		},
		{
			name:      "init and app on distinct core bits count union",
			init:      []corev1.Container{{Name: "init"}},
			allocated: PodDevices{dev: {{{UUID: "dev-0", Usedcores: 0b0001}}}},
			candidate: ContainerDevice{UUID: "dev-0", Usedcores: 0b0010},
			limit:     1,
			wantCores: 2,
			wantFit:   false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: t.Name()},
				Spec:       corev1.PodSpec{InitContainers: tt.init},
			}
			qm.Quotas[pod.Namespace] = &DeviceQuota{
				"aws.amazon.com/neuroncore": &Quota{Limit: tt.limit, LimitSet: true},
			}
			t.Cleanup(func() { delete(qm.Quotas, pod.Namespace) })

			_, gotCores := PodQuotaUsage(pod, &tt.allocated, dev, tt.tentative, tt.candidate)
			if gotCores != tt.wantCores {
				t.Fatalf("PodQuotaUsage() cores = %d, want %d", gotCores, tt.wantCores)
			}
			if gotFit := FitPodQuota(pod, &tt.allocated, dev, tt.tentative, tt.candidate); gotFit != tt.wantFit {
				t.Fatalf("FitPodQuota() = %v, want %v", gotFit, tt.wantFit)
			}
		})
	}
}
