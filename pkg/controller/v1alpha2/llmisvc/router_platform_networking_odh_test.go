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

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"knative.dev/pkg/network"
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

	portSettings := dr.Spec.GetTrafficPolicy().GetPortLevelSettings()
	if len(portSettings) != 1 {
		t.Fatalf("expected 1 port-level setting, got %d", len(portSettings))
	}
	ps := portSettings[0]

	if got := ps.GetPort().GetNumber(); got != uint32(defaultSchedulerGRPCPort) {
		t.Errorf("port = %d, want %d", got, defaultSchedulerGRPCPort)
	}

	outlierDetection := ps.GetOutlierDetection()
	if outlierDetection == nil {
		t.Fatal("scheduler DestinationRule must configure outlier detection on the EPP port, otherwise a terminated EPP endpoint keeps receiving ext_proc calls")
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

	if ps.GetTls() == nil {
		t.Error("TLS settings must be present on the EPP port when TLS is enabled")
	}

	// Top-level TrafficPolicy must not carry outlier detection or TLS (scoped to port).
	if dr.Spec.GetTrafficPolicy().GetOutlierDetection() != nil {
		t.Error("top-level outlier detection must be nil; policy should be scoped to the EPP port")
	}
	if dr.Spec.GetTrafficPolicy().GetTls() != nil {
		t.Error("top-level TLS must be nil; policy should be scoped to the EPP port")
	}

	if want := network.GetServiceHostname("qwen-epp-service", "prod"); dr.Spec.GetHost() != want {
		t.Errorf("host = %q, want %q", dr.Spec.GetHost(), want)
	}
}

func TestSchedulerDestinationRuleKeptWithoutTLS(t *testing.T) {
	dr, err := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForScheduler(t.Context(), newTestSchedulerLLMInferenceService(), false)
	if err != nil {
		t.Fatalf("expectedIstioDestinationRuleForScheduler() error = %v", err)
	}

	portSettings := dr.Spec.GetTrafficPolicy().GetPortLevelSettings()
	if len(portSettings) != 1 {
		t.Fatalf("expected 1 port-level setting, got %d", len(portSettings))
	}
	ps := portSettings[0]

	if ps.GetTls() != nil {
		t.Errorf("TLS settings must be omitted on the EPP port when TLS is disabled, got %v", ps.GetTls())
	}
	if ps.GetOutlierDetection() == nil {
		t.Error("outlier detection must be present on the EPP port even when TLS is disabled")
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
	current.Spec.TrafficPolicy.PortLevelSettings = nil

	if semanticDestinationRuleIsEqual(expected, current) {
		t.Fatal("scheduler DestinationRule without port-level outlier detection compared equal to the expected one; reconcile would not restore the policy")
	}
}
