//go:build distro

/*
Copyright 2026 The KServe Authors.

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

package llmisvc

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/network"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
)

func newTestSchedulerLLMInferenceService() *v1alpha2.LLMInferenceService {
	return &v1alpha2.LLMInferenceService{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: "prod"},
		Spec: v1alpha2.LLMInferenceServiceSpec{
			Router: &v1alpha2.RouterSpec{
				Scheduler: &v1alpha2.SchedulerSpec{},
			},
		},
	}
}

func TestSchedulerDestinationRuleAppliesOutlierDetection(t *testing.T) {
	llmSvc := newTestSchedulerLLMInferenceService()

	dr, err := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForScheduler(t.Context(), llmSvc, true)
	if err != nil {
		t.Fatalf("expectedIstioDestinationRuleForScheduler() error = %v", err)
	}

	outlierDetection := dr.Spec.GetTrafficPolicy().GetOutlierDetection()
	if outlierDetection == nil {
		t.Fatal("scheduler DestinationRule must configure outlier detection, otherwise a terminated EPP endpoint keeps receiving ext_proc calls")
	}

	if !outlierDetection.GetSplitExternalLocalOriginErrors() {
		t.Error("splitExternalLocalOriginErrors must be true so connection failures are counted as local-origin")
	}
	if got := outlierDetection.GetConsecutiveLocalOriginFailures().GetValue(); got != 1 {
		t.Errorf("consecutiveLocalOriginFailures = %d, want 1", got)
	}
	if got := outlierDetection.GetConsecutive_5XxErrors().GetValue(); got != 5 {
		t.Errorf("consecutive5xxErrors = %d, want 5", got)
	}
	if got := outlierDetection.GetInterval().AsDuration(); got != 5*time.Second {
		t.Errorf("interval = %v, want 5s", got)
	}
	if got := outlierDetection.GetBaseEjectionTime().AsDuration(); got != 10*time.Second {
		t.Errorf("baseEjectionTime = %v, want 10s", got)
	}
	// Inline pool defaults to FailOpen, so maxEjectionPercent should be 100.
	if got := outlierDetection.GetMaxEjectionPercent(); got != 100 {
		t.Errorf("maxEjectionPercent = %d, want 100 (FailOpen pool)", got)
	}

	// TLS stays at the top level; port-level settings do not inherit it.
	if tls := dr.Spec.GetTrafficPolicy().GetTls(); tls == nil {
		t.Error("TLS settings must be present on the scheduler DestinationRule when TLS is enabled")
	}

	// The policy only takes effect if it lands on the cluster the gateway uses for ext_proc.
	if want := network.GetServiceHostname("qwen-epp-service", "prod"); dr.Spec.GetHost() != want {
		t.Errorf("host = %q, want %q", dr.Spec.GetHost(), want)
	}
}

func TestSchedulerDestinationRuleKeptWithoutTLS(t *testing.T) {
	dr, err := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForScheduler(t.Context(), newTestSchedulerLLMInferenceService(), false)
	if err != nil {
		t.Fatalf("expectedIstioDestinationRuleForScheduler() error = %v", err)
	}

	if tls := dr.Spec.GetTrafficPolicy().GetTls(); tls != nil {
		t.Errorf("TLS settings must be omitted when TLS is disabled, got %v", tls)
	}
	if dr.Spec.GetTrafficPolicy().GetOutlierDetection() == nil {
		t.Error("outlier detection must be present even when TLS is disabled")
	}
	if want := network.GetServiceHostname("qwen-epp-service", "prod"); dr.Spec.GetHost() != want {
		t.Errorf("host = %q, want %q", dr.Spec.GetHost(), want)
	}
}

func TestSchedulerDestinationRuleFailClosePool(t *testing.T) {
	// A FailClose pool must cap ejection at 50% to avoid ejecting the sole
	// endpoint, which would reject every request for the ejection window.
	od := newSchedulerOutlierDetection(false)
	if got := od.GetMaxEjectionPercent(); got != 50 {
		t.Errorf("maxEjectionPercent = %d, want 50 (FailClose pool)", got)
	}
}

func TestWorkloadDestinationRuleKeepsAllEndpoints(t *testing.T) {
	dr := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForWorkload(t.Context(), newTestSchedulerLLMInferenceService())

	if outlierDetection := dr.Spec.GetTrafficPolicy().GetOutlierDetection(); outlierDetection != nil {
		t.Errorf("workload DestinationRule must not configure outlier detection, got %v", outlierDetection)
	}
}

func TestSchedulerDestinationRuleOutlierDetectionDriftIsReconciled(t *testing.T) {
	expected, err := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForScheduler(t.Context(), newTestSchedulerLLMInferenceService(), true)
	if err != nil {
		t.Fatalf("expectedIstioDestinationRuleForScheduler() error = %v", err)
	}

	current := expected.DeepCopy()
	current.Spec.TrafficPolicy.OutlierDetection = nil

	if semanticDestinationRuleIsEqual(expected, current) {
		t.Fatal("scheduler DestinationRule without outlier detection compared equal to the expected one; reconcile would not restore the policy")
	}
}
