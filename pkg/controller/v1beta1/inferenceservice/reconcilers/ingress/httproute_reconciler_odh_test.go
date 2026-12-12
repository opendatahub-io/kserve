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

package ingress

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kserve/kserve/pkg/apis/serving/v1beta1"
	"github.com/kserve/kserve/pkg/constants"
)

func TestGatewayAPIPreservesBlockedPredictorStatus(t *testing.T) {
	newISVC := func() *v1beta1.InferenceService {
		isvc := &v1beta1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: "blocked", Namespace: "default"}}
		isvc.Status.InitializeConditions()
		isvc.Status.MarkBlockedPredictor("Unschedulable", "50% of nodes unavailable: %s")
		return isvc
	}
	assertConditions := func(t *testing.T, isvc *v1beta1.InferenceService, ingressReason, ingressMessage string) {
		t.Helper()
		for _, conditionType := range []apis.ConditionType{v1beta1.PredictorReady, apis.ConditionReady} {
			condition := isvc.Status.GetCondition(conditionType)
			if condition == nil || condition.Status != corev1.ConditionFalse || condition.Reason != "Unschedulable" || condition.Message != "50% of nodes unavailable: %s" {
				t.Fatalf("%s = %+v; want blocked predictor diagnostic", conditionType, condition)
			}
		}
		ingress := isvc.Status.GetCondition(v1beta1.IngressReady)
		if ingress == nil || ingress.Status != corev1.ConditionFalse || ingress.Reason != ingressReason || ingress.Message != ingressMessage {
			t.Fatalf("IngressReady = %+v; want reason=%q message=%q", ingress, ingressReason, ingressMessage)
		}
	}

	t.Run("predictor route creation", func(t *testing.T) {
		isvc := newISVC()
		route, err := createRawPredictorHTTPRoute(t.Context(), nil, isvc, nil, nil)
		if err != nil || route != nil {
			t.Fatalf("createRawPredictorHTTPRoute() = %v, %v; want nil route and nil error", route, err)
		}
		assertConditions(t, isvc, "Predictor ingress not created", "")
	})

	t.Run("top-level route creation", func(t *testing.T) {
		isvc := newISVC()
		route, err := createRawTopLevelHTTPRoute(t.Context(), nil, isvc, nil, nil)
		if err != nil || route != nil {
			t.Fatalf("createRawTopLevelHTTPRoute() = %v, %v; want nil route and nil error", route, err)
		}
		assertConditions(t, isvc, "Predictor ingress not created", "")
	})

	scheme := runtime.NewScheme()
	if err := gwapiv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	t.Run("full reconciliation", func(t *testing.T) {
		isvc := newISVC()
		reconciler := &RawHTTPRouteReconciler{
			client:        fake.NewClientBuilder().WithScheme(scheme).Build(),
			ingressConfig: &v1beta1.IngressConfig{IngressDomain: "example.com"},
		}
		result, err := reconciler.Reconcile(t.Context(), isvc)
		if err != nil || result.RequeueAfter == 0 {
			t.Fatalf("Reconcile() = %+v, %v; want requeue without error", result, err)
		}
		assertConditions(t, isvc, "Predictor Deployment NotReady", "Predictor HTTPRoute not created")
	})

	for _, tc := range []struct {
		name        string
		route       *gwapiv1.HTTPRoute
		wantReason  string
		wantMessage string
	}{
		{"missing route", nil, "Predictor Deployment NotReady", "Predictor HTTPRoute not created"},
		{"unready route", &gwapiv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: constants.PredictorServiceName("blocked"), Namespace: "default"},
			Status: gwapiv1.HTTPRouteStatus{RouteStatus: gwapiv1.RouteStatus{
				Parents: []gwapiv1.RouteParentStatus{{Conditions: []metav1.Condition{{
					Type: "Accepted", Status: metav1.ConditionFalse,
					Reason: "NotAccepted", Message: "gateway 50% unavailable",
				}}}},
			}},
		}, "NotAccepted", "Predictor gateway 50% unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.route != nil {
				builder = builder.WithObjects(tc.route)
			}
			reconciler := &RawHTTPRouteReconciler{client: builder.Build()}
			isvc := newISVC()
			checkStatus := func() {
				result, err := reconciler.reconcileHTTPRouteStatus(t.Context(), isvc)
				if err != nil || result.RequeueAfter == 0 {
					t.Fatalf("reconcileHTTPRouteStatus() = %+v, %v; want requeue without error", result, err)
				}
				assertConditions(t, isvc, tc.wantReason, tc.wantMessage)
			}
			checkStatus()
			want := isvc.Status.DeepCopy()
			checkStatus()
			if !reflect.DeepEqual(want, &isvc.Status) {
				t.Fatalf("unchanged HTTPRoute state changed status: got %+v, want %+v", isvc.Status, *want)
			}
		})
	}
}
