package kservemodule

import (
	"context"
	"errors"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/cluster"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/conditions"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/deploy"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
)

func TestReconcilePlatformConfigReadFailureClearsReady(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cr := &platformv1alpha1.Kserve{ObjectMeta: metav1.ObjectMeta{
		Name: platformv1alpha1.KserveInstanceName, Generation: 1,
		Finalizers: []string{ModuleFinalizerName},
	}}
	markAllHealthy(newConditionManager(cr))
	cr.Status.Phase = common.PhaseReady
	cr.Status.ObservedGeneration = cr.Generation
	cr.Generation++ // A spec update has not yet been applied.
	cr.Spec.EnableLLMInferenceServiceConsoleDashboards = ptr.To(false)
	r := newReconcilerWithFakeClient()
	g.Expect(apiextensionsv1.AddToScheme(r.Scheme)).To(Succeed())
	cli := fake.NewClientBuilder().WithScheme(r.Scheme).WithStatusSubresource(cr).WithObjects(cr).Build()
	readErr := errors.New("temporary platform ConfigMap read failure")
	r.Client = interceptor.NewClient(cli, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == platformVersionConfigMap {
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r.apiReader = cli
	r.SetClusterType(cluster.ClusterTypeOpenShift)
	r.Deployer = unexpectedDeployer{t: t}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cr)})
	g.Expect(errors.Is(err, readErr)).To(BeTrue())
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
	g.Expect(cr.Status.ObservedGeneration).To(Equal(cr.Generation))
	g.Expect(cr.Status.Phase).To(Equal(common.PhaseNotReady))
	for _, conditionType := range []common.ConditionType{common.ConditionTypeReady, common.ConditionTypeProvisioningSucceeded} {
		condition := conditions.FindStatusCondition(cr, string(conditionType))
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(condition.Message).To(ContainSubstring(readErr.Error()))
	}
}

func TestUpdateStatusRetriesLatePlatformConfigReadFailure(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	cr := &platformv1alpha1.Kserve{ObjectMeta: metav1.ObjectMeta{Name: platformv1alpha1.KserveInstanceName}}
	condMgr := newConditionManager(cr)
	markAllHealthy(condMgr)
	cr.Status.Phase = common.PhaseReady
	previous := common.ComponentReleaseStatus{Releases: []common.ComponentRelease{{Name: "platform", Version: "9.1.0"}}}
	cr.SetReleaseStatus(previous)
	r := newReconcilerWithFakeClient()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: platformVersionConfigMap, Namespace: r.getApplicationsNamespace()}, Data: map[string]string{platformVersionConfigMapKey: "9.2.0"}}
	cli := fake.NewClientBuilder().WithScheme(r.Scheme).WithStatusSubresource(cr).WithObjects(cr, cm).Build()
	readErr := errors.New("temporary release-status ConfigMap read failure")
	reads := 0
	r.Client = interceptor.NewClient(cli, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && key.Name == platformVersionConfigMap {
				reads++
				if reads == 2 {
					return readErr
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r.SetClusterType(cluster.ClusterTypeOpenShift)

	prefix, err := r.getVersionPrefix(ctx, cr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(prefix).To(Equal("v9-2-0"))
	g.Expect(errors.Is(r.updateStatus(ctx, cr, condMgr), readErr)).To(BeTrue())
	g.Expect(reads).To(Equal(2))
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
	g.Expect(cr.GetReleaseStatus()).To(Equal(&previous))
	g.Expect(cr.Status.Phase).To(Equal(common.PhaseReady))
	g.Expect(r.updateStatus(ctx, cr, newConditionManager(cr))).To(Succeed())
	g.Expect(cr.GetReleaseStatus().Releases).To(ContainElement(common.ComponentRelease{Name: "platform", Version: "9.2.0"}))
}

type unexpectedDeployer struct{ t *testing.T }

func (d unexpectedDeployer) Deploy(context.Context, deploy.DeployInput) error {
	d.t.Fatal("must not deploy after a platform ConfigMap read failure")
	return nil
}

func TestNewConditionManager_InitializesConditions(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	g.Expect(condMgr.GetCondition(string(common.ConditionTypeReady))).ShouldNot(BeNil())
	g.Expect(condMgr.GetCondition(string(common.ConditionTypeProvisioningSucceeded))).ShouldNot(BeNil())
	g.Expect(condMgr.GetCondition(ConditionKServeReady)).ShouldNot(BeNil())
	g.Expect(condMgr.GetCondition(ConditionModelControllerReady)).ShouldNot(BeNil())
	g.Expect(condMgr.GetCondition(ConditionTracingConfigAvailable)).ShouldNot(BeNil())
}

func TestApplyProvisioningCondition_Success(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	applyProvisioningCondition(condMgr, nil)

	cond := condMgr.GetCondition(string(common.ConditionTypeProvisioningSucceeded))
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).Should(Equal("AllResourcesApplied"))
}

func TestApplyProvisioningCondition_Failure(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	errs := map[string]error{
		"kserve": fmt.Errorf("render failed"),
	}
	applyProvisioningCondition(condMgr, errs)

	cond := condMgr.GetCondition(string(common.ConditionTypeProvisioningSucceeded))
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).Should(Equal("DeployFailed"))
}

func TestApplyTracingConfigCondition(t *testing.T) {
	g := NewWithT(t)
	kserve := &platformv1alpha1.Kserve{}
	kserve.Generation = 7
	condMgr := newConditionManager(kserve)
	applyDependencyConditions(condMgr, dependencyResult{
		allReasons: []string{"optional dependency unavailable"},
	})

	applyTracingConfigCondition(condMgr, kserve.Generation, fmt.Errorf("monitoring unavailable"))

	cond := condMgr.GetCondition(ConditionTracingConfigAvailable)
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(cond.Severity).Should(Equal(common.ConditionSeverityInfo))
	g.Expect(cond.Reason).Should(Equal("TracingConfigUnavailable"))
	g.Expect(cond.Message).Should(ContainSubstring("monitoring unavailable"))
	g.Expect(cond.ObservedGeneration).Should(Equal(int64(7)))

	degraded := condMgr.GetCondition(string(common.ConditionTypeDegraded))
	g.Expect(degraded.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(degraded.Reason).Should(Equal("MissingOptionalDependency"))
	g.Expect(degraded.Message).Should(ContainSubstring("optional dependency unavailable"))

	applyTracingConfigCondition(condMgr, kserve.Generation, nil)
	cond = condMgr.GetCondition(ConditionTracingConfigAvailable)
	g.Expect(cond.Status).Should(Equal(metav1.ConditionTrue))
	g.Expect(cond.ObservedGeneration).Should(Equal(int64(7)))
}

func TestApplyDependencyConditions_NoDegradation(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	applyDependencyConditions(condMgr, dependencyResult{})

	cond := condMgr.GetCondition(string(common.ConditionTypeDegraded))
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
}

func TestApplyDependencyConditions_Degraded(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	applyDependencyConditions(condMgr, dependencyResult{
		allReasons: []string{"Istio CRD not found"},
	})

	cond := condMgr.GetCondition(string(common.ConditionTypeDegraded))
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(cond.Severity).Should(Equal(common.ConditionSeverityInfo))
}

func markAllHealthy(condMgr *conditions.Manager) {
	condMgr.MarkTrue(string(common.ConditionTypeProvisioningSucceeded),
		conditions.WithReason("AllResourcesApplied"))
	condMgr.MarkTrue(ConditionKServeReady,
		conditions.WithReason("AllDeploymentsAvailable"))
	condMgr.MarkTrue(ConditionModelControllerReady,
		conditions.WithReason("AllDeploymentsAvailable"))
	condMgr.MarkTrue(ConditionModelCacheReady,
		conditions.WithReason("Disabled"))
	condMgr.MarkTrue(ConditionDependenciesAvailable,
		conditions.WithReason("AllDependenciesMet"))
	condMgr.MarkTrue(ConditionTracingConfigAvailable,
		conditions.WithReason("TracingConfigAvailable"))
	condMgr.ClearCondition(ConditionWVAReady)
	condMgr.ClearCondition(ConditionModelExpressReady)
}

func TestHappyCondition_AllHealthy(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	g.Expect(condMgr.IsHappy()).Should(BeTrue())
}

func TestHappyCondition_DeploymentNotReady(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	condMgr.MarkFalse(ConditionKServeReady,
		conditions.WithReason("DeploymentNotReady"))

	g.Expect(condMgr.IsHappy()).Should(BeFalse())
}

func TestHappyCondition_DependenciesNotAvailable(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	condMgr.MarkFalse(ConditionDependenciesAvailable,
		conditions.WithReason("DependencyDegraded"))

	g.Expect(condMgr.IsHappy()).Should(BeFalse())
}

func depResultWithAvail(severity common.ConditionSeverity, msg string) dependencyResult {
	return dependencyResult{
		availReasons: []availabilityReason{{severity: severity, message: msg}},
		allReasons:   []string{msg},
	}
}

func TestApplyDependencyConditions_AvailInfoKeepsReady(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	applyDependencyConditions(condMgr, depResultWithAvail(common.ConditionSeverityInfo, "LWS operator degraded"))

	depCond := condMgr.GetCondition(ConditionDependenciesAvailable)
	g.Expect(depCond).ShouldNot(BeNil())
	g.Expect(depCond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(depCond.Severity).Should(Equal(common.ConditionSeverityInfo))

	g.Expect(condMgr.IsHappy()).Should(BeTrue())
}

func TestApplyDependencyConditions_AvailErrorBreaksReady(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	applyDependencyConditions(condMgr, depResultWithAvail(common.ConditionSeverityError, "cert-manager CRD not found"))

	depCond := condMgr.GetCondition(ConditionDependenciesAvailable)
	g.Expect(depCond).ShouldNot(BeNil())
	g.Expect(depCond.Status).Should(Equal(metav1.ConditionFalse))

	g.Expect(condMgr.IsHappy()).Should(BeFalse())
}

func TestApplyDependencyConditions_MixedSeverityUsesWorst(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	applyDependencyConditions(condMgr, dependencyResult{
		availReasons: []availabilityReason{
			{severity: common.ConditionSeverityInfo, message: "LWS operator degraded"},
			{severity: common.ConditionSeverityError, message: "cert-manager CRD not found"},
		},
		allReasons: []string{"LWS operator degraded", "cert-manager CRD not found"},
	})

	depCond := condMgr.GetCondition(ConditionDependenciesAvailable)
	g.Expect(depCond).ShouldNot(BeNil())
	g.Expect(depCond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(depCond.Severity).Should(Equal(common.ConditionSeverityError))

	degradedCond := condMgr.GetCondition(string(common.ConditionTypeDegraded))
	g.Expect(degradedCond).ShouldNot(BeNil())
	g.Expect(degradedCond.Status).Should(Equal(metav1.ConditionTrue))
	g.Expect(degradedCond.Message).Should(ContainSubstring("cert-manager"))
	g.Expect(degradedCond.Message).ShouldNot(ContainSubstring("LWS"))

	g.Expect(condMgr.IsHappy()).Should(BeFalse())
}

func TestDegradedDoesNotAffectReady(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	applyDependencyConditions(condMgr, dependencyResult{
		allReasons: []string{"optional dep missing"},
	})

	g.Expect(condMgr.IsHappy()).Should(BeTrue())
}

func TestApplyDependencyConditions_GroupCondition(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	applyDependencyConditions(condMgr, dependencyResult{
		groupReasons: map[string][]string{
			conditionLLMISVCDeps: {"RHCL not installed", "cert-manager not installed"},
		},
	})

	cond := condMgr.GetCondition(conditionLLMISVCDeps)
	g.Expect(cond).ShouldNot(BeNil())
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
	g.Expect(cond.Severity).Should(Equal(common.ConditionSeverityInfo))
	g.Expect(cond.Message).Should(ContainSubstring("RHCL"))
}

func TestGroupConditionDoesNotAffectReady(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)
	markAllHealthy(condMgr)

	applyDependencyConditions(condMgr, dependencyResult{
		groupReasons: map[string][]string{
			conditionLLMISVCDeps:       {"RHCL not installed"},
			conditionLLMISVCWideEPDeps: {"LWS not installed"},
		},
	})

	g.Expect(condMgr.IsHappy()).Should(BeTrue())
}

func TestGroupConditionsSetByApply(t *testing.T) {
	g := NewWithT(t)

	kserve := &platformv1alpha1.Kserve{}
	condMgr := newConditionManager(kserve)

	g.Expect(condMgr.GetCondition(conditionLLMISVCDeps)).Should(BeNil(),
		"group conditions should not be registered as dependents")

	applyDependencyConditions(condMgr, dependencyResult{
		groupReasons: map[string][]string{
			conditionLLMISVCDeps: {"RHCL not installed"},
		},
	})

	cond := condMgr.GetCondition(conditionLLMISVCDeps)
	g.Expect(cond).ShouldNot(BeNil(), "group condition should be set after apply")
	g.Expect(cond.Status).Should(Equal(metav1.ConditionFalse))
}
