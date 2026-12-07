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
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kserve/kserve/pkg/apis/serving/v1beta1"
	"github.com/kserve/kserve/pkg/constants"
)

// propagateBlockedPodStatus refines an unavailable Deployment's generic condition
// with the reason reported by one of its predictor pods.
func (p *Predictor) propagateBlockedPodStatus(ctx context.Context, isvc *v1beta1.InferenceService, deployments []*appsv1.Deployment, url *apis.URL) error {
	// Resolve the Deployment condition on a copy so a progressing Deployment cannot
	// briefly change the persisted predictor condition to Unknown before the Pod
	// failure replaces it.
	status := isvc.Status.DeepCopy()
	status.PropagateRawStatus(v1beta1.PredictorComponent, deployments, url)
	if len(deployments) == 0 || status.IsConditionReady(v1beta1.PredictorReady) {
		isvc.Status = *status
		return nil
	}

	// A ready Deployment can still have a ReplicaFailure condition. Preserve that
	// condition rather than replacing it with a failure from a different pod.
	var selectors []labels.Selector
	for _, deployment := range deployments {
		if deployment == nil {
			continue
		}
		available := false
		for _, condition := range deployment.Status.Conditions {
			if condition.Type == appsv1.DeploymentAvailable && condition.Status == corev1.ConditionTrue {
				available = true
				break
			}
		}
		if !available && deployment.Spec.Selector != nil {
			selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
			if err != nil {
				return err
			}
			selectors = append(selectors, selector)
		}
	}
	if len(selectors) == 0 {
		isvc.Status = *status
		return nil
	}

	pods := &corev1.PodList{}
	if err := p.client.List(ctx, pods, client.InNamespace(isvc.Namespace), client.MatchingLabels{
		constants.InferenceServicePodLabelKey: isvc.Name,
		constants.KServiceComponentLabel:      string(v1beta1.PredictorComponent),
	}); err != nil {
		return err
	}
	// API list ordering is not guaranteed; a stable choice avoids condition churn.
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		matched := false
		for _, selector := range selectors {
			if selector.Matches(labels.Set(pod.Labels)) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if reason, message := v1beta1.PodBlockedReason(pod); reason != "" {
			isvc.Status.Components = status.Components
			isvc.Status.ObservedGeneration = status.ObservedGeneration
			isvc.Status.SetCondition(v1beta1.PredictorReady, &apis.Condition{
				Type:    v1beta1.PredictorReady,
				Status:  corev1.ConditionFalse,
				Reason:  reason,
				Message: message,
			})
			return nil
		}
	}
	isvc.Status = *status
	return nil
}
