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

package llmisvc_test

import (
	"context"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc"
	. "github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc/fixture"
	"github.com/kserve/kserve/pkg/utils"
)

var _ = Describe("LLMInferenceService Controller - storage initializer CA bundle (ODH)", func() {
	It("gives the hf:// download of a new service the namespace's CA bundle", func(ctx SpecContext) {
		// given
		testNs := NewTestNamespace(ctx, envTest)
		llmSvc := LLMInferenceService("hf-ca-new",
			InNamespace[*v1alpha2.LLMInferenceService](testNs.Name),
			WithModelURI("hf://org/model"),
		)

		// when
		Expect(envTest.Create(ctx, llmSvc)).To(Succeed())
		defer testNs.DeleteAndWait(ctx, llmSvc)

		// then
		d := getDeployment(ctx, llmSvc.Name+"-kserve", testNs.Name)
		podSpec := &d.Spec.Template.Spec
		volume := volumeNamed(podSpec, llmisvc.CaBundleVolumeName)
		Expect(volume).NotTo(BeNil())
		Expect(volume.ConfigMap).NotTo(BeNil())
		Expect(volume.ConfigMap.Name).To(Equal(constants.ODHKServeCustomCABundleConfigMapName))
		Expect(volume.ConfigMap.Optional).To(HaveValue(BeTrue()))

		storageInitializer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
		Expect(storageInitializer).NotTo(BeNil())
		Expect(storageInitializer.VolumeMounts).To(ContainElement(corev1.VolumeMount{
			Name:      llmisvc.CaBundleVolumeName,
			MountPath: constants.DefaultCaBundleVolumeMountPath,
			ReadOnly:  true,
		}))
		Expect(envNamed(storageInitializer, constants.CaBundleConfigMapNameEnvVarKey)).
			To(HaveField("Value", constants.ODHKServeCustomCABundleConfigMapName))
		Expect(envNamed(storageInitializer, constants.CaBundleVolumeMountPathEnvVarKey)).
			To(HaveField("Value", constants.DefaultCaBundleVolumeMountPath))
	})

	It("keeps a deployed hf:// download that has no CA bundle as it is", func(ctx SpecContext) {
		const notControlled = "ReconcileSingleNodeWorkloadError"

		// given a running service
		testNs := NewTestNamespace(ctx, envTest)
		llmSvc := LLMInferenceService("hf-ca-deployed",
			InNamespace[*v1alpha2.LLMInferenceService](testNs.Name),
			WithModelURI("hf://org/model"),
		)
		Expect(envTest.Create(ctx, llmSvc)).To(Succeed())
		defer testNs.DeleteAndWait(ctx, llmSvc)
		key := types.NamespacedName{Name: llmSvc.Name + "-kserve", Namespace: testNs.Name}
		Expect(volumeNamed(&getDeployment(ctx, key.Name, key.Namespace).Spec.Template.Spec, llmisvc.CaBundleVolumeName)).NotTo(BeNil())

		// whose Deployment is the one a controller without the CA bundle left behind. The
		// controller does not write a Deployment it does not own, so the owner comes back
		// only after a pass has read the edit: no pass then compares the edited
		// Deployment with a pod template it built from the one before.
		var owners []metav1.OwnerReference
		deployed := updateDeployment(ctx, key, func(d *appsv1.Deployment) {
			removeStorageInitializerCABundle(&d.Spec.Template.Spec)
			owners, d.OwnerReferences = d.OwnerReferences, nil
		})
		forceObservedPass(ctx, llmSvc, WithTransform(mainWorkloadReason, Equal(notControlled)))

		// when the controller reconciles it again
		updateDeployment(ctx, key, func(d *appsv1.Deployment) { d.OwnerReferences = owners })
		Eventually(llmSvcStatus).WithContext(ctx).WithArguments(llmSvc).
			ShouldNot(WithTransform(mainWorkloadReason, Equal(notControlled)))

		// then the pod template is not written, so the pod does not restart
		current := getDeployment(ctx, key.Name, key.Namespace)
		Expect(current.Generation).To(Equal(deployed.Generation))
		Expect(volumeNamed(&current.Spec.Template.Spec, llmisvc.CaBundleVolumeName)).To(BeNil())
	})
})

func mainWorkloadReason(status v1alpha2.LLMInferenceServiceStatus) string {
	if cond := status.GetCondition(v1alpha2.MainWorkloadReady); cond != nil {
		return cond.Reason
	}
	return ""
}

func updateDeployment(ctx context.Context, key types.NamespacedName, mutate func(*appsv1.Deployment)) *appsv1.Deployment {
	GinkgoHelper()
	d := &appsv1.Deployment{}
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := envTest.Get(ctx, key, d); err != nil {
			return err
		}
		mutate(d)
		return envTest.Update(ctx, d)
	})).To(Succeed())
	return d
}

// removeStorageInitializerCABundle undoes what the platform default adds to a pod spec.
func removeStorageInitializerCABundle(podSpec *corev1.PodSpec) {
	GinkgoHelper()
	podSpec.Volumes = slices.DeleteFunc(podSpec.Volumes, func(v corev1.Volume) bool {
		return v.Name == llmisvc.CaBundleVolumeName
	})
	storageInitializer := utils.GetInitContainerWithName(podSpec, constants.StorageInitializerContainerName)
	Expect(storageInitializer).NotTo(BeNil())
	storageInitializer.VolumeMounts = slices.DeleteFunc(storageInitializer.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == llmisvc.CaBundleVolumeName
	})
	storageInitializer.Env = slices.DeleteFunc(storageInitializer.Env, func(e corev1.EnvVar) bool {
		return e.Name == constants.CaBundleConfigMapNameEnvVarKey || e.Name == constants.CaBundleVolumeMountPathEnvVarKey
	})
}
