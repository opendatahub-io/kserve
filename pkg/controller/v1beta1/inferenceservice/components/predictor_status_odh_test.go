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

package components

import (
	"context"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kserve/kserve/pkg/apis/serving/v1beta1"
	"github.com/kserve/kserve/pkg/constants"
)

func TestPropagateBlockedPodStatus(t *testing.T) {
	const (
		deploymentName = "test-predictor"
		genericReason   = "MinimumReplicasUnavailable"
		genericMessage  = "Deployment does not have minimum availability."
	)
	blockedPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "predictor-pod", Namespace: "default",
				Labels: map[string]string{
					constants.InferenceServicePodLabelKey: "test",
					constants.KServiceComponentLabel:      string(v1beta1.PredictorComponent),
					constants.RawDeploymentAppLabel:        constants.GetRawServiceLabel(deploymentName),
				},
			},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: "Unschedulable", Message: "1 Insufficient nvidia.com/gpu",
			}}},
		}
	}
	waitingPod := blockedPod()
	waitingPod.Status.Conditions = nil
	waitingPod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "kserve-container",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "ImagePullBackOff", Message: "image missing",
		}},
	}}
	percentBlockedPod := blockedPod()
	percentBlockedPod.Status.Conditions[0].Message = "50% of nodes unavailable: %s"
	percentWaitingPod := waitingPod.DeepCopy()
	percentWaitingPod.Status.ContainerStatuses[0].State.Waiting.Message = "image pull 50% complete: %s"
	for _, tc := range []struct {
		name              string
		available         corev1.ConditionStatus
		replicaFailure    bool
		pod               *corev1.Pod
		wantReason        string
		wantMessage       string
		wantPredictorTrue bool
	}{
		{"unschedulable pod", corev1.ConditionFalse, false, blockedPod(), "Unschedulable", "1 Insufficient nvidia.com/gpu", false},
		{"unschedulable pod with percent", corev1.ConditionFalse, false, percentBlockedPod, "Unschedulable", "50% of nodes unavailable: %s", false},
		{"waiting container", corev1.ConditionFalse, false, waitingPod, "ImagePullBackOff", "image missing", false},
		{"waiting container with percent", corev1.ConditionFalse, false, percentWaitingPod, "ImagePullBackOff", "image pull 50% complete: %s", false},
		{"no blocked pod", corev1.ConditionFalse, false, &corev1.Pod{ObjectMeta: blockedPod().ObjectMeta}, genericReason, genericMessage, false},
		{"available deployment", corev1.ConditionTrue, false, blockedPod(), "MinimumReplicasAvailable", "Deployment has minimum availability.", true},
		{"available with replica failure", corev1.ConditionTrue, true, blockedPod(), "FailedCreate", "Failed to create pod", false},
		{"unrelated app", corev1.ConditionFalse, false, func() *corev1.Pod {
			pod := blockedPod()
			pod.Labels[constants.RawDeploymentAppLabel] = "isvc.other-predictor"
			return pod
		}(), genericReason, genericMessage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.pod).Build()
			predictor := &Predictor{client: client}
			isvc := &v1beta1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
			isvc.Status.InitializeConditions()
			isvc.Status.SetCondition(v1beta1.IngressReady, &apis.Condition{
				Type: v1beta1.IngressReady, Status: corev1.ConditionTrue,
			})
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: deploymentName},
				Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
					constants.RawDeploymentAppLabel: constants.GetRawServiceLabel(deploymentName),
				}}},
				Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
					Type: appsv1.DeploymentAvailable, Status: tc.available,
					Reason: genericReason, Message: genericMessage,
				}}},
			}
			if tc.available == corev1.ConditionTrue {
				deployment.Status.Conditions[0].Reason = "MinimumReplicasAvailable"
				deployment.Status.Conditions[0].Message = "Deployment has minimum availability."
			}
			if tc.replicaFailure {
				deployment.Status.Conditions = append(deployment.Status.Conditions, appsv1.DeploymentCondition{
					Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue,
					Reason: "FailedCreate", Message: "Failed to create pod",
				})
			}
			deployments := []*appsv1.Deployment{deployment}
			if err := predictor.propagateBlockedPodStatus(context.Background(), isvc, deployments, nil); err != nil {
				t.Fatal(err)
			}
			condition := isvc.Status.GetCondition(v1beta1.PredictorReady)
			if condition == nil || condition.Reason != tc.wantReason || condition.Message != tc.wantMessage ||
				isvc.Status.IsConditionReady(v1beta1.PredictorReady) != tc.wantPredictorTrue {
				t.Fatalf("PredictorReady = %+v; want reason=%q message=%q ready=%v", condition, tc.wantReason, tc.wantMessage, tc.wantPredictorTrue)
			}
			ready := isvc.Status.GetCondition(apis.ConditionReady)
			if (tc.wantReason == "Unschedulable" || tc.wantReason == "ImagePullBackOff") &&
				(ready == nil || ready.Reason != tc.wantReason || ready.Message != tc.wantMessage) {
				t.Fatalf("Ready = %+v; want propagated pod reason and message", ready)
			}
			if tc.name == "unschedulable pod" {
				unblocked := tc.pod.DeepCopy()
				unblocked.Status.Conditions = nil
				predictor.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(unblocked).Build()
				if err := predictor.propagateBlockedPodStatus(context.Background(), isvc, deployments, nil); err != nil {
					t.Fatal(err)
				}
				condition = isvc.Status.GetCondition(v1beta1.PredictorReady)
				if condition == nil || condition.Reason != genericReason || condition.Message != genericMessage {
					t.Fatalf("PredictorReady after unblocking = %+v; want Deployment condition", condition)
				}
			}
		})
	}
}

func TestPropagateBlockedNamedWorkerPodStatus(t *testing.T) {
	const workerApp = "isvc.test-blue-predictor-worker"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-pod", Namespace: "default", Labels: map[string]string{
			constants.InferenceServicePodLabelKey: "test",
			constants.KServiceComponentLabel:      string(v1beta1.PredictorComponent),
			constants.RawDeploymentAppLabel:        workerApp,
		}},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: "Unschedulable", Message: "worker cannot schedule",
		}}},
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	predictor := &Predictor{client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()}
	isvc := &v1beta1.InferenceService{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	isvc.Status.InitializeConditions()
	deployments := []*appsv1.Deployment{{
		ObjectMeta: metav1.ObjectMeta{Name: "test-predictor-worker"},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
			constants.RawDeploymentAppLabel: workerApp,
		}}},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue,
			Reason: "ReplicaSetUpdated", Message: "waiting for worker",
		}}},
	}}
	if err := predictor.propagateBlockedPodStatus(context.Background(), isvc, deployments, nil); err != nil {
		t.Fatal(err)
	}
	condition := isvc.Status.GetCondition(v1beta1.PredictorReady)
	if condition == nil || condition.Reason != "Unschedulable" || condition.Message != "worker cannot schedule" {
		t.Fatalf("PredictorReady = %+v; want worker scheduling failure", condition)
	}

	// Reconciliation with the same Pod and a progressing Deployment must retain
	// transition times and therefore must not request another status write.
	want := isvc.Status.DeepCopy()
	for range 2 {
		if err := predictor.propagateBlockedPodStatus(context.Background(), isvc, deployments, nil); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, &isvc.Status) {
			t.Fatalf("unchanged blocked state changed status: got %+v, want %+v", isvc.Status, *want)
		}
	}
}
