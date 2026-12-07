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

package v1beta1

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
)

func TestMarkPredictorIngressNotCreatedPreservesPredictorFailure(t *testing.T) {
	status := &InferenceServiceStatus{}
	status.InitializeConditions()
	status.MarkBlockedPredictor("Unschedulable", "50% of nodes unavailable: %s")
	status.MarkPredictorIngressNotCreated()
	for _, conditionType := range []apis.ConditionType{PredictorReady, apis.ConditionReady} {
		condition := status.GetCondition(conditionType)
		if condition == nil || condition.Reason != "Unschedulable" || condition.Message != "50% of nodes unavailable: %s" {
			t.Fatalf("%s = %+v; want predictor scheduling failure", conditionType, condition)
		}
	}
	ingress := status.GetCondition(IngressReady)
	if ingress == nil || ingress.Status != corev1.ConditionFalse || ingress.Reason != "Predictor ingress not created" {
		t.Fatalf("IngressReady = %+v; want ingress failure", ingress)
	}
	want := status.DeepCopy()
	status.MarkPredictorIngressNotCreated()
	if !reflect.DeepEqual(status, want) {
		t.Fatalf("repeated ingress failure changed status: got %+v, want %+v", status, want)
	}

	conditionSet.Manage(status).SetCondition(apis.Condition{
		Type:    apis.ConditionReady,
		Status:  corev1.ConditionFalse,
		Reason:  "IngressBlocked",
		Message: "ingress unavailable",
	})
	status.MarkPredictorIngressNotCreated()
	ready := status.GetCondition(apis.ConditionReady)
	if ready == nil || ready.Reason != "Unschedulable" || ready.Message != "50% of nodes unavailable: %s" {
		t.Fatalf("Ready = %+v; want restored predictor scheduling failure", ready)
	}
}

func TestPodBlockedReason(t *testing.T) {
	for _, reason := range []string{"ErrImagePull", "ImagePullBackOff", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName"} {
		for _, init := range []bool{false, true} {
			name := reason + "/main"
			if init {
				name = reason + "/init"
			}
			t.Run(name, func(t *testing.T) {
				pod := &corev1.Pod{}
				status := corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: reason, Message: "container cannot start",
				}}}
				if init {
					pod.Status.InitContainerStatuses = []corev1.ContainerStatus{status}
				} else {
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
				}
				gotReason, gotMessage := PodBlockedReason(pod)
				if gotReason != reason || gotMessage != "container cannot start" {
					t.Fatalf("PodBlockedReason() = %q, %q; want %q, %q", gotReason, gotMessage, reason, "container cannot start")
				}
			})
		}
	}

	t.Run("unschedulable takes precedence", func(t *testing.T) {
		pod := &corev1.Pod{Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: "Unschedulable", Message: "1 Insufficient nvidia.com/gpu",
			}},
			ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull failed"},
			}}},
		}}
		reason, message := PodBlockedReason(pod)
		if reason != "Unschedulable" || message != "1 Insufficient nvidia.com/gpu" {
			t.Fatalf("PodBlockedReason() = %q, %q; want scheduling reason", reason, message)
		}
	})

	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
	}{
		{"nil pod", nil},
		{"scheduled pod", &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionTrue, Reason: "Unschedulable",
		}}}}},
		{"non-actionable wait", &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
		}}}}},
		{"deleting pod", func() *corev1.Pod {
			pod := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
			}}}}
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			return pod
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, message := PodBlockedReason(tc.pod)
			if reason != "" || message != "" {
				t.Fatalf("PodBlockedReason() = %q, %q; want no blocked reason", reason, message)
			}
		})
	}
}
