package kservemodule

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	"github.com/opendatahub-io/odh-platform-utilities/pkg/controller/conditions"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
)

const (
	ConditionKServeReady            = "KServeReady"
	ConditionModelControllerReady   = "ModelControllerReady"
	ConditionWVAReady               = "WVAReady"
	ConditionModelExpressReady      = "ModelExpressReady"
	ConditionModelCacheReady        = "ModelCacheReady"
	ConditionDependenciesAvailable  = "DependenciesAvailable"
	ConditionTracingConfigAvailable = "TracingConfigAvailable"
	// Availability describes what can be configured. InferenceService reports
	// actual configuration through AuditLoggingConfigured on each workload.
	ConditionISVCAuditLoggingAvailable         = "InferenceServiceAuditLoggingAvailable"
	ConditionLLMISVCAuditLoggingAvailable      = "LLMInferenceServiceAuditLoggingAvailable"
	ConditionLLMISVCCustomAuditFieldsAvailable = "LLMInferenceServiceCustomAuditFieldsAvailable"
	ConditionLLMISVCOCSFAuditLoggingAvailable  = "LLMInferenceServiceOCSFAuditLoggingAvailable"
	ConditionLLMISVCOCSFAuditLoggingReady      = "LLMInferenceServiceOCSFAuditLoggingReady"
	legacyConditionAuditLoggingReady           = "AuditLoggingReady"

	// ReasonDeletionBlocked is the Degraded reason used when Kserve CR deletion
	// is held back by resources that cannot yet be removed.
	ReasonDeletionBlocked = "DeletionBlocked"

	// ReasonRemovalBlocked is the reason used when a component set to Removed
	// stays deployed because resources only it can finalize still exist.
	ReasonRemovalBlocked = "RemovalBlocked"
)

func newConditionManager(kserve *platformv1alpha1.Kserve) *conditions.Manager {
	// Drop the old, unscoped condition so an upgrade cannot leave a misleading
	// AuditLoggingReady=False next to a working InferenceService audit path.
	kserve.SetConditions(slices.DeleteFunc(slices.Clone(kserve.GetConditions()), func(c common.Condition) bool {
		return c.Type == legacyConditionAuditLoggingReady
	}))
	return conditions.NewManager(kserve,
		string(common.ConditionTypeReady),
		string(common.ConditionTypeProvisioningSucceeded),
		ConditionKServeReady,
		ConditionModelControllerReady,
		ConditionWVAReady,
		ConditionModelExpressReady,
		ConditionModelCacheReady,
		ConditionDependenciesAvailable,
		ConditionTracingConfigAvailable,
	)
}

func applyAuditLoggingCapabilityConditions(condMgr *conditions.Manager, kserve *platformv1alpha1.Kserve, capabilities auditLoggingCapabilities) {
	if platformv1alpha1.GetManagementState(kserve) == common.Removed {
		condMgr.MarkFalse(ConditionISVCAuditLoggingAvailable,
			conditions.WithSeverity(common.ConditionSeverityInfo),
			conditions.WithReason("KServeRemoved"),
			conditions.WithMessage("InferenceService audit logging is unavailable while KServe is Removed"),
			conditions.WithObservedGeneration(kserve.Generation))
	} else {
		condMgr.MarkTrue(ConditionISVCAuditLoggingAvailable,
			conditions.WithReason("BuiltInSupport"),
			conditions.WithMessage("InferenceService audit logging is built into KServe; check each InferenceService AuditLoggingConfigured condition"),
			conditions.WithObservedGeneration(kserve.Generation))
	}

	for _, capability := range []struct {
		typeName string
		err      error
	}{
		{ConditionLLMISVCCustomAuditFieldsAvailable, capabilities.customFieldsErr},
		{ConditionLLMISVCOCSFAuditLoggingAvailable, capabilities.ocsfErr},
	} {
		if capability.err != nil {
			condMgr.MarkFalse(capability.typeName,
				conditions.WithSeverity(common.ConditionSeverityInfo),
				conditions.WithReason("CRDSchemaUnavailable"),
				conditions.WithMessage("%s", capability.err.Error()),
				conditions.WithObservedGeneration(kserve.Generation))
		} else {
			condMgr.MarkTrue(capability.typeName,
				conditions.WithReason("CRDSchemaSupported"),
				conditions.WithObservedGeneration(kserve.Generation))
		}
	}

	switch {
	case capabilities.ocsfErr == nil && capabilities.customFieldsErr == nil:
		condMgr.MarkTrue(ConditionLLMISVCAuditLoggingAvailable,
			conditions.WithReason("OCSFAndCustomFieldsAvailable"),
			conditions.WithMessage("TelemetryPolicy OCSF and custom audit fields are supported by the installed CRD schemas"),
			conditions.WithObservedGeneration(kserve.Generation))
	case capabilities.ocsfErr == nil:
		condMgr.MarkTrue(ConditionLLMISVCAuditLoggingAvailable,
			conditions.WithReason("OCSFOnly"),
			conditions.WithMessage("TelemetryPolicy OCSF is supported; custom audit fields are unavailable: %s", capabilities.customFieldsErr),
			conditions.WithObservedGeneration(kserve.Generation))
	case capabilities.customFieldsErr == nil:
		condMgr.MarkTrue(ConditionLLMISVCAuditLoggingAvailable,
			conditions.WithReason("CustomFieldsOnly"),
			conditions.WithMessage("Custom audit fields are supported; OCSF is unavailable: %s. Configure Authorino and a TelemetryPolicy to use custom fields", capabilities.ocsfErr),
			conditions.WithObservedGeneration(kserve.Generation))
	default:
		condMgr.MarkFalse(ConditionLLMISVCAuditLoggingAvailable,
			conditions.WithSeverity(common.ConditionSeverityInfo),
			conditions.WithReason("NoAuditLoggingCapability"),
			conditions.WithMessage("OCSF unavailable: %s; custom fields unavailable: %s", capabilities.ocsfErr, capabilities.customFieldsErr),
			conditions.WithObservedGeneration(kserve.Generation))
	}
}

func applyOCSFAuditLoggingCondition(condMgr *conditions.Manager, kserve *platformv1alpha1.Kserve, condition *auditLoggingCondition) {
	if condition != nil {
		condMgr.MarkFalse(ConditionLLMISVCOCSFAuditLoggingReady,
			conditions.WithSeverity(common.ConditionSeverityInfo),
			conditions.WithReason(condition.reason),
			conditions.WithMessage("%s", condition.message),
			conditions.WithObservedGeneration(kserve.Generation))
		return
	}
	if kserve.Spec.AuditLoggingProfile != platformv1alpha1.AuditProfileMetadata {
		condMgr.MarkTrue(ConditionLLMISVCOCSFAuditLoggingReady,
			conditions.WithReason(reasonAuditLoggingDisabled),
			conditions.WithObservedGeneration(kserve.Generation))
		return
	}
	condMgr.MarkTrue(ConditionLLMISVCOCSFAuditLoggingReady,
		conditions.WithReason(reasonAuditLoggingEnforced),
		conditions.WithObservedGeneration(kserve.Generation))
}

func applyDependencyConditions(condMgr *conditions.Manager, result dependencyResult) {
	slices.Sort(result.allReasons)

	// DependenciesAvailable: only deps with availabilitySeverity != availSeverityNone contribute.
	// Severity=Info keeps IsHappy()=True (findUnhappyDependent skips non-Error severities).
	if len(result.availReasons) > 0 {
		worstSeverity := common.ConditionSeverityInfo
		msgs := make([]string, 0, len(result.availReasons))
		for _, ar := range result.availReasons {
			msgs = append(msgs, ar.message)
			if ar.severity == common.ConditionSeverityError {
				worstSeverity = common.ConditionSeverityError
			}
		}
		slices.Sort(msgs)
		condMgr.MarkFalse(ConditionDependenciesAvailable,
			conditions.WithSeverity(worstSeverity),
			conditions.WithReason("DependencyDegraded"),
			conditions.WithMessage("%s", strings.Join(msgs, "; ")))
	} else {
		condMgr.MarkTrue(ConditionDependenciesAvailable,
			conditions.WithReason("AllDependenciesMet"))
	}

	// Degraded: any failure contributes, severity escalates if Error-level deps failed
	if hasCriticalFailure(result) {
		var criticalMsgs []string
		for _, ar := range result.availReasons {
			if ar.severity == common.ConditionSeverityError {
				criticalMsgs = append(criticalMsgs, ar.message)
			}
		}
		slices.Sort(criticalMsgs)
		condMgr.MarkTrue(string(common.ConditionTypeDegraded),
			conditions.WithSeverity(common.ConditionSeverityError),
			conditions.WithReason("MissingCriticalDependency"),
			conditions.WithMessage("%s", strings.Join(criticalMsgs, "; ")))
	} else if len(result.allReasons) > 0 {
		condMgr.MarkFalse(string(common.ConditionTypeDegraded),
			conditions.WithSeverity(common.ConditionSeverityInfo),
			conditions.WithReason("MissingOptionalDependency"),
			conditions.WithMessage("%s", strings.Join(result.allReasons, "; ")))
	} else {
		condMgr.MarkFalse(string(common.ConditionTypeDegraded),
			conditions.WithSeverity(common.ConditionSeverityInfo),
			conditions.WithReason("NoDegradation"))
	}

	for group, reasons := range result.groupReasons {
		slices.Sort(reasons)
		if len(reasons) > 0 {
			condMgr.MarkFalse(group,
				conditions.WithSeverity(common.ConditionSeverityInfo),
				conditions.WithReason("PreConditionFailed"),
				conditions.WithMessage("%s", strings.Join(reasons, "; ")))
		} else {
			condMgr.MarkTrue(group,
				conditions.WithSeverity(common.ConditionSeverityInfo))
		}
	}
}

func applyProvisioningCondition(condMgr *conditions.Manager, componentErrors map[string]error) {
	if len(componentErrors) == 0 {
		condMgr.MarkTrue(string(common.ConditionTypeProvisioningSucceeded),
			conditions.WithReason("AllResourcesApplied"))
		return
	}

	msgs := make([]string, 0, len(componentErrors))
	for _, name := range slices.Sorted(maps.Keys(componentErrors)) {
		msgs = append(msgs, name+": "+componentErrors[name].Error())
	}
	condMgr.MarkFalse(string(common.ConditionTypeProvisioningSucceeded),
		conditions.WithReason("DeployFailed"),
		conditions.WithMessage("%s", strings.Join(msgs, "; ")))
}

func applyTracingConfigCondition(condMgr *conditions.Manager, generation int64, err error) {
	observedGeneration := conditions.WithObservedGeneration(generation)
	if err == nil {
		condMgr.MarkTrue(ConditionTracingConfigAvailable,
			conditions.WithReason("TracingConfigAvailable"), observedGeneration)
		return
	}
	condMgr.MarkFalse(ConditionTracingConfigAvailable,
		conditions.WithSeverity(common.ConditionSeverityInfo),
		conditions.WithReason("TracingConfigUnavailable"),
		conditions.WithMessage("platform tracing configuration unavailable: %s", err),
		observedGeneration)
}

func (r *KserveModuleReconciler) updateComponentReadiness(ctx context.Context, kserve *platformv1alpha1.Kserve, condMgr *conditions.Manager) {
	ns := r.getApplicationsNamespace()
	isXKS := r.isKubernetes(ctx)

	if err := checkKServeReadiness(ctx, r.Client, ns, isXKS); err != nil {
		condMgr.MarkFalse(ConditionKServeReady,
			conditions.WithReason("DeploymentNotReady"),
			conditions.WithMessage("%s", err.Error()))
	} else if err := checkPresetsPresent(ctx, r.Client, ns, r.expectedPresets); err != nil {
		condMgr.MarkFalse(ConditionKServeReady,
			conditions.WithReason("PresetsMissing"),
			conditions.WithMessage("%s", err.Error()))
	} else {
		condMgr.MarkTrue(ConditionKServeReady,
			conditions.WithReason("AllDeploymentsAvailable"))
	}

	if err := checkModelControllerReadiness(ctx, r.Client, ns, isXKS); err != nil {
		condMgr.MarkFalse(ConditionModelControllerReady,
			conditions.WithReason("DeploymentNotReady"),
			conditions.WithMessage("%s", err.Error()))
	} else {
		condMgr.MarkTrue(ConditionModelControllerReady,
			conditions.WithReason("AllDeploymentsAvailable"))
	}

	condMgr.ClearCondition(ConditionWVAReady)

	if isModelExpressEnabled(kserve) {
		if err := checkModelExpressReadiness(ctx, r.Client, ns); err != nil {
			condMgr.MarkFalse(ConditionModelExpressReady,
				conditions.WithReason("DeploymentNotReady"),
				conditions.WithMessage("%s", err.Error()))
		} else {
			condMgr.MarkTrue(ConditionModelExpressReady,
				conditions.WithReason("AllDeploymentsAvailable"))
		}
	} else if blockers := r.removalBlockers[ModelExpressComponentName]; len(blockers) > 0 {
		condMgr.MarkFalse(ConditionModelExpressReady,
			conditions.WithReason(ReasonRemovalBlocked),
			conditions.WithMessage("removal waits for ModelExpressServers holding %s to be deleted: %s",
				modelExpressAuthDelegatorFinalizer, strings.Join(blockers, ", ")))
	} else {
		condMgr.ClearCondition(ConditionModelExpressReady)
	}

	if !isModelCacheEnabled(kserve) {
		condMgr.ClearCondition(ConditionModelCacheReady)
	} else if err := r.checkModelCacheReadiness(ctx); err != nil {
		condMgr.MarkFalse(ConditionModelCacheReady,
			conditions.WithReason(modelCacheReadinessReason(err)),
			conditions.WithMessage("%s", err.Error()))
	} else {
		condMgr.MarkTrue(ConditionModelCacheReady,
			conditions.WithReason("ResourcesReady"))
	}
}

func (r *KserveModuleReconciler) updateStatus(ctx context.Context, kserve *platformv1alpha1.Kserve, condMgr *conditions.Manager) error {
	releaseErr := r.setReleaseStatus(ctx, kserve)
	condMgr.Sort()

	if condMgr.IsHappy() {
		kserve.Status.Phase = common.PhaseReady
		for i := range kserve.Status.Conditions {
			if kserve.Status.Conditions[i].Type == string(common.ConditionTypeReady) {
				kserve.Status.Conditions[i].Reason = ""
				break
			}
		}
	} else {
		kserve.Status.Phase = common.PhaseNotReady
	}

	// Persist condition changes even when release discovery needs a retry.
	return errors.Join(releaseErr, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &platformv1alpha1.Kserve{}
		if err := r.Get(ctx, types.NamespacedName{Name: kserve.Name}, latest); err != nil {
			if k8serr.IsNotFound(err) {
				ctrl.LoggerFrom(ctx).Info("CR deleted, skipping status update")
				return nil
			}
			return err
		}
		kserve.Status.ObservedGeneration = kserve.Generation
		if equality.Semantic.DeepEqual(latest.Status, kserve.Status) {
			return nil
		}
		latest.Status = kserve.Status
		return r.Status().Update(ctx, latest)
	}))
}

func (r *KserveModuleReconciler) setReleaseStatus(ctx context.Context, kserve *platformv1alpha1.Kserve) error {
	// The modelcontroller component_metadata.yaml only lists serving runtime
	// releases (OVMS, MLServer, Caikit, ...). On XKS those runtimes are not
	// installed, so exclude them from status.releases.
	componentDirs := []string{KserveComponentName}
	if !r.isKubernetes(ctx) {
		componentDirs = append(componentDirs, OdhModelControllerComponentName)
	}

	releases, err := loadComponentReleases(r.ManifestsTemplatePath, componentDirs)
	if err != nil {
		ctrl.Log.Error(err, "failed to load component releases")
		return nil
	}

	v, err := r.getPlatformVersion(ctx)
	if err != nil {
		return err
	}
	if v != "" {
		releases = append(releases, common.ComponentRelease{
			Name:    "platform",
			Version: v,
		})
	}

	kserve.SetReleaseStatus(common.ComponentReleaseStatus{Releases: releases})
	return nil
}
