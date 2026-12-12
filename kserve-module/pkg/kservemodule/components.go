package kservemodule

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/odh-platform-utilities/api/common"
	odhLabels "github.com/opendatahub-io/odh-platform-utilities/pkg/metadata/labels"

	platformv1alpha1 "github.com/opendatahub-io/kserve-module/pkg/apis/v1alpha1"
)

type componentConfig struct {
	name              string
	manifestName      string // overrides name for manifest directory lookup; defaults to name if empty
	sourcePath        string
	sourcePathXKS     string
	certManagerParams bool // writes the cert-manager keys into the xKS overlay's params.env
	imageMap          map[string]string
	extraParams       func(kserve *platformv1alpha1.Kserve) map[string]string
	postRender        func(ctx context.Context, r *KserveModuleReconciler,
		kserve *platformv1alpha1.Kserve,
		resources []unstructured.Unstructured) ([]unstructured.Unstructured, error)
	enabled         func(kserve *platformv1alpha1.Kserve) bool
	extraCleanup    func(ctx context.Context, r *KserveModuleReconciler) error
	removalBlockers func(ctx context.Context, r *KserveModuleReconciler) ([]string, error)
}

func (c componentConfig) dirName() string {
	if c.manifestName != "" {
		return c.manifestName
	}
	return c.name
}

var components = []componentConfig{
	{
		name:              KserveComponentName,
		sourcePath:        KserveManifestSourcePath,
		sourcePathXKS:     KserveManifestSourcePathXKS,
		certManagerParams: true,
		imageMap:          kserveImageParamMap,
		postRender:        kservePostRender,
	},
	{
		name:              OdhModelControllerComponentName,
		sourcePath:        ModelControllerSourcePath,
		sourcePathXKS:     ModelControllerSourcePathXKS,
		certManagerParams: true,
		imageMap:          modelControllerImageParamMap,
		extraParams:       modelControllerExtraParams,
		postRender:        modelControllerPostRender,
	},
	{
		name:         WVAComponentName,
		sourcePath:   WVAManifestSourcePathOCP,
		imageMap:     map[string]string{},
		enabled:      isWVAEnabled,
		postRender:   wvaPostRender,
		extraCleanup: cleanupWVAComponent,
	},
	{
		name:            ModelExpressComponentName,
		sourcePath:      ModelExpressManifestSourcePath,
		sourcePathXKS:   ModelExpressManifestSourcePathXKS,
		imageMap:        modelExpressImageParamMap,
		enabled:         isModelExpressEnabled,
		removalBlockers: modelExpressRemovalBlockers,
	},
	{
		name:         ModelCacheComponentName,
		manifestName: KserveComponentName,
		sourcePath:   ModelCacheManifestSourcePath,
		imageMap:     modelCacheImageParamMap,
		enabled:      isModelCacheEnabled,
		postRender:   modelCacheComponentPostRender,
		extraCleanup: cleanupModelCacheComponent,
	},
	{
		// No enabled func: CRD check requires API client, handled in postRender.
		name:         ObservabilityComponentName,
		manifestName: KserveComponentName,
		sourcePath:   ObservabilityManifestSourcePath,
		imageMap:     map[string]string{},
		postRender:   observabilityPostRender,
	},
	{
		// No enabled func: namespace check requires API client, handled in postRender.
		name:         ConsoleDashboardsComponentName,
		manifestName: KserveComponentName,
		sourcePath:   ConsoleDashboardsManifestSourcePath,
		imageMap:     map[string]string{},
		postRender:   consoleDashboardsPostRender,
	},
}

func kservePostRender(ctx context.Context, r *KserveModuleReconciler,
	kserve *platformv1alpha1.Kserve,
	resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {

	log := ctrl.LoggerFrom(ctx)
	beforeCount := len(resources)
	resources = filterFastResources(resources)
	if afterCount := len(resources); beforeCount != afterCount {
		log.Info("filtered fast-variant resources", "before", beforeCount, "after", afterCount, "removed", beforeCount-afterCount)
	}

	var err error
	resources, err = customizeKserveConfigMap(resources, kserve)
	if err != nil {
		return nil, fmt.Errorf("customizing configmap: %w", err)
	}

	resources, err = versionedWellKnownLLMInferenceServiceConfigs(resources, r.versionPrefix)
	if err != nil {
		return nil, fmt.Errorf("versioning LLMInferenceServiceConfigs: %w", err)
	}

	// Optimize versioned accelerator preset lifecycle. Skipped during cleanup renders
	// (kserve == nil), which must see the full set to delete it. Hardware filtering runs
	// first so differential versioning never compares presets already excluded.
	if kserve != nil {
		resources = r.filterHardwareUnavailablePresets(ctx, kserve, resources)
		resources = r.dedupeVersionedAcceleratorPresets(ctx, resources)
	}

	cfg, err := r.resolveTracingPlatformConfig(ctx)
	if err != nil {
		log.Error(err, "unable to resolve platform tracing config, leaving tracing presets unchanged")
		r.tracingConfigError = err
		cfg = nil
	}
	var endpoint string
	if cfg == nil {
		log.V(1).Info("platform tracing config unavailable, leaving tracing presets unchanged")
	} else {
		endpoint = upstreamTracingEndpointFromResources(resources)
		if !cfg.Enabled {
			log.V(1).Info("platform tracing disabled, restoring upstream tracing endpoint")
		} else {
			endpoint = cfg.Endpoint
			log.V(1).Info("patched tracing preset with platform collector", "endpoint", cfg.Endpoint, "sampleRatio", cfg.SampleRatio)
			resources, err = patchWellKnownTracingPreset(resources, cfg)
			if err != nil {
				return nil, fmt.Errorf("patch tracing preset: %w", err)
			}
		}
	}

	if kserve != nil {
		// Only shipped presets are readiness requirements. Historical presets are
		// preserved when present but are not readiness requirements.
		r.expectedPresets = wellKnownPresetNames(resources)
		resources, err = r.includeExistingTracingPresets(ctx, resources)
		if err != nil {
			return nil, fmt.Errorf("include existing tracing presets: %w", err)
		}
	}
	if cfg != nil {
		resources, err = patchWellKnownTracingPresetEndpoint(resources, endpoint)
		if err != nil {
			return nil, fmt.Errorf("patch tracing preset endpoint: %w", err)
		}
	}

	return resources, nil
}

func wvaPostRender(ctx context.Context, r *KserveModuleReconciler,
	kserve *platformv1alpha1.Kserve,
	resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {
	return filterOutNamespaces(resources), nil
}

func filterOutNamespaces(resources []unstructured.Unstructured) []unstructured.Unstructured {
	filtered := make([]unstructured.Unstructured, 0, len(resources))
	for i := range resources {
		if resources[i].GetKind() == "Namespace" {
			continue
		}
		filtered = append(filtered, resources[i])
	}
	return filtered
}

func observabilityPostRender(ctx context.Context, r *KserveModuleReconciler,
	_ *platformv1alpha1.Kserve,
	resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {

	log := ctrl.LoggerFrom(ctx)

	reasons := r.checkCRD(ctx, dependencyCheck{
		name:    "PersesDashboard",
		crdName: "persesdashboards.perses.dev",
	})
	if len(reasons) > 0 {
		log.Info("PersesDashboard CRD not available, skipping observability dashboards")
		return nil, nil
	}

	ns := r.getMonitoringNamespace()
	for i := range resources {
		resources[i].SetNamespace(ns)
	}
	log.Info("set monitoring namespace on observability resources", "namespace", ns, "count", len(resources))

	return resources, nil
}

func consoleDashboardsPostRender(ctx context.Context, r *KserveModuleReconciler,
	kserve *platformv1alpha1.Kserve,
	resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {

	log := ctrl.LoggerFrom(ctx)

	if kserve == nil || !ptr.Deref(kserve.Spec.EnableLLMInferenceServiceConsoleDashboards, true) {
		log.Info("EnableLLMInferenceServiceConsoleDashboards is disabled, skipping console dashboards")
		return nil, nil
	}

	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: consoleDashboardsNamespace}, ns); err != nil {
		if client.IgnoreNotFound(err) == nil {
			log.Info("namespace not found, skipping console dashboards", "namespace", consoleDashboardsNamespace)
			return nil, nil
		}
		return nil, fmt.Errorf("checking namespace %s: %w", consoleDashboardsNamespace, err)
	}

	for i := range resources {
		if kind := resources[i].GetKind(); kind != "ConfigMap" {
			return nil, fmt.Errorf("unauthorized resource kind %s in console dashboards manifest", kind)
		}
		resources[i].SetNamespace(consoleDashboardsNamespace)
	}
	log.Info("set namespace on console dashboard resources", "namespace", consoleDashboardsNamespace, "count", len(resources))

	return resources, nil
}

// isWVAEnabled always returns false: WVA is removed from the product in
// RHOAI 3.6 (RHAISTRAT-2756). The WVA componentConfig entry is kept so
// extraCleanup (cleanupWVAComponent) tears down leftovers on clusters
// upgrading from 3.5. defaultCleanup cannot do this after the WVA overlay
// is no longer cloned.
func isWVAEnabled(_ *platformv1alpha1.Kserve) bool {
	return false
}

func isModelExpressEnabled(kserve *platformv1alpha1.Kserve) bool {
	return kserve.Spec.ModelExpress.ManagementState == common.Managed
}

func modelControllerExtraParams(kserve *platformv1alpha1.Kserve) map[string]string {
	nimState := string(common.Removed)
	modelRegistryState := string(common.Removed)
	if platformv1alpha1.GetManagementState(kserve) == common.Managed {
		nimState = string(kserve.Spec.NIM.ManagementState)
		if nimState == "" {
			nimState = string(common.Managed)
		}
		modelRegistryState = string(kserve.Spec.ModelRegistry.ManagementState)
		if modelRegistryState == "" {
			modelRegistryState = string(common.Removed)
		}
	}
	return map[string]string{
		"nim-state":           strings.ToLower(nimState),
		"kserve-state":        strings.ToLower(string(platformv1alpha1.GetManagementState(kserve))),
		"modelregistry-state": strings.ToLower(modelRegistryState),
	}
}

func modelControllerPostRender(ctx context.Context, r *KserveModuleReconciler,
	kserve *platformv1alpha1.Kserve,
	resources []unstructured.Unstructured) ([]unstructured.Unstructured, error) {

	log := ctrl.LoggerFrom(ctx)
	beforeCount := len(resources)
	result := filterFastResources(resources)
	if afterCount := len(result); beforeCount != afterCount {
		log.Info("filtered fast-variant resources", "before", beforeCount, "after", afterCount, "removed", beforeCount-afterCount)
	}

	beforeCSR := len(result)
	result = versionedClusterServingRuntimes(result, r.versionPrefix)
	stampedCount := 0
	for i := range result {
		if result[i].GroupVersionKind().GroupKind() == clusterServingRuntimeGK {
			stampedCount++
		}
	}
	if stampedCount > 0 {
		log.Info("versioned ClusterServingRuntimes", "prefix", r.versionPrefix, "stamped", stampedCount, "total", beforeCSR)
	}

	applicationsNS := r.getApplicationsNamespace()
	retargeted, err := retargetServiceMonitorServerNames(result, applicationsNS)
	if err != nil {
		return nil, fmt.Errorf("retargeting ServiceMonitor serverNames: %w", err)
	}
	if len(retargeted) > 0 {
		log.Info("retargeted ServiceMonitor TLS serverNames",
			"namespace", applicationsNS, "count", len(retargeted), "endpoints", retargeted)
	}

	return result, nil
}

func commonPostRender(resources []unstructured.Unstructured, componentName string) {
	applyManagedByLabel(resources, componentName)
}

func applyManagedByLabel(resources []unstructured.Unstructured, componentName string) {
	for i := range resources {
		labels := resources[i].GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels[odhLabels.PlatformPartOf] = componentName
		resources[i].SetLabels(labels)
	}
}
