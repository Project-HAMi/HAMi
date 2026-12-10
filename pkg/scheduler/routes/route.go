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

package routes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/julienschmidt/httprouter"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/scheduler"
)

const maxRequestSize = 1024 * 1024 // 1MB limit

func checkBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		http.Error(w, "Please send a request body", 400)
		return false
	}
	return true
}

func writeResponse(w http.ResponseWriter, code int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if _, err := w.Write(body); err != nil {
		klog.ErrorS(err, "Failed to write response")
	}
}

func PredicateRoute(s *scheduler.Scheduler) httprouter.Handle {
	klog.Infoln("Initializing Predicate Route")
	return func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		klog.V(5).Infoln("Entering Predicate Route handler")
		if !checkBody(w, r) {
			return
		}

		var buf bytes.Buffer
		// Limit the body size to prevent deep nesting/resource exhaustion attacks
		limitedReader := io.LimitReader(r.Body, maxRequestSize)
		body := io.TeeReader(limitedReader, &buf)

		var extenderArgs extenderv1.ExtenderArgs
		var extenderFilterResult *extenderv1.ExtenderFilterResult

		if err := json.NewDecoder(body).Decode(&extenderArgs); err != nil {
			klog.ErrorS(err, "Failed to decode extender arguments")
			extenderFilterResult = &extenderv1.ExtenderFilterResult{
				Error: err.Error(),
			}
		} else if extenderArgs.Pod == nil {
			err := fmt.Errorf("extender args missing pod")
			klog.ErrorS(err, "Rejecting filter request with no pod")
			extenderFilterResult = &extenderv1.ExtenderFilterResult{
				Error: err.Error(),
			}
		} else {
			synced := s.WaitForCacheSync(r.Context())
			if !synced {
				// Poll may return false when context is cancelled
				err := fmt.Errorf("context cancelled")
				klog.ErrorS(err, "Cache not synced, cannot proceed with filtering")
				extenderFilterResult = &extenderv1.ExtenderFilterResult{
					Error: err.Error(),
				}
			} else {
				extenderFilterResult, err = s.Filter(extenderArgs)
				if err != nil {
					klog.ErrorS(err, "Filter error for pod", "pod", extenderArgs.Pod.Name)
					extenderFilterResult = &extenderv1.ExtenderFilterResult{
						Error: err.Error(),
					}
				}
			}
		}

		if resultBody, err := json.Marshal(extenderFilterResult); err != nil {
			klog.ErrorS(err, "Failed to marshal extender filter result", "result", extenderFilterResult)
			extenderFilterResult = &extenderv1.ExtenderFilterResult{
				Error: fmt.Sprintf("Failed to marshal extender filter result: %s", err.Error()),
			}
			resultBody, _ = json.Marshal(extenderFilterResult)
			// Note: write error in this fallback path is not explicitly tested
			// as it requires both a marshal failure and a write failure.
			writeResponse(w, http.StatusInternalServerError, resultBody)
		} else {
			writeResponse(w, http.StatusOK, resultBody)
		}
	}
}

func Bind(s *scheduler.Scheduler) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		klog.V(5).Infoln("Entering Bind handler")
		var buf bytes.Buffer
		if !checkBody(w, r) {
			return
		}
		// Limit the body size to prevent deep nesting/resource exhaustion attacks
		limitedReader := io.LimitReader(r.Body, maxRequestSize)
		body := io.TeeReader(limitedReader, &buf)
		var extenderBindingArgs extenderv1.ExtenderBindingArgs
		var extenderBindingResult *extenderv1.ExtenderBindingResult

		if err := json.NewDecoder(body).Decode(&extenderBindingArgs); err != nil {
			klog.ErrorS(err, "Failed to decode extender binding arguments")
			extenderBindingResult = &extenderv1.ExtenderBindingResult{
				Error: err.Error(),
			}
		} else {
			extenderBindingResult, err = s.BindWithContext(r.Context(), extenderBindingArgs)
			if err != nil {
				klog.ErrorS(err, "Bind error for pod", "pod", extenderBindingArgs.PodName)
				extenderBindingResult = &extenderv1.ExtenderBindingResult{
					Error: err.Error(),
				}
			}
		}

		if response, err := json.Marshal(extenderBindingResult); err != nil {
			klog.ErrorS(err, "Failed to marshal binding result", "result", extenderBindingResult)
			extenderBindingResult = &extenderv1.ExtenderBindingResult{
				Error: fmt.Sprintf("Failed to marshal binding result: %s", err.Error()),
			}
			response, _ := json.Marshal(extenderBindingResult)
			// Note: write error in this fallback path is not explicitly tested
			// as it requires both a marshal failure and a write failure.
			writeResponse(w, http.StatusInternalServerError, response)
		} else {
			klog.V(5).InfoS("Returning bind response", "result", extenderBindingResult)
			writeResponse(w, http.StatusOK, response)
		}
	}
}

// PreemptRoute serves the preempt verb of the scheduler extender, which
// kube-scheduler calls during preemption once preemptVerb is set in the extender configuration.
func PreemptRoute(s *scheduler.Scheduler) httprouter.Handle {
	klog.Infoln("Initializing Preempt Route")
	return func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		klog.V(5).Infoln("Entering Preempt Route handler")
		if !checkBody(w, r) {
			return
		}
		// Limit the body size to prevent deep nesting/resource exhaustion attacks.
		// The limit matches /filter and /bind. HAMi schedules with
		// nodeCacheCapable: true, where a request carries pod UIDs only.
		body := io.LimitReader(r.Body, maxRequestSize)
		var extenderPreemptionArgs extenderv1.ExtenderPreemptionArgs
		if err := json.NewDecoder(body).Decode(&extenderPreemptionArgs); err != nil {
			klog.ErrorS(err, "Failed to decode extender preemption arguments")
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if extenderPreemptionArgs.Pod == nil {
			err := fmt.Errorf("extender preemption args missing pod")
			klog.ErrorS(err, "Rejecting preempt request with no pod")
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !s.WaitForCacheSync(r.Context()) {
			// Poll may return false when context is cancelled
			err := fmt.Errorf("context cancelled")
			klog.ErrorS(err, "Cache not synced, cannot proceed with preemption")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		extenderPreemptionResult, err := s.Preempt(extenderPreemptionArgs)
		if err != nil {
			klog.ErrorS(err, "Preempt error for pod", "pod", extenderPreemptionArgs.Pod.Name)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		resultBody, err := json.Marshal(extenderPreemptionResult)
		if err != nil {
			klog.ErrorS(err, "Failed to marshal extender preemption result", "result", extenderPreemptionResult)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeResponse(w, http.StatusOK, resultBody)
	}
}

func WebHookRoute() httprouter.Handle {
	h, err := scheduler.NewWebHook()
	if err != nil {
		klog.ErrorS(err, "Failed to create new webhook")
	}
	return func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		klog.V(5).Infof("Handling webhook request on %s", r.URL.Path)
		h.ServeHTTP(w, r)
	}
}

func HealthzRoute() httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		klog.V(5).Infoln("Health check endpoint hit")
		w.WriteHeader(http.StatusOK)
	}
}

func ReadyzRoute(s *scheduler.Scheduler) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, p httprouter.Params) {
		klog.V(5).Infoln("Readiness check endpoint hit")

		if s.GetLeaderManager().IsLeader() {
			klog.V(5).Infoln("Scheduler extender is leader")
		} else {
			klog.V(3).Infoln("Scheduler extender has not become leader yet")
		}
		w.WriteHeader(http.StatusOK)
	}
}

// bearerToken extracts the token from a "Authorization: Bearer <token>"
// header, or "" if the header is absent or malformed.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, prefix) {
		return ""
	}
	return strings.TrimPrefix(auth, prefix)
}

// NumaRefit handles device-plugin requests to move a pending allocation onto
// kubelet's NUMA-restricted device set. See issue #2080.
func NumaRefit(s *scheduler.Scheduler) httprouter.Handle {
	klog.Infoln("Initializing NumaRefit Route")
	return func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		if !checkBody(w, r) {
			return
		}

		// Limit the body size to prevent deep nesting/resource exhaustion attacks
		body := io.LimitReader(r.Body, maxRequestSize)

		var response device.NumaRefitResponse
		var request device.NumaRefitRequest
		if err := json.NewDecoder(body).Decode(&request); err != nil {
			klog.ErrorS(err, "Failed to decode NUMA refit request")
			response = device.NumaRefitResponse{FailureReason: err.Error()}
		} else if !s.WaitForCacheSync(r.Context()) {
			// Poll may return false when context is cancelled
			err := fmt.Errorf("context cancelled")
			klog.ErrorS(err, "Cache not synced, cannot refit")
			response = device.NumaRefitResponse{FailureReason: err.Error()}
		} else {
			response = s.RefitNumaAllocation(r.Context(), request, bearerToken(r))
		}

		resultBody, err := json.Marshal(response)
		if err != nil {
			klog.ErrorS(err, "Failed to marshal NUMA refit response", "response", response)
			resultBody, _ = json.Marshal(device.NumaRefitResponse{FailureReason: err.Error()})
			writeResponse(w, http.StatusInternalServerError, resultBody)
			return
		}
		writeResponse(w, http.StatusOK, resultBody)
	}
}
