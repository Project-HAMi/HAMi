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

package nvidia

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	nv "github.com/Project-HAMi/HAMi/pkg/device/nvidia"
	"github.com/Project-HAMi/HAMi/pkg/device/remotegpu"
)

// The probes read /metrics with a timeout of one second, and a scrape asks for
// both the Lupine label and the registered devices.
func TestScrapeDoesNotWaitForASlowAPIServer(t *testing.T) {
	answers := make(chan *corev1.Node)
	l := newListerForHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer := <-answers
		if answer == nil {
			w.WriteHeader(http.StatusForbidden)
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(func() { close(answers) })
	node := func(gpu string, labels map[string]string) *corev1.Node {
		return &corev1.Node{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
			ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: labels, Annotations: map[string]string{
				nv.RegisterAnnos: device.MarshalNodeDevices([]*device.DeviceInfo{cgroupDeviceInfo(gpu, nv.CgroupMode, nil)}),
			}},
		}
	}
	scrape := func() (bool, map[string]*device.DeviceInfo, error) {
		t.Helper()
		start := time.Now()
		on := l.OnLupineServer(context.Background())
		devices, err := l.registeredDevices()
		assert.Assert(t, time.Since(start) < 900*time.Millisecond, "took %s", time.Since(start))
		return on, devices, err
	}
	expire := func() {
		l.lupineAt = time.Time{}
		l.node.mutex.Lock()
		defer l.node.mutex.Unlock()
		l.node.readAt = time.Time{}
	}

	_, _, err := scrape()
	assert.ErrorContains(t, err, "takes too long")
	// eventually answers the reads until a scrape sees the answer.
	eventually := func(answer *corev1.Node, want func(on bool, devices map[string]*device.DeviceInfo) bool) {
		t.Helper()
		for range 100 {
			select {
			case answers <- answer:
			case <-time.After(10 * time.Millisecond):
			}
			l.lupineAt = time.Time{}
			if on, devices, err := scrape(); err == nil && want(on, devices) {
				return
			}
		}
		t.Fatal("the late answer is not used")
	}
	eventually(node(testGPU, map[string]string{remotegpu.LupineServerLabel: ""}), func(on bool, devices map[string]*device.DeviceInfo) bool {
		return on && devices[testGPU] != nil
	})

	expire()
	on, devices, err := scrape()
	assert.ErrorContains(t, err, "takes too long")
	assert.Assert(t, on && devices[testGPU] != nil, "the last known node serves while the API server is slow")
	answers <- nil
	for range 100 {
		l.node.mutex.Lock()
		reading := l.node.reading
		l.node.mutex.Unlock()
		if reading == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	on, devices, err = scrape()
	assert.ErrorContains(t, err, "failed to get node")
	assert.Assert(t, on && devices[testGPU] != nil, "the last known node serves while the API server refuses")
	assert.Assert(t, l.node.reading == nil, "the lookups of a scrape share the failed read")
	_, err = l.UnknownProcessCounts()
	assert.ErrorContains(t, err, "failed to get node")
	assert.ErrorContains(t, err, "pod inventory not synchronized", "the last known devices are still counted")

	l.node.started = time.Time{}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	assert.Assert(t, l.OnLupineServer(cancelled))
	assert.Assert(t, time.Since(start) < nodeWait/2, "a cancelled caller waited %s", time.Since(start))
	eventually(node(secondGPU, nil), func(on bool, devices map[string]*device.DeviceInfo) bool {
		return !on && devices[secondGPU] != nil
	})
}
