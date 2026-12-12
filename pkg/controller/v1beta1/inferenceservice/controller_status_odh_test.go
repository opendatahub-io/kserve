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

package inferenceservice

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/kserve/kserve/pkg/constants"
)

func TestPodBlockedPredicate(t *testing.T) {
	base := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "predictor-pod", Namespace: "default",
		Labels: map[string]string{constants.InferenceServicePodLabelKey: "test"},
	}}
	unschedulable := func(message string) *corev1.Pod {
		pod := base.DeepCopy()
		pod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Reason: "Unschedulable", Message: message,
		}}
		return pod
	}
	waiting := func(reason, message string) *corev1.Pod {
		pod := base.DeepCopy()
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "kserve-container",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: reason, Message: message,
			}},
		}}
		return pod
	}

	for _, tc := range []struct {
		name string
		old  *corev1.Pod
		new  *corev1.Pod
		want bool
	}{
		{"scheduling failure appears", base, unschedulable("no GPU"), true},
		{"scheduler message changes", unschedulable("no GPU"), unschedulable("node taint"), true},
		{"scheduling failure clears", unschedulable("no GPU"), base, true},
		{"blocked pod starts deleting", unschedulable("no GPU"), func() *corev1.Pod {
			pod := unschedulable("no GPU")
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			return pod
		}(), true},
		{"main container failure appears", base, waiting("ImagePullBackOff", "image missing"), true},
		{"main container failure changes", waiting("ErrImagePull", "pull failed"), waiting("ImagePullBackOff", "retrying"), true},
		{"main container failure clears", waiting("CrashLoopBackOff", "crashed"), base, true},
		{"ordinary container wait ignored", base, waiting("ContainerCreating", "starting"), false},
		{"ordinary pod phase ignored", base, func() *corev1.Pod {
			pod := base.DeepCopy()
			pod.Status.Phase = corev1.PodRunning
			return pod
		}(), false},
		{"unlabelled pod ignored", func() *corev1.Pod {
			pod := base.DeepCopy()
			pod.Labels = nil
			return pod
		}(), func() *corev1.Pod {
			pod := unschedulable("no GPU")
			pod.Labels = nil
			return pod
		}(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := podInitContainersPredicate().Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new})
			if got != tc.want {
				t.Fatalf("predicate.Update() = %v; want %v", got, tc.want)
			}
		})
	}
}
