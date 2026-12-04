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

	// A dead gRPC endpoint answers nothing, so only local-origin failures identify it.
	if !outlierDetection.GetSplitExternalLocalOriginErrors() {
		t.Error("splitExternalLocalOriginErrors must be true so connection failures are counted as local-origin")
	}
	if got := outlierDetection.GetConsecutiveLocalOriginFailures().GetValue(); got != 1 {
		t.Errorf("consecutiveLocalOriginFailures = %d, want 1", got)
	}
	// A single unhealthy request must not eject a healthy EPP.
	if got := outlierDetection.GetConsecutive_5XxErrors().GetValue(); got != 5 {
		t.Errorf("consecutive5xxErrors = %d, want 5", got)
	}
	if got := outlierDetection.GetInterval().AsDuration(); got != 5*time.Second {
		t.Errorf("interval = %v, want 5s", got)
	}
	if got := outlierDetection.GetBaseEjectionTime().AsDuration(); got != 10*time.Second {
		t.Errorf("baseEjectionTime = %v, want 10s", got)
	}
	// The EPP is typically a single replica and fail-open, so ejecting it entirely
	// is the point: the request then fails locally instead of streaming to a dead pod.
	if got := outlierDetection.GetMaxEjectionPercent(); got != 100 {
		t.Errorf("maxEjectionPercent = %d, want 100", got)
	}

	// Outlier detection alone does not notice a stopped node, where the stream goes
	// quiet instead of being refused.
	connectionPool := dr.Spec.GetTrafficPolicy().GetConnectionPool()
	if connectionPool == nil {
		t.Fatal("scheduler DestinationRule must configure the connection pool, otherwise a silent endpoint is never treated as failing")
	}
	if got := connectionPool.GetTcp().GetConnectTimeout().AsDuration(); got != time.Second {
		t.Errorf("connectTimeout = %v, want 1s", got)
	}
	if got := connectionPool.GetHttp().GetMaxRequestsPerConnection(); got != 1 {
		t.Errorf("maxRequestsPerConnection = %d, want 1", got)
	}

	// The policy only takes effect if it lands on the cluster the gateway uses for ext_proc.
	if want := "qwen-epp-service.prod.svc.cluster.local"; dr.Spec.GetHost() != want {
		t.Errorf("host = %q, want %q", dr.Spec.GetHost(), want)
	}
}

func TestSchedulerDestinationRuleKeptWithoutTLS(t *testing.T) {
	// Outlier detection and the connection pool are not TLS settings. When TLS is
	// disabled the rule must still be created, with the TLS block omitted, or the
	// gateway loses endpoint exclusion entirely.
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
	if dr.Spec.GetTrafficPolicy().GetConnectionPool() == nil {
		t.Error("connection pool settings must be present even when TLS is disabled")
	}
	if want := "qwen-epp-service.prod.svc.cluster.local"; dr.Spec.GetHost() != want {
		t.Errorf("host = %q, want %q", dr.Spec.GetHost(), want)
	}
}

func TestWorkloadDestinationRuleKeepsAllEndpoints(t *testing.T) {
	// Only the scheduler cluster carries ext_proc traffic. Ejecting model server
	// endpoints would change inference load balancing and is out of scope here.
	dr := (&LLMISVCReconciler{}).expectedIstioDestinationRuleForWorkload(t.Context(), newTestSchedulerLLMInferenceService())

	if outlierDetection := dr.Spec.GetTrafficPolicy().GetOutlierDetection(); outlierDetection != nil {
		t.Errorf("workload DestinationRule must not configure outlier detection, got %v", outlierDetection)
	}
}

func TestSchedulerDestinationRuleOutlierDetectionDriftIsReconciled(t *testing.T) {
	// A DestinationRule that lost the policy must compare unequal, otherwise the
	// shared Reconciliation predicate skips the update and the policy never
	// survives an operator or manual change.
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
