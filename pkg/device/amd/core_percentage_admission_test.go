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

package amd

import (
	"testing"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestCoreOnlyAdmission(t *testing.T) {
	dev := InitAMDGPUDevice(AMDConfig{ResourceCountName: "amd.com/gpu", ResourceCoreName: "amd.com/gpu-core-pct"})
	for _, tc := range []struct {
		name, cores string
		invalid     bool
	}{
		{name: "valid", cores: "50"},
		{name: "invalid", cores: "101", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctr := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu-core-pct": resource.MustParse(tc.cores),
			}}}
			found, err := dev.MutateAdmission(ctr, &corev1.Pod{})
			if tc.invalid {
				// On master admission adds this count; use the same resulting
				// container to verify that the scheduler rejects it.
				if _, ok := ctr.Resources.Limits["amd.com/gpu"]; !ok {
					ctr.Resources.Limits["amd.com/gpu"] = resource.MustParse("1")
				}
				_, schedulerErr := dev.GenerateResourceRequests(ctr)
				assert.ErrorContains(t, schedulerErr, "core percentage request")
				assert.ErrorContains(t, err, "must be an integer percentage between 1 and 100")
				return
			}
			assert.NilError(t, err)
			assert.Assert(t, found)
			count := ctr.Resources.Limits["amd.com/gpu"]
			assert.Equal(t, count.String(), "1")
			req, err := dev.GenerateResourceRequests(ctr)
			assert.NilError(t, err)
			assert.Equal(t, req.Nums, int64(1))
			assert.Equal(t, req.Coresreq, int64(50))
		})
	}
}
