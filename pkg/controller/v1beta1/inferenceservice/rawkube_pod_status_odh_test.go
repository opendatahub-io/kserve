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
	"context"
	"maps"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"knative.dev/pkg/apis"

	"github.com/kserve/kserve/pkg/apis/serving/v1beta1"
	"github.com/kserve/kserve/pkg/constants"
)

var _ = Describe("RawDeployment blocked predictor status", func() {
	It("persists the Pod diagnostic through external Kubernetes ingress reconciliation without status churn", func() {
		ctx := context.Background()
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "pod-blocked-status"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		defer k8sClient.Delete(ctx, namespace)

		configs := mergeJSONField(getRawKubeTestConfigs(), "ingress", map[string]interface{}{
			"enableGatewayApi":       false,
			"disableIstioVirtualHost": true,
			"ingressDomain":          "example.com",
		})
		configMap := createInferenceServiceConfigMap(configs)
		Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
		defer k8sClient.Delete(ctx, configMap)

		servingRuntime := getServingRuntime("tf-serving-blocked", namespace.Name)
		Expect(k8sClient.Create(ctx, &servingRuntime)).To(Succeed())
		defer k8sClient.Delete(ctx, &servingRuntime)

		key := types.NamespacedName{Name: "raw-pod-blocked", Namespace: namespace.Name}
		isvc := &v1beta1.InferenceService{
			ObjectMeta: metav1.ObjectMeta{
				Name: key.Name, Namespace: key.Namespace,
				Annotations: getDefaultAnnotations(constants.AutoscalerClassNone),
			},
			Spec: v1beta1.InferenceServiceSpec{
				Predictor: v1beta1.PredictorSpec{
					Tensorflow: &v1beta1.TFServingSpec{PredictorExtensionSpec: getCommonPredictorExtensionSpec()},
				},
			},
		}
		isvc.DefaultInferenceService(nil, nil, &v1beta1.SecurityConfig{AutoMountServiceAccountToken: false}, nil, nil)
		Expect(k8sClient.Create(ctx, isvc)).To(Succeed())
		defer k8sClient.Delete(ctx, isvc)

		deploymentKey := types.NamespacedName{Name: constants.PredictorServiceName(key.Name), Namespace: key.Namespace}
		deployment := &appsv1.Deployment{}
		Eventually(func() error { return k8sClient.Get(ctx, deploymentKey, deployment) }, timeout, interval).Should(Succeed())

		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "raw-pod-blocked-predictor", Namespace: key.Namespace,
				Labels: maps.Clone(deployment.Spec.Template.Labels),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "predictor", Image: "example.com/predictor:test"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		defer k8sClient.Delete(ctx, pod)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, pod); err != nil {
				return err
			}
			pod.Status.Conditions = []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: "Unschedulable", Message: "1 Insufficient nvidia.com/gpu",
			}}
			return k8sClient.Status().Update(ctx, pod)
		})).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, deploymentKey, deployment); err != nil {
				return err
			}
			deployment.Status.Conditions = []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue,
				Reason: "ReplicaSetUpdated", Message: "waiting for predictor",
			}}
			return k8sClient.Status().Update(ctx, deployment)
		})).To(Succeed())

		persisted := &v1beta1.InferenceService{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, persisted)).To(Succeed())
			for _, conditionType := range []apis.ConditionType{v1beta1.PredictorReady, apis.ConditionReady} {
				condition := persisted.Status.GetCondition(conditionType)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(corev1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal("Unschedulable"))
				g.Expect(condition.Message).To(Equal("1 Insufficient nvidia.com/gpu"))
			}
			ingress := persisted.Status.GetCondition(v1beta1.IngressReady)
			g.Expect(ingress).NotTo(BeNil())
			g.Expect(ingress.Status).To(Equal(corev1.ConditionFalse))
			g.Expect(ingress.Reason).To(Equal("Predictor ingress not created"))
		}, timeout, interval).Should(Succeed())

		resourceVersion := persisted.ResourceVersion
		Consistently(func(g Gomega) {
			current := &v1beta1.InferenceService{}
			g.Expect(k8sClient.Get(ctx, key, current)).To(Succeed())
			g.Expect(current.ResourceVersion).To(Equal(resourceVersion))
		}, fastTimeout, interval).Should(Succeed())
	})
})
