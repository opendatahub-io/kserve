package kservemodule

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/cluster"
	odhLabels "github.com/opendatahub-io/odh-platform-utilities/pkg/metadata/labels"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
)

func testKserveWithModelCache(managementState common.ManagementState, cacheSize string, nodeNames []string) *platformv1alpha1.Kserve {
	qty := resource.MustParse(cacheSize)
	kserve := &platformv1alpha1.Kserve{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1alpha1.KserveInstanceName},
		Spec: platformv1alpha1.KserveSpec{
			ModelCache: &platformv1alpha1.ModelCacheSpec{
				ManagementState: managementState,
				CacheSize:       &qty,
				NodeNames:       nodeNames,
			},
		},
	}
	return kserve
}

func TestModelCacheResize(t *testing.T) {
	for _, tt := range []struct {
		name, blocked string
		phase         corev1.PodPhase
	}{
		{"resize", "", corev1.PodRunning},
		{"agent Pod", "", corev1.PodRunning},
		{"wrong DaemonSet UID", "unexpected Pod", corev1.PodRunning},
		{"missing DaemonSet", "unexpected Pod", corev1.PodRunning},
		{"terminal agent Pod", "", corev1.PodSucceeded},
		{"Failed agent Pod", "", corev1.PodFailed},
		{"Succeeded permission Pod", "", corev1.PodSucceeded},
		{"Failed permission Pod", "", corev1.PodFailed},
		{"PVC ownership", "unexpected ownership", corev1.PodRunning},
		{"unexpected Job", "unexpected Job", corev1.PodRunning},
		{"unowned Pod", "unexpected Pod", corev1.PodRunning},
		{"orphan permission Pod", "unexpected Pod", corev1.PodRunning},
		{"wrong Job UID", "unexpected Pod", corev1.PodRunning},
		{"Succeeded orphan", "", corev1.PodSucceeded},
		{"Failed orphan", "", corev1.PodFailed},
		{"Pending orphan", "unexpected Pod", corev1.PodPending},
		{"Unknown orphan", "unexpected Pod", corev1.PodUnknown},
		{"unset orphan", "unexpected Pod", ""},
		{"zero size", "greater than zero", corev1.PodRunning},
		{"negative size", "greater than zero", corev1.PodRunning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			cr := testKserveWithModelCache(common.Managed, "100Gi", nil)
			storage, err := buildModelCacheResources(cr, modelCacheNamespace)
			g.Expect(err).NotTo(HaveOccurred())
			labels := map[string]string{odhLabels.PlatformPartOf: KserveComponentName}
			storage[0].SetLabels(labels)
			storage[1].SetLabels(labels)
			ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: localModelNodeAgentDaemonSetName, Namespace: modelCacheNamespace, UID: "current-agent", Labels: labels}}
			controller := true
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "a-permission-job", Namespace: modelCacheNamespace, UID: "job",
				Labels:          map[string]string{"fix-permissions": "true"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "serving.kserve.io/v1alpha1", Kind: "LocalModelNode", Controller: &controller}}}}
			job.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "models", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: modelCachePVCName},
			}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "permission-pod", Namespace: modelCacheNamespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
				Spec: job.Spec.Template.Spec, Status: corev1.PodStatus{Phase: tt.phase}}
			objects := []client.Object{ds, &storage[0], &storage[1], job, pod}
			*cr.Spec.ModelCache.CacheSize = resource.MustParse("200Gi")
			hasJob := true
			switch tt.name {
			case "agent Pod", "terminal agent Pod", "Failed agent Pod", "wrong DaemonSet UID", "missing DaemonSet":
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}
				if tt.name == "wrong DaemonSet UID" {
					pod.OwnerReferences[0].UID = "previous-agent"
				}
				if tt.name == "missing DaemonSet" {
					objects = objects[1:]
				}
			case "PVC ownership":
				storage[1].SetLabels(nil)
			case "unexpected Job":
				other := job.DeepCopy() // Validate all Jobs, even after a valid first entry.
				other.Name, other.Labels = "z-debug-job", nil
				objects = append(objects, other)
			case "unowned Pod":
				pod.OwnerReferences = nil
			case "orphan permission Pod", "Succeeded orphan", "Failed orphan", "Pending orphan", "Unknown orphan", "unset orphan":
				objects = append(objects[:3], pod)
				hasJob = false
			case "wrong Job UID":
				job.UID = "different-job"
			case "zero size":
				*cr.Spec.ModelCache.CacheSize = resource.MustParse("0")
			case "negative size":
				*cr.Spec.ModelCache.CacheSize = resource.MustParse("-1Gi")
			}
			r := newReconcilerWithFakeClient(objects...)
			cli := r.Client.(client.WithWatch)
			var deleted []string
			r.Client = interceptor.NewClient(cli, interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					t.Fatal("consumer discovery must use the direct API reader")
					return nil
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleted = append(deleted, obj.GetName())
					return c.Delete(ctx, obj, opts...)
				},
			})
			if tt.blocked != "" {
				for range 2 {
					g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring(tt.blocked)))
					g.Expect(deleted).To(BeEmpty())
				}
				return
			}
			g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring("node agents")))
			g.Expect(deleted).To(Equal([]string{ds.Name}))
			if tt.name == "agent Pod" {
				g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring("unexpected Pod")))
				g.Expect(deleted).To(Equal([]string{ds.Name}))
				g.Expect(cli.Delete(ctx, pod)).To(Succeed()) // Simulate DaemonSet garbage collection.
			}
			expected := []string{ds.Name}
			if hasJob {
				g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring("permission Job")))
				expected = append(expected, job.Name)
				g.Expect(deleted).To(Equal(expected))
			}
			if tt.phase != corev1.PodSucceeded && tt.phase != corev1.PodFailed && tt.name != "agent Pod" {
				g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring("unexpected Pod")))
				g.Expect(deleted).To(Equal(expected))
				g.Expect(cli.Delete(ctx, pod)).To(Succeed()) // Simulate normal garbage collection.
			}
			for _, name := range []string{modelCachePVCName, modelCachePVName} {
				g.Expect(r.prepareModelCacheResize(ctx, cr)).To(MatchError(ContainSubstring("storage " + name)))
			}
			g.Expect(deleted).To(Equal(append(expected, modelCachePVCName, modelCachePVName)))
			g.Expect(r.prepareModelCacheResize(ctx, cr)).To(Succeed())
		})
	}
}

func TestIsModelCacheEnabled(t *testing.T) {
	tests := []struct {
		name     string
		kserve   *platformv1alpha1.Kserve
		expected bool
	}{
		{
			name: "nil ModelCache returns false",
			kserve: &platformv1alpha1.Kserve{
				Spec: platformv1alpha1.KserveSpec{},
			},
			expected: false,
		},
		{
			name:     "Managed returns true",
			kserve:   testKserveWithModelCache(common.Managed, "100Gi", []string{"node1"}),
			expected: true,
		},
		{
			name:     "Removed returns false",
			kserve:   testKserveWithModelCache(common.Removed, "100Gi", []string{"node1"}),
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(isModelCacheEnabled(tt.kserve)).To(Equal(tt.expected))
		})
	}
}

func TestBuildModelCacheResources_NilKserve(t *testing.T) {
	g := NewWithT(t)

	resources, err := buildModelCacheResources(nil, "test-ns")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resources).To(HaveLen(3))

	g.Expect(resources[0].GetKind()).To(Equal("PersistentVolume"))
	g.Expect(resources[0].GetName()).To(Equal(modelCachePVName))
	g.Expect(resources[1].GetKind()).To(Equal("PersistentVolumeClaim"))
	g.Expect(resources[1].GetName()).To(Equal(modelCachePVCName))
	g.Expect(resources[2].GetKind()).To(Equal("LocalModelNodeGroup"))
	g.Expect(resources[2].GetName()).To(Equal(localModelNodeGroupName))
}

func TestBuildModelCacheResources_NilCacheSize(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{
		Spec: platformv1alpha1.KserveSpec{
			ModelCache: &platformv1alpha1.ModelCacheSpec{
				ManagementState: common.Managed,
			},
		},
	}
	_, err := buildModelCacheResources(kserve, "test-ns")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("cacheSize is required"))
}

func TestBuildModelCacheResources(t *testing.T) {
	g := NewWithT(t)

	kserve := testKserveWithModelCache(common.Managed, "500Gi", []string{"node1"})
	resources, err := buildModelCacheResources(kserve, "test-ns")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resources).To(HaveLen(3))

	g.Expect(resources[0].GetKind()).To(Equal("PersistentVolume"))
	g.Expect(resources[0].GetName()).To(Equal(modelCachePVName))
	g.Expect(resources[1].GetKind()).To(Equal("PersistentVolumeClaim"))
	g.Expect(resources[1].GetName()).To(Equal(modelCachePVCName))
	g.Expect(resources[2].GetKind()).To(Equal("LocalModelNodeGroup"))
	g.Expect(resources[2].GetName()).To(Equal(localModelNodeGroupName))
}

func TestLabelModelCacheNodes_ByNodeNames(t *testing.T) {
	g := NewWithT(t)

	node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
	node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-2"}}
	r := newReconcilerWithFakeClient(node1, node2)

	kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"worker-1", "worker-2"})
	g.Expect(r.labelModelCacheNodes(context.Background(), kserve)).To(Succeed())

	for _, name := range []string{"worker-1", "worker-2"} {
		node := &corev1.Node{}
		g.Expect(r.Get(context.Background(), client.ObjectKey{Name: name}, node)).To(Succeed())
		g.Expect(node.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))
	}
}

func TestLabelModelCacheNodes_ByNodeSelector(t *testing.T) {
	g := NewWithT(t)

	gpuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "gpu-node-1",
		Labels: map[string]string{"nvidia.com/gpu": "true"},
	}}
	cpuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "cpu-node-1",
		Labels: map[string]string{"role": "compute"},
	}}
	r := newReconcilerWithFakeClient(gpuNode, cpuNode)

	qty := resource.MustParse("100Gi")
	kserve := &platformv1alpha1.Kserve{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1alpha1.KserveInstanceName},
		Spec: platformv1alpha1.KserveSpec{
			ModelCache: &platformv1alpha1.ModelCacheSpec{
				ManagementState: common.Managed,
				CacheSize:       &qty,
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"nvidia.com/gpu": "true"},
				},
			},
		},
	}

	g.Expect(r.labelModelCacheNodes(context.Background(), kserve)).To(Succeed())

	gpu := &corev1.Node{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "gpu-node-1"}, gpu)).To(Succeed())
	g.Expect(gpu.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))

	cpu := &corev1.Node{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "cpu-node-1"}, cpu)).To(Succeed())
	_, hasLabel := cpu.Labels[modelCacheLabelKey]
	g.Expect(hasLabel).To(BeFalse())
}

func TestUpdateNamespacePSA(t *testing.T) {
	tests := []struct {
		name        string
		level       string
		expectLabel string
		expectAnnot bool
	}{
		{
			name:        "privileged sets label and annotation",
			level:       "privileged",
			expectLabel: "privileged",
			expectAnnot: true,
		},
		{
			name:        "baseline sets label and removes annotation",
			level:       "baseline",
			expectLabel: "baseline",
			expectAnnot: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			scheme := runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)

			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-ns",
					Labels:      map[string]string{securityEnforceLabel: "restricted"},
					Annotations: map[string]string{psaElevatedByAnnotation: psaElevatedByValue},
				},
			}

			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
			r := &KserveModuleReconciler{Client: cli, applicationsNamespace: "test-ns"}

			err := r.updateNamespacePSA(context.Background(), "test-ns", tt.level)
			g.Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Namespace{}
			g.Expect(cli.Get(context.Background(), client.ObjectKey{Name: "test-ns"}, updated)).To(Succeed())
			g.Expect(updated.Labels[securityEnforceLabel]).To(Equal(tt.expectLabel))

			annot, exists := updated.Annotations[psaElevatedByAnnotation]
			if tt.expectAnnot {
				g.Expect(exists).To(BeTrue())
				g.Expect(annot).To(Equal(psaElevatedByValue))
			} else {
				g.Expect(exists).To(BeFalse())
			}
		})
	}
}

func TestUpdateNamespacePSA_SkipsDowngradeWhenNotOwnedByUs(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-ns",
			Labels:      map[string]string{securityEnforceLabel: "privileged"},
			Annotations: map[string]string{psaElevatedByAnnotation: "some-other-controller"},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	r := &KserveModuleReconciler{Client: cli, applicationsNamespace: "test-ns"}

	err := r.updateNamespacePSA(context.Background(), "test-ns", "baseline")
	g.Expect(err).NotTo(HaveOccurred())

	updated := &corev1.Namespace{}
	g.Expect(cli.Get(context.Background(), client.ObjectKey{Name: "test-ns"}, updated)).To(Succeed())
	g.Expect(updated.Labels[securityEnforceLabel]).To(Equal("privileged"))
	g.Expect(updated.Annotations[psaElevatedByAnnotation]).To(Equal("some-other-controller"))
}

func TestUpdateNamespacePSA_SkipsDowngradeWhenNoAnnotation(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test-ns",
			Labels: map[string]string{securityEnforceLabel: "privileged"},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	r := &KserveModuleReconciler{Client: cli, applicationsNamespace: "test-ns"}

	err := r.updateNamespacePSA(context.Background(), "test-ns", "baseline")
	g.Expect(err).NotTo(HaveOccurred())

	updated := &corev1.Namespace{}
	g.Expect(cli.Get(context.Background(), client.ObjectKey{Name: "test-ns"}, updated)).To(Succeed())
	g.Expect(updated.Labels[securityEnforceLabel]).To(Equal("privileged"))
}

func TestUpdateNamespacePSA_NoOpWhenAlreadySet(t *testing.T) {
	g := NewWithT(t)

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-ns",
			Labels:      map[string]string{securityEnforceLabel: "privileged"},
			Annotations: map[string]string{psaElevatedByAnnotation: psaElevatedByValue},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	r := &KserveModuleReconciler{Client: cli, applicationsNamespace: "test-ns"}

	err := r.updateNamespacePSA(context.Background(), "test-ns", "privileged")
	g.Expect(err).NotTo(HaveOccurred())
}

func toUnstructuredConfigMap(cm *corev1.ConfigMap) unstructured.Unstructured {
	raw, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	u := unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(configMapGVK)
	return u
}

func TestLocalModelConfigViaCustomizeKserveConfigMap(t *testing.T) {
	g := NewWithT(t)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: kserveConfigMapName, Namespace: "test-ns"},
		Data: map[string]string{
			localModelConfigKeyName: `{"enabled": false}`,
			ingressConfigKeyName:    `{}`,
			serviceConfigKeyName:    `{}`,
		},
	}

	kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"node1"})
	resources := []unstructured.Unstructured{toUnstructuredConfigMap(cm)}

	result, err := customizeKserveConfigMap(resources, kserve)
	g.Expect(err).NotTo(HaveOccurred())

	_, updatedCM, err := getIndexedResource[corev1.ConfigMap](result, configMapGVK, kserveConfigMapName)
	g.Expect(err).NotTo(HaveOccurred())

	var localModelData map[string]any
	err = json.Unmarshal([]byte(updatedCM.Data[localModelConfigKeyName]), &localModelData)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(localModelData["enabled"]).To(Equal(true))
	g.Expect(localModelData["jobNamespace"]).To(Equal(modelCacheNamespace))
}

func newReconcilerWithFakeClient(objects ...client.Object) *KserveModuleReconciler {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = platformv1alpha1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)

	allObjects := objects
	hasTestNS := false
	for _, obj := range objects {
		if ns, ok := obj.(*corev1.Namespace); ok && ns.Name == "test-ns" {
			hasTestNS = true
			break
		}
	}
	if !hasTestNS {
		allObjects = append([]client.Object{&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ns"},
		}}, objects...)
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(allObjects...).Build()
	return &KserveModuleReconciler{
		Client:                cli,
		apiReader:             cli,
		Scheme:                scheme,
		applicationsNamespace: "test-ns",
	}
}

func TestIsModelCacheEnabled_ControlsComponentRouting(t *testing.T) {
	g := NewWithT(t)

	g.Expect(isModelCacheEnabled(&platformv1alpha1.Kserve{Spec: platformv1alpha1.KserveSpec{}})).To(BeFalse())
	g.Expect(isModelCacheEnabled(testKserveWithModelCache(common.Removed, "100Gi", []string{"node1"}))).To(BeFalse())
	g.Expect(isModelCacheEnabled(testKserveWithModelCache(common.Managed, "100Gi", []string{"node1"}))).To(BeTrue())
}

func TestModelCachePostRender_AppendsResourcesAndLabelsNodes(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
	r := newReconcilerWithFakeClient(node)

	kserve := testKserveWithModelCache(common.Managed, "500Gi", []string{"worker-1"})
	initial := []unstructured.Unstructured{toUnstructuredDaemonSet(testDaemonSet(""))}

	result, err := modelCacheComponentPostRender(ctx, r, kserve, initial)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(len(result)).To(BeNumerically(">", len(initial)))

	kinds := make(map[string]bool)
	for _, res := range result {
		kinds[res.GetKind()] = true
	}
	g.Expect(kinds).To(HaveKey("PersistentVolume"))
	g.Expect(kinds).To(HaveKey("PersistentVolumeClaim"))
	g.Expect(kinds).To(HaveKey("LocalModelNodeGroup"))

	updatedNode := &corev1.Node{}
	g.Expect(r.Get(ctx, client.ObjectKey{Name: "worker-1"}, updatedNode)).To(Succeed())
	g.Expect(updatedNode.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))

	ns := &corev1.Namespace{}
	g.Expect(r.Get(ctx, client.ObjectKey{Name: modelCacheNamespace}, ns)).To(Succeed())
	g.Expect(ns.Labels[securityEnforceLabel]).To(Equal("privileged"))
}

func TestLabelModelCacheNodes(t *testing.T) {
	t.Run("labels desired nodes and unlabels stale ones", func(t *testing.T) {
		g := NewWithT(t)

		desired := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
		stale := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-2",
			Labels: map[string]string{modelCacheLabelKey: modelCacheLabelValue},
		}}

		r := newReconcilerWithFakeClient(desired, stale)
		kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"worker-1"})

		err := r.labelModelCacheNodes(context.Background(), kserve)
		g.Expect(err).NotTo(HaveOccurred())

		labeled := &corev1.Node{}
		g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "worker-1"}, labeled)).To(Succeed())
		g.Expect(labeled.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))

		unlabeled := &corev1.Node{}
		g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "worker-2"}, unlabeled)).To(Succeed())
		_, hasLabel := unlabeled.Labels[modelCacheLabelKey]
		g.Expect(hasLabel).To(BeFalse())
	})

	t.Run("skips already labeled nodes", func(t *testing.T) {
		g := NewWithT(t)

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-1",
			Labels: map[string]string{modelCacheLabelKey: modelCacheLabelValue},
		}}

		r := newReconcilerWithFakeClient(node)
		kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"worker-1"})

		err := r.labelModelCacheNodes(context.Background(), kserve)
		g.Expect(err).NotTo(HaveOccurred())

		updated := &corev1.Node{}
		g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
		g.Expect(updated.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))
	})
}

func TestLabelModelCacheNodes_ErrorsWhenNoSelectionCriteria(t *testing.T) {
	g := NewWithT(t)

	labeled := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-1",
		Labels: map[string]string{modelCacheLabelKey: modelCacheLabelValue},
	}}

	r := newReconcilerWithFakeClient(labeled)
	kserve := &platformv1alpha1.Kserve{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1alpha1.KserveInstanceName},
		Spec: platformv1alpha1.KserveSpec{
			ModelCache: &platformv1alpha1.ModelCacheSpec{
				ManagementState: common.Managed,
			},
		},
	}

	err := r.labelModelCacheNodes(context.Background(), kserve)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("no nodeNames or nodeSelector"))

	// Verify the existing label was NOT removed
	node := &corev1.Node{}
	g.Expect(r.Get(context.Background(), client.ObjectKey{Name: "worker-1"}, node)).To(Succeed())
	g.Expect(node.Labels[modelCacheLabelKey]).To(Equal(modelCacheLabelValue))
}

func TestModelCacheComponentPostRender_NilKserve(t *testing.T) {
	g := NewWithT(t)
	r := newReconcilerWithFakeClient()
	resources := []unstructured.Unstructured{
		toUnstructuredDaemonSet(testDaemonSet("")),
	}
	result, err := modelCacheComponentPostRender(context.Background(), r, nil, resources)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(HaveLen(4))
}

func TestCleanupModelCache_DeletesResources(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker-1",
		Labels: map[string]string{modelCacheLabelKey: modelCacheLabelValue},
	}}

	r := newReconcilerWithFakeClient(node)

	// Simulate enable: elevate PSA
	g.Expect(r.updateNamespacePSA(ctx, "test-ns", "privileged")).To(Succeed())

	err := r.cleanupModelCache(ctx)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify node label removed
	updated := &corev1.Node{}
	g.Expect(r.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
	_, hasLabel := updated.Labels[modelCacheLabelKey]
	g.Expect(hasLabel).To(BeFalse())

	// Verify PSA reverted
	ns := &corev1.Namespace{}
	g.Expect(r.Get(ctx, client.ObjectKey{Name: "test-ns"}, ns)).To(Succeed())
	g.Expect(ns.Labels[securityEnforceLabel]).To(Equal("baseline"))
}

// --- SELinux MCS tests ---

func newOpenShiftReconciler(objects ...client.Object) *KserveModuleReconciler {
	r := newReconcilerWithFakeClient(objects...)
	ct := cluster.ClusterTypeOpenShift
	r.clusterType = &ct
	return r
}

func namespaceWithMCS(name, mcs string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				openshiftSCCMCSAnnotation: mcs,
			},
		},
	}
}

func toUnstructuredDaemonSet(ds *appsv1.DaemonSet) unstructured.Unstructured {
	raw, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(ds)
	u := unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(daemonSetGVK)
	return u
}

func testDaemonSet(mcsLevel string) *appsv1.DaemonSet {
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      localModelNodeAgentDaemonSetName,
			Namespace: modelCacheNamespace,
		},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
	}
	if mcsLevel != "" {
		ds.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
			SELinuxOptions: &corev1.SELinuxOptions{Level: mcsLevel},
		}
	}
	return ds
}

func TestResolveNamespaceMCSLevel_Valid(t *testing.T) {
	g := NewWithT(t)
	r := newReconcilerWithFakeClient(namespaceWithMCS("test-ns", "s0:c29,c4"))
	level, err := r.resolveNamespaceMCSLevel(context.Background(), "test-ns")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(level).To(Equal("s0:c29,c4"))
}

func TestResolveNamespaceMCSLevel_Missing(t *testing.T) {
	g := NewWithT(t)
	r := newReconcilerWithFakeClient()
	_, err := r.resolveNamespaceMCSLevel(context.Background(), "test-ns")
	g.Expect(err).To(HaveOccurred())
	g.Expect(modelCacheReadinessReason(err)).To(Equal(modelCacheReasonNamespaceMCSMissing))
}

func TestResolveNamespaceMCSLevel_Invalid(t *testing.T) {
	g := NewWithT(t)
	r := newReconcilerWithFakeClient(namespaceWithMCS("test-ns", "s0:c29,c4; rm -rf /"))
	_, err := r.resolveNamespaceMCSLevel(context.Background(), "test-ns")
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("invalid MCS level"))
}

func TestPatchLocalModelNodeAgentMCSLevel(t *testing.T) {
	g := NewWithT(t)
	resources := []unstructured.Unstructured{
		toUnstructuredDaemonSet(testDaemonSet("")),
	}
	result, err := patchLocalModelNodeAgentMCSLevel(resources, "s0:c29,c4")
	g.Expect(err).NotTo(HaveOccurred())
	_, ds, err := getIndexedResource[appsv1.DaemonSet](result, daemonSetGVK, localModelNodeAgentDaemonSetName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ds.Spec.Template.Spec.SecurityContext.SELinuxOptions.Level).To(Equal("s0:c29,c4"))
}

func TestModelCacheComponentPostRender_PatchesMCS(t *testing.T) {
	g := NewWithT(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1"}}
	namespace := namespaceWithMCS(modelCacheNamespace, "s0:c28,c27")
	namespace.Labels = map[string]string{odhLabels.PlatformPartOf: KserveComponentName}
	r := newOpenShiftReconciler(node, namespace)
	kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"worker-1"})
	resources := []unstructured.Unstructured{
		toUnstructuredDaemonSet(testDaemonSet("")),
	}
	result, err := modelCacheComponentPostRender(context.Background(), r, kserve, resources)
	g.Expect(err).NotTo(HaveOccurred())
	_, ds, err := getIndexedResource[appsv1.DaemonSet](result, daemonSetGVK, localModelNodeAgentDaemonSetName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ds.Spec.Template.Spec.SecurityContext.SELinuxOptions.Level).To(Equal("s0:c28,c27"))
}

func readyLocalModelControllerDeployment() *appsv1.Deployment {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      localmodelControllerDeployment,
			Namespace: modelCacheNamespace,
		},
		Status: appsv1.DeploymentStatus{
			AvailableReplicas: 1,
		},
	}
	return dep
}

func seedModelCacheObjects(t *testing.T, r *KserveModuleReconciler, kserve *platformv1alpha1.Kserve) {
	t.Helper()
	g := NewWithT(t)
	ctx := context.Background()
	resources, err := buildModelCacheResources(kserve, modelCacheNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	for i := range resources {
		existing := resources[i].DeepCopy()
		if err := r.Get(ctx, client.ObjectKeyFromObject(existing), existing); err == nil {
			continue
		}
		g.Expect(r.Create(ctx, &resources[i])).To(Succeed())
	}
}

func seedModelCacheReadinessObjects(t *testing.T, r *KserveModuleReconciler, dsMCS string) {
	t.Helper()
	g := NewWithT(t)
	ctx := context.Background()
	kserve := testKserveWithModelCache(common.Managed, "100Gi", []string{"worker-1"})
	seedModelCacheObjects(t, r, kserve)
	g.Expect(r.Create(ctx, readyLocalModelControllerDeployment())).To(Succeed())
	if dsMCS != "" {
		g.Expect(r.Create(ctx, testDaemonSet(dsMCS))).To(Succeed())
	}
}

func TestCheckModelCacheReadiness_MCSMatch(t *testing.T) {
	g := NewWithT(t)
	r := newOpenShiftReconciler(namespaceWithMCS(modelCacheNamespace, "s0:c29,c4"))
	seedModelCacheReadinessObjects(t, r, "s0:c29,c4")
	err := r.checkModelCacheReadiness(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
}

func TestCheckModelCacheReadiness_MCSMismatch(t *testing.T) {
	g := NewWithT(t)
	r := newOpenShiftReconciler(namespaceWithMCS(modelCacheNamespace, "s0:c29,c4"))
	seedModelCacheReadinessObjects(t, r, "s0:c240,c768")
	err := r.checkModelCacheReadiness(context.Background())
	g.Expect(err).To(HaveOccurred())
	g.Expect(modelCacheReadinessReason(err)).To(Equal(modelCacheReasonSELinuxMCSMismatch))
}

func TestCheckModelCacheReadiness_DaemonSetMissing(t *testing.T) {
	g := NewWithT(t)
	r := newOpenShiftReconciler(namespaceWithMCS(modelCacheNamespace, "s0:c29,c4"))
	seedModelCacheReadinessObjects(t, r, "")
	err := r.checkModelCacheReadiness(context.Background())
	g.Expect(err).To(HaveOccurred())
	g.Expect(modelCacheReadinessReason(err)).To(Equal(modelCacheReasonResourcesNotReady))
	g.Expect(err.Error()).To(ContainSubstring("DaemonSet kserve-localmodelnode-agent not found"))
}

func TestCheckModelCacheReadiness_SkipsMCSOnKubernetes(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = platformv1alpha1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	ns := namespaceWithMCS("test-ns", "s0:c29,c4")
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns).Build()
	ct := cluster.ClusterTypeKubernetes
	r := &KserveModuleReconciler{
		Client:                cli,
		Scheme:                scheme,
		applicationsNamespace: "test-ns",
		clusterType:           &ct,
	}
	seedModelCacheReadinessObjects(t, r, "")
	err := r.checkModelCacheReadiness(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
}

func TestModelCacheReadinessReason(t *testing.T) {
	g := NewWithT(t)
	g.Expect(modelCacheReadinessReason(fmt.Errorf("generic"))).To(Equal(modelCacheReasonResourcesNotReady))
	g.Expect(modelCacheReadinessReason(newModelCacheReadinessError(modelCacheReasonSELinuxMCSMismatch, "mismatch"))).
		To(Equal(modelCacheReasonSELinuxMCSMismatch))
}
