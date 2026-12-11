package kservemodule_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/deploy"
	odhLabels "github.com/opendatahub-io/odh-platform-utilities/pkg/metadata/labels"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
	"github.com/opendatahub-io/kserve-module/pkg/kservemodule"
	"github.com/opendatahub-io/kserve-module/pkg/kservemodule/fixture"
)

// Record deployment batches while still exercising real API-server application.
type resizeDeployer struct{ fixture.MockDeployer }

func (d *resizeDeployer) Deploy(ctx context.Context, input deploy.DeployInput) error {
	if err := d.MockDeployer.Deploy(ctx, input); err != nil {
		return err
	}
	return kservemodule.NewDeployer().Deploy(ctx, input)
}

var _ = DescribeTable("ModelCache capacity", func(ctx SpecContext, target, blocker string) {
	cli := testEnv.Client
	workDir := GinkgoT().TempDir()
	fixture.WriteMinimalManifests(workDir)
	path := filepath.Join(workDir, kservemodule.KserveComponentName, kservemodule.ModelCacheManifestSourcePath)
	Expect(os.MkdirAll(path, 0o750)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(path, "kustomization.yaml"), []byte("resources:\n- agent.yaml\n"), 0o600)).To(Succeed())
	agent, err := os.ReadFile(filepath.Join(fixture.ProjectRoot(), "..", "config", "localmodelnodes", "manager.yaml"))
	Expect(err).NotTo(HaveOccurred())
	Expect(os.WriteFile(filepath.Join(path, "agent.yaml"), agent, 0o600)).To(Succeed())
	saved := testEnv.Reconciler.WorkDir()
	testEnv.Reconciler.SetWorkDir(workDir)
	recorder := &resizeDeployer{}
	testEnv.Reconciler.Deployer = recorder
	DeferCleanup(func() { testEnv.Reconciler.SetWorkDir(saved) })
	fixture.CreateCRD(ctx, cli, "serving.kserve.io", "v1alpha1", "LocalModelNodeGroup", apiextensionsv1.ClusterScoped)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "model-serving-cache",
		Labels: map[string]string{odhLabels.PlatformPartOf: kservemodule.KserveComponentName}}}
	Expect(client.IgnoreAlreadyExists(cli.Create(ctx, ns))).To(Succeed())
	Expect(cli.Get(ctx, client.ObjectKeyFromObject(ns), ns)).To(Succeed())
	ns.Annotations = map[string]string{"openshift.io/sa.scc.mcs": "s0:c1,c2"}
	Expect(cli.Update(ctx, ns)).To(Succeed())
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "kserve-localmodelnode-pv"}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "kserve-localmodelnode-pvc", Namespace: ns.Name}}
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "kserve-localmodelnode-agent", Namespace: ns.Name}}
	group := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "serving.kserve.io/v1alpha1", "kind": "LocalModelNodeGroup",
		"metadata": map[string]any{"name": "workers"}}}
	cr := fixture.KserveCR()
	// Dashboard tests can leave their namespace terminating in envtest.
	cr.Spec.EnableLLMInferenceServiceConsoleDashboards = ptr.To(false)
	cr.Spec.ModelCache = &platformv1alpha1.ModelCacheSpec{
		ManagementState: common.Managed, CacheSize: ptr.To(resource.MustParse("100Gi")),
		NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"test.kserve.io/cache": "worker"}},
	}
	Expect(cli.Create(ctx, cr)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		deleteAndWaitGone(ctx, cr)
		for _, obj := range []client.Object{ds, pvc, pv, group} {
			if err := cli.Get(ctx, client.ObjectKeyFromObject(obj), obj); k8serr.IsNotFound(err) {
				continue
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			obj.SetFinalizers(nil) // envtest has no garbage collector or storage controllers.
			Expect(cli.Update(ctx, obj)).To(Succeed())
			Expect(client.IgnoreNotFound(cli.Delete(ctx, obj))).To(Succeed())
		}
	})
	Eventually(func(g Gomega) {
		for _, obj := range []client.Object{pv, pvc, ds} {
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		}
	}).WithContext(ctx).WithTimeout(30 * time.Second).Should(Succeed())
	pv.Spec.ClaimRef = &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID}
	Expect(cli.Update(ctx, pv)).To(Succeed())
	oldPVC, oldPV, oldDS := pvc.UID, pv.UID, ds.UID
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "resize-blocker", Namespace: ns.Name}}
	if blocker == "consumer" {
		pod.Spec = corev1.PodSpec{
			Containers: []corev1.Container{{Name: "debug", Image: "busybox"}},
			Volumes: []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc.Name},
			}}},
		}
		Expect(cli.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(cli.Delete(ctx, pod))).To(Succeed()) })
	}
	if blocker == "pending" {
		ds.Finalizers = append(ds.Finalizers, "test.kserve.io/hold")
		Expect(cli.Update(ctx, ds)).To(Succeed())
	}
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := cli.Get(ctx, client.ObjectKeyFromObject(cr), cr); err != nil {
			return err
		}
		cr.Spec.ModelCache.CacheSize = ptr.To(resource.MustParse(target))
		cr.Spec.ConfidentialContainers = &platformv1alpha1.ConfidentialContainersConfig{InitData: "resize-isolation"}
		return cli.Update(ctx, cr)
	})).To(Succeed())
	if blocker != "" {
		Eventually(func(g Gomega) {
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
			g.Expect(cr.Status.ObservedGeneration).To(Equal(cr.Generation))
			condition := fixture.FindCondition(cr, string(common.ConditionTypeProvisioningSucceeded))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			if blocker == "consumer" {
				g.Expect(condition.Message).To(ContainSubstring("unexpected Pod"))
			} else {
				g.Expect(condition.Message).To(ContainSubstring("node agents"))
			}
			seen := false
			for _, call := range recorder.GetCalls() {
				if call.Owner == nil || call.Owner.GetGeneration() != cr.Generation {
					continue
				}
				seen = true
				for _, res := range call.Resources {
					g.Expect(res.GetName()).NotTo(BeElementOf(ds.Name, pvc.Name, pv.Name, group.GetName()))
				}
			}
			g.Expect(seen).To(BeTrue(), "other components must reach the deployer")
			cm := &corev1.ConfigMap{}
			g.Expect(cli.Get(ctx, client.ObjectKey{Name: "inferenceservice-config", Namespace: "opendatahub"}, cm)).To(Succeed())
			g.Expect(cm.Data["confidentialBareMetal"]).To(ContainSubstring("resize-isolation"))
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
			g.Expect(ds.UID).To(Equal(oldDS))
			if blocker == "consumer" {
				g.Expect(ds.DeletionTimestamp).To(BeNil())
				g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
				g.Expect(pvc.UID).To(Equal(oldPVC))
				g.Expect(pvc.DeletionTimestamp).To(BeNil())
			} else {
				g.Expect(ds.DeletionTimestamp).NotTo(BeNil())
			}
		}).WithContext(ctx).WithTimeout(30 * time.Second).Should(Succeed())
		if blocker == "consumer" {
			Expect(cli.Delete(ctx, pod)).To(Succeed()) // Recovery must use the controller's retries.
		}
	}
	Eventually(func(g Gomega) {
		allLive := true
		for _, obj := range []client.Object{ds, pvc, pv} {
			if err := cli.Get(ctx, client.ObjectKeyFromObject(obj), obj); k8serr.IsNotFound(err) {
				allLive = false
				continue
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			if !obj.GetDeletionTimestamp().IsZero() {
				allLive = false
				obj.SetFinalizers(nil) // Simulate GC/PVC protection completing deletion.
				g.Expect(cli.Update(ctx, obj)).To(Succeed())
			}
		}
		g.Expect(allLive).To(BeTrue(), "waiting for fresh, live DaemonSet/PVC/PV reads")
		g.Expect(pvc.UID).NotTo(Equal(oldPVC))
		g.Expect(pv.UID).NotTo(Equal(oldPV))
		g.Expect(ds.UID).NotTo(Equal(oldDS))
		g.Expect(pvc.Spec.Resources.Requests.Storage().Cmp(resource.MustParse(target))).To(BeZero())
		g.Expect(pv.Spec.Capacity.Storage().Cmp(resource.MustParse(target))).To(BeZero())
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(group), group)).To(Succeed())
		limit, _, err := unstructured.NestedString(group.Object, "spec", "storageLimit")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(limit).To(Equal(target))
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
		condition := fixture.FindCondition(cr, string(common.ConditionTypeProvisioningSucceeded))
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
	}).WithContext(ctx).WithTimeout(30 * time.Second).Should(Succeed())
},
	Entry("growth", "200Gi", ""),
	Entry("shrink", "50Gi", ""),
	Entry("pending teardown isolation", "200Gi", "pending"),
	Entry("unexpected consumer isolation", "200Gi", "consumer"),
)
