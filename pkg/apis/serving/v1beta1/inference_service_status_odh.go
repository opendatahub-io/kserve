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
	corev1 "k8s.io/api/core/v1"
	"knative.dev/pkg/apis"
)

// MarkBlockedPredictor preserves the pod message verbatim. Knative's condition
// methods interpret their message argument as a format string.
func (ss *InferenceServiceStatus) MarkBlockedPredictor(reason, message string) {
	conditionSet.Manage(ss).MarkFalse(PredictorReady, reason, "%s", message)
}

// MarkPredictorIngressNotCreated records the ingress failure while keeping the
// predictor diagnostic on Ready. The predictor failure is the root cause here.
func (ss *InferenceServiceStatus) MarkPredictorIngressNotCreated() {
	ingressCondition := &apis.Condition{
		Type:   IngressReady,
		Status: corev1.ConditionFalse,
		Reason: "Predictor ingress not created",
	}
	if !ss.IsConditionFalse(PredictorReady) {
		ss.SetCondition(IngressReady, ingressCondition)
		return
	}

	// MarkFalse(IngressReady) would replace Ready with the secondary ingress
	// failure, and setting PredictorReady again would change Ready's transition
	// time on every reconcile. Record the dependent condition directly instead.
	ingressCondition.Severity = apis.ConditionSeverityError
	conditionSet.Manage(ss).SetCondition(*ingressCondition)
	predictor := ss.GetCondition(PredictorReady)
	ready := ss.GetCondition(apis.ConditionReady)
	if ready == nil || ready.Status != predictor.Status || ready.Reason != predictor.Reason || ready.Message != predictor.Message {
		ss.MarkBlockedPredictor(predictor.Reason, predictor.Message)
	}
}

// PodBlockedReason returns an actionable scheduling or container waiting reason.
// Scheduling takes precedence because a pod cannot reach any container while unscheduled.
func PodBlockedReason(pod *corev1.Pod) (string, string) {
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return "", ""
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse && condition.Reason == "Unschedulable" {
			return condition.Reason, condition.Message
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if waiting := status.State.Waiting; waiting != nil && actionableWaitingReason(waiting.Reason) {
				return waiting.Reason, waiting.Message
			}
		}
	}
	return "", ""
}

func actionableWaitingReason(reason string) bool {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "InvalidImageName":
		return true
	default:
		return false
	}
}
