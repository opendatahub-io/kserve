//go:build distro

/*
Copyright 2025 The KServe Authors.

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

package llmisvc

import (
	"context"
	"errors"
	"fmt"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/env"
	"k8s.io/utils/ptr"
	"knative.dev/pkg/kmeta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/utils"
)

// monitoringDisabled indicates whether monitoring is globally disabled for LLMInferenceService.
// When set to "true", the controller will skip creating PodMonitor/ServiceMonitor resources,
// useful for clusters without the Prometheus Operator installed.
var monitoringDisabled, _ = env.GetBool("LLMISVC_MONITORING_DISABLED", false)

var legacySchedulerMonitorNames = [...]string{
	"kserve-llm-isvc-scheduler-default",
	"kserve-llm-isvc-scheduler",
}

// reconcileMonitoringResources reconciles all monitoring-related resources for an LLMInferenceService,
// including RBAC permissions, Prometheus operator monitors for the llm-d scheduler and the vLLM engine.
func (r *LLMISVCReconciler) reconcileMonitoringResources(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, config *Config) error {
	logger := log.FromContext(ctx).WithName("reconcileMonitoring")
	ctx = log.IntoContext(ctx, logger)

	if err := r.reconcileNetworkPolicies(ctx, llmSvc, config); err != nil {
		return fmt.Errorf("failed to reconcile network policies: %w", err)
	}

	if monitoringDisabled {
		logger.Info("Monitoring is disabled via LLMISVC_MONITORING_DISABLED, skipping monitoring reconciliation")
		return nil
	}

	logger.Info("Reconciling Monitoring Resources for LLMInferenceService")

	if err := r.reconcileMetricsReaderRBAC(ctx, llmSvc); err != nil {
		return fmt.Errorf("failed to reconcile metrics reader RBAC: %w", err)
	}

	if err := r.reconcileVLLMEngineMonitor(ctx, llmSvc, config); err != nil {
		return fmt.Errorf("failed to reconcile VLLM engine monitor: %w", err)
	}

	if err := r.reconcileSchedulerMonitor(ctx, llmSvc, config); err != nil {
		return fmt.Errorf("failed to reconcile scheduler monitor: %w", err)
	}

	return nil
}

// reconcileMetricsReaderRBAC creates and manages RBAC resources (ServiceAccount, Secret, ClusterRoleBinding)
// required for metrics collection from LLMInferenceService components - specifically, for the scheduler.
func (r *LLMISVCReconciler) reconcileMetricsReaderRBAC(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) error {
	log.FromContext(ctx).Info("Reconciling LLMInferenceService metrics reader RBAC for namespace")

	if utils.GetForceStopRuntime(llmSvc) {
		// Note: We don't delete these resources when service is stopped because they are shared across
		// all LLMInferenceServices in the namespace and are cleaned up in cleanupMonitoringResources
		// when the last service in the namespace is deleted
		return nil
	}

	serviceAccount := r.expectedMetricsReaderServiceAccount(llmSvc)
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, nil, &corev1.ServiceAccount{}, serviceAccount, semanticServiceAccountIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile metrics reader service account %s/%s: %w", serviceAccount.GetNamespace(), serviceAccount.GetName(), err)
	}

	secret := r.expectedMetricsReaderSecret(llmSvc)
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, nil, &corev1.Secret{}, secret, semanticSecretSATokenIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile metrics reader secret %s/%s: %w", secret.GetNamespace(), secret.GetName(), err)
	}

	clusterRoleBinding := r.expectedMetricsReaderClusterRoleBinding(llmSvc)
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, nil, &rbacv1.ClusterRoleBinding{}, clusterRoleBinding, semanticClusterRoleBindingIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile metrics reader cluster role binding %s: %w", clusterRoleBinding.GetName(), err)
	}

	return nil
}

// reconcileVLLMEngineMonitor creates and manages per-service PodMonitor resources to scrape
// metrics from vLLM engine pods. Each LLMInferenceService gets its own PodMonitor scoped to
// its own pods via an app.kubernetes.io/name selector and an ownerReference for GC.
//
// As part of the migration from the old shared monitors, this function also deletes the
// legacy fixed-name monitors (kserve-llm-isvc-vllm-engine-default, kserve-llm-isvc-vllm-engine)
// that were shared across all services in the namespace.
func (r *LLMISVCReconciler) reconcileVLLMEngineMonitor(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, config *Config) error {
	log.FromContext(ctx).Info("Reconciling LLMInferenceService engine monitor")

	if utils.GetForceStopRuntime(llmSvc) {
		// Per-service PodMonitors are owned by the LLMInferenceService via ownerReference
		// and will be cleaned up by GC when the service is deleted.
		return nil
	}

	enableTLS := config == nil || config.EnableTLS

	monitor, err := r.expectedVLLMEngineMonitor(llmSvc, enableTLS)
	if err != nil {
		return fmt.Errorf("failed to build vLLM engine monitor: %w", err)
	}
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, llmSvc, &monitoringv1.PodMonitor{}, monitor, semanticPodMonitorIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile vLLM engine monitor %s/%s: %w", monitor.GetNamespace(), monitor.GetName(), err)
	}

	// This is kept for backward compatibility, do not remove.
	relabeledMonitor, err := r.expectedVLLMEngineMonitor(llmSvc, enableTLS, monitoringv1.RelabelConfig{
		SourceLabels: []monitoringv1.LabelName{"__name__"},
		Action:       "replace",
		Replacement:  ptr.To("kserve_$1"),
		TargetLabel:  "__name__",
	})
	if err != nil {
		return fmt.Errorf("failed to build vLLM engine relabeled monitor: %w", err)
	}
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, llmSvc, &monitoringv1.PodMonitor{}, relabeledMonitor, semanticPodMonitorIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile vLLM engine monitor %s/%s: %w", relabeledMonitor.GetNamespace(), relabeledMonitor.GetName(), err)
	}

	// Delete legacy shared PodMonitors that used fixed namespace-wide names. These were replaced
	// by per-service monitors. The delete is idempotent via client.IgnoreNotFound.
	for _, legacyName := range []string{"kserve-llm-isvc-vllm-engine-default", "kserve-llm-isvc-vllm-engine"} {
		legacy := &monitoringv1.PodMonitor{}
		legacy.Name = legacyName
		legacy.Namespace = llmSvc.GetNamespace()
		if err := client.IgnoreNotFound(r.Delete(ctx, legacy)); err != nil {
			return fmt.Errorf("failed to delete legacy vLLM engine monitor %s/%s: %w", legacy.GetNamespace(), legacy.GetName(), err)
		}
	}

	return nil
}

// reconcileSchedulerMonitor creates and manages a ServiceMonitor resource to scrape metrics
// from the scheduler service of the LLMInferenceService.
func (r *LLMISVCReconciler) reconcileSchedulerMonitor(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, config *Config) error {
	log.FromContext(ctx).Info("Reconciling LLMInferenceService scheduler monitor")

	if utils.GetForceStopRuntime(llmSvc) {
		// Per-service ServiceMonitors are owned by the LLMInferenceService and collected by GC
		// when it is deleted.
		return nil
	}

	// The normal reconcile path returns on configuration load errors. Preserve existing
	// monitors if another caller has not obtained that configuration yet.
	if config == nil {
		return errors.New("scheduler monitoring configuration is unavailable")
	}

	monitor := r.expectedSchedulerMonitor(llmSvc)
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, llmSvc, &monitoringv1.ServiceMonitor{}, monitor, semanticServiceMonitorIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile scheduler monitor %s/%s: %w", monitor.GetNamespace(), monitor.GetName(), err)
	}

	// This is kept for backward compatibility, do not remove.
	relabeledMonitor := r.expectedSchedulerMonitor(llmSvc, monitoringv1.RelabelConfig{
		SourceLabels: []monitoringv1.LabelName{"__name__"},
		Action:       "replace",
		Replacement:  ptr.To("kserve_$1"),
		TargetLabel:  "__name__",
	})
	if err := Reconcile[*v1alpha2.LLMInferenceService](ctx, r, llmSvc, &monitoringv1.ServiceMonitor{}, relabeledMonitor, semanticServiceMonitorIsEqual); err != nil {
		return fmt.Errorf("failed to reconcile scheduler monitor %s/%s: %w", relabeledMonitor.GetNamespace(), relabeledMonitor.GetName(), err)
	}

	return r.cleanupLegacySchedulerMonitors(ctx, llmSvc.GetNamespace())
}

// cleanupLegacySchedulerMonitors keeps shared coverage until every active service
// owns both replacements, including services that have not reconciled yet.
func (r *LLMISVCReconciler) cleanupLegacySchedulerMonitors(ctx context.Context, namespace string) error {
	monitors := &monitoringv1.ServiceMonitorList{}
	if err := r.List(ctx, monitors, client.InNamespace(namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("list scheduler monitors for migration: %w", err)
	}
	byName := make(map[string]*monitoringv1.ServiceMonitor, len(monitors.Items))
	for i := range monitors.Items {
		byName[monitors.Items[i].Name] = &monitors.Items[i]
	}
	var legacy []*monitoringv1.ServiceMonitor
	for _, name := range legacySchedulerMonitorNames {
		if monitor := byName[name]; monitor != nil {
			legacy = append(legacy, monitor)
		}
	}
	if len(legacy) == 0 {
		return nil
	}

	services := &v1alpha2.LLMInferenceServiceList{}
	if err := r.List(ctx, services, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list services for scheduler monitor migration: %w", err)
	}
	for i := range services.Items {
		service := &services.Items[i]
		if !service.DeletionTimestamp.IsZero() || utils.GetForceStopRuntime(service) {
			continue
		}
		for _, name := range legacySchedulerMonitorNames {
			replacement := byName[kmeta.ChildName(service.Name, "-"+name)]
			if replacement == nil || !replacement.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(replacement, service) {
				return nil
			}
		}
	}
	for _, monitor := range legacy {
		if err := client.IgnoreNotFound(r.Delete(ctx, monitor)); err != nil {
			return fmt.Errorf("delete legacy scheduler monitor %s/%s: %w", namespace, monitor.Name, err)
		}
	}
	return nil
}

// expectedMetricsReaderServiceAccount returns the expected ServiceAccount configuration
// for metrics collection. This is required to correctly scrape metrics from llm-d scheduler.
func (r *LLMISVCReconciler) expectedMetricsReaderServiceAccount(llmSvc *v1alpha2.LLMInferenceService) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kserve-metrics-reader-sa",
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				"app.kubernetes.io/component": "llm-monitoring",
				"app.kubernetes.io/part-of":   "llminferenceservice",
			},
		},
		AutomountServiceAccountToken: ptr.To(false),
	}
}

// expectedMetricsReaderSecret returns the Secret definition to hold a token for the ServiceAccount used by metrics
// collection components. This is required to correctly scrape metrics from llm-d scheduler.
func (r *LLMISVCReconciler) expectedMetricsReaderSecret(llmSvc *v1alpha2.LLMInferenceService) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "kserve-metrics-reader-sa-secret",
			Namespace: llmSvc.GetNamespace(),
			Annotations: map[string]string{
				"kubernetes.io/service-account.name": "kserve-metrics-reader-sa",
			},
			Labels: map[string]string{
				"app.kubernetes.io/component": "llm-monitoring",
				"app.kubernetes.io/part-of":   "llminferenceservice",
			},
		},
		Type: corev1.SecretTypeServiceAccountToken,
	}
}

// expectedMetricsReaderClusterRoleBinding returns the expected ClusterRoleBinding configuration
// that grants the metrics reader ServiceAccount the necessary permissions for metrics collection.
// This is required to correctly scrape metrics from llm-d scheduler.
func (r *LLMISVCReconciler) expectedMetricsReaderClusterRoleBinding(llmSvc *v1alpha2.LLMInferenceService) *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: kmeta.ChildName("kserve-metrics-reader-role-binding-", llmSvc.GetNamespace()),
			Labels: map[string]string{
				"app.kubernetes.io/component": "llm-monitoring",
				"app.kubernetes.io/part-of":   "llminferenceservice",
			},
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      "kserve-metrics-reader-sa",
				Namespace: llmSvc.GetNamespace(),
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     "kserve-metrics-reader-cluster-role",
		},
	}
}

// expectedVLLMEngineMonitor returns the expected PodMonitor configuration for scraping metrics
// from vLLM engine pods owned by llmSvc. The monitor uses a per-service name and selector so
// that each LLMInferenceService owns exactly one PodMonitor scoped to its own pods. An
// ownerReference ensures Kubernetes GC deletes the monitor when the service is deleted.
//
// When relabelConfigs is non-empty the name gets the kserve_ relabeling suffix (backward compat).
//
// enableTLS mirrors enableLLMInferenceServiceTLS from the KServe configmap, which is what
// decides whether the preset renders --ssl-certfile onto the engine. When it is false the
// endpoint scrapes plain http and carries no tlsConfig at all; when true the scheme is https
// and the scrape always verifies the certificate.
//
// Verification asserts ServerName rather than the pod IP the scrape connects to. Every
// workload certificate carries the workload Service name (see collectDNSNames), while the
// pod IP is only present once the certificate has been reissued and reloaded after the pod
// got its address — so asserting the Service name keeps verification independent of
// certificate rotation. The CA comes from the cluster service-CA bundle that OpenShift
// maintains in every namespace, not from the per-service secret, which only holds the CA
// that signed the most recent certificate and so breaks across a CA rotation.
func (r *LLMISVCReconciler) expectedVLLMEngineMonitor(llmSvc *v1alpha2.LLMInferenceService, enableTLS bool, relabelConfigs ...monitoringv1.RelabelConfig) (*monitoringv1.PodMonitor, error) {
	metricsPort := int32(8000)
	nameSuffix := "-kserve-llmisvc-engine-default"
	if len(relabelConfigs) > 0 {
		nameSuffix = "-kserve-llmisvc-engine"
	}

	endpoint := monitoringv1.PodMetricsEndpoint{
		PortNumber: &metricsPort,
		Scheme:     ptr.To(monitoringv1.Scheme("http")),
	}
	if enableTLS {
		endpoint.Scheme = ptr.To(monitoringv1.Scheme("https"))
		tlsConfig := &monitoringv1.SafeTLSConfig{
			InsecureSkipVerify: ptr.To(false),
			ServerName: ptr.To(fmt.Sprintf("%s.%s.svc",
				kmeta.ChildName(llmSvc.GetName(), "-kserve-workload-svc"), llmSvc.GetNamespace())),
			CA: monitoringv1.SecretOrConfigMap{
				ConfigMap: &corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: constants.OpenShiftServiceCaConfigMapName,
					},
					Key: constants.ServiceCaBundleCertFile,
				},
			},
		}
		endpoint.HTTPConfigWithProxy = monitoringv1.HTTPConfigWithProxy{
			HTTPConfig: monitoringv1.HTTPConfig{
				TLSConfig: tlsConfig,
			},
		}
	}
	endpoint.MetricRelabelConfigs = relabelConfigs
	endpoint.RelabelConfigs = []monitoringv1.RelabelConfig{
		{
			SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_app_kubernetes_io_name"},
			Action:       "replace",
			TargetLabel:  "llm_isvc_name",
		},
		{
			SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_llm_d_ai_role"},
			Action:       "replace",
			TargetLabel:  "llm_isvc_role",
		},
		{
			SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_app_kubernetes_io_component"},
			Action:       "replace",
			Regex:        "llminferenceservice-(.*)",
			Replacement:  ptr.To("$1"),
			TargetLabel:  "llm_isvc_component",
		},
	}

	monitor := &monitoringv1.PodMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kmeta.ChildName(llmSvc.GetName(), nameSuffix),
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				"app.kubernetes.io/component":      "llm-monitoring",
				"app.kubernetes.io/part-of":        "llminferenceservice",
				"monitoring.opendatahub.io/scrape": "true",
			},
		},
		Spec: monitoringv1.PodMonitorSpec{
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app.kubernetes.io/part-of": "llminferenceservice",
					"app.kubernetes.io/name":    llmSvc.GetName(),
				},
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      "app.kubernetes.io/component",
						Operator: metav1.LabelSelectorOpIn,
						Values: []string{
							"llminferenceservice-workload",
							"llminferenceservice-workload-prefill",
							"llminferenceservice-workload-worker",
							"llminferenceservice-workload-leader",
							"llminferenceservice-workload-leader-prefill",
							"llminferenceservice-workload-worker-prefill",
						},
					},
				},
			},
			PodMetricsEndpoints: []monitoringv1.PodMetricsEndpoint{endpoint},
		},
	}
	if err := controllerutil.SetControllerReference(llmSvc, monitor, r.Scheme()); err != nil {
		return nil, fmt.Errorf("failed to set controller reference on vLLM engine monitor: %w", err)
	}
	return monitor, nil
}

// expectedSchedulerMonitor returns the expected ServiceMonitor configuration for scraping
// metrics from the llm-d scheduler. The scheduler requires authorization.
func (r *LLMISVCReconciler) expectedSchedulerMonitor(llmSvc *v1alpha2.LLMInferenceService, relabelConfigs ...monitoringv1.RelabelConfig) *monitoringv1.ServiceMonitor {
	nameSuffix := "-kserve-llm-isvc-scheduler-default"
	if len(relabelConfigs) > 0 {
		nameSuffix = "-kserve-llm-isvc-scheduler"
	}
	scheme := ptr.To(monitoringv1.Scheme("http"))
	var tlsConfig *monitoringv1.TLSConfig
	var schedulerPod *corev1.PodSpec
	if llmSvc.Spec.Router != nil && llmSvc.Spec.Router.Scheduler != nil {
		schedulerPod = llmSvc.Spec.Router.Scheduler.Template
	}
	if schedulerMetricsTLSEnabled(schedulerPod) {
		// Per-model trust material is only safe because this monitor is per-service.
		// Targets are endpoint addresses and the certificate carries DNS SANs only, so the
		// Service name is asserted; collectDNSNames guarantees it is present.
		scheme = ptr.To(monitoringv1.Scheme("https"))
		tlsConfig = &monitoringv1.TLSConfig{SafeTLSConfig: monitoringv1.SafeTLSConfig{
			CA: monitoringv1.SecretOrConfigMap{
				Secret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: kmeta.ChildName(llmSvc.GetName(), "-kserve-self-signed-certs"),
					},
					Key: "ca.crt",
				},
			},
			ServerName: ptr.To(fmt.Sprintf("%s.%s.svc", llmSvc.Spec.Router.EPPServiceName(llmSvc), llmSvc.GetNamespace())),
		}}
	}
	return &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kmeta.ChildName(llmSvc.GetName(), nameSuffix),
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				"app.kubernetes.io/component":      "llm-monitoring",
				"app.kubernetes.io/part-of":        "llminferenceservice",
				"monitoring.opendatahub.io/scrape": "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(llmSvc, v1alpha2.LLMInferenceServiceGVK),
			},
		},
		Spec: monitoringv1.ServiceMonitorSpec{
			// The same labels the scheduler Service carries, so the two cannot drift.
			Selector: metav1.LabelSelector{MatchLabels: SchedulerLabels(llmSvc)},
			Endpoints: []monitoringv1.Endpoint{
				{
					Port:   "metrics",
					Scheme: scheme,
					HTTPConfigWithProxyAndTLSFiles: monitoringv1.HTTPConfigWithProxyAndTLSFiles{
						HTTPConfigWithTLSFiles: monitoringv1.HTTPConfigWithTLSFiles{
							TLSConfig: tlsConfig,
							HTTPConfigWithoutTLS: monitoringv1.HTTPConfigWithoutTLS{
								Authorization: &monitoringv1.SafeAuthorization{
									Credentials: &corev1.SecretKeySelector{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: "kserve-metrics-reader-sa-secret",
										},
										Key: "token",
									},
								},
							},
						},
					},
					MetricRelabelConfigs: relabelConfigs,
					RelabelConfigs: []monitoringv1.RelabelConfig{
						{
							SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_namespace"},
							Action:       "replace",
							TargetLabel:  "exported_namespace",
						},
						{
							SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_app_kubernetes_io_name"},
							Action:       "replace",
							TargetLabel:  "llm_isvc_name",
						},
						{
							SourceLabels: []monitoringv1.LabelName{"__meta_kubernetes_pod_label_app_kubernetes_io_component"},
							Action:       "replace",
							Regex:        "llminferenceservice-(.*)",
							Replacement:  ptr.To("$1"),
							TargetLabel:  "llm_isvc_component",
						},
					},
				},
			},
		},
	}
}

// cleanupMonitoringResources removes this service's NetworkPolicy, then shared
// monitoring resources when the last LLMInferenceService in the namespace is deleted.
func (r *LLMISVCReconciler) cleanupMonitoringResources(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) error {
	logger := log.FromContext(ctx).WithName("cleanupMonitoring")
	ctx = log.IntoContext(ctx, logger)

	// NetworkPolicies are per-service resources and must be cleaned up even
	// when Prometheus integration is disabled. This also removes the legacy
	// broad same-namespace policy during finalization.
	if err := cleanupLLMISVCNetworkPolicies(ctx, r, llmSvc); err != nil {
		return fmt.Errorf("failed to cleanup LLMInferenceService NetworkPolicies: %w", err)
	}

	if monitoringDisabled {
		// No monitoring resources to clean up when monitoring is disabled
		return nil
	}

	llmSvcList := &v1alpha2.LLMInferenceServiceList{}
	if err := r.List(ctx, llmSvcList, &client.ListOptions{Namespace: llmSvc.GetNamespace()}); err != nil {
		return fmt.Errorf("failed to list LLMInferenceServices in namespace %s: %w", llmSvc.GetNamespace(), err)
	}

	namespaceHasLlmIsvcs := false
	for _, svc := range llmSvcList.Items {
		if svc.DeletionTimestamp.IsZero() && !utils.GetForceStopRuntime(&svc) {
			namespaceHasLlmIsvcs = true
			break
		}
	}

	if namespaceHasLlmIsvcs {
		logger.Info("Other LLMInferenceServices exist in namespace, skipping shared monitoring cleanup",
			"namespace", llmSvc.GetNamespace())
		return nil
	}

	logger.Info("Cleaning up monitoring resources - last LLMInferenceService in namespace",
		"namespace", llmSvc.GetNamespace())

	// Per-service PodMonitors are owned via ownerReferences and cleaned up by GC when the
	// LLMInferenceService is deleted; no explicit deletion is needed here.

	// Per-service ServiceMonitors are owned via ownerReferences and collected by GC; only the
	// legacy namespace-wide ones need deleting here.
	if err := r.cleanupLegacySchedulerMonitors(ctx, llmSvc.GetNamespace()); err != nil {
		return err
	}

	serviceAccount := r.expectedMetricsReaderServiceAccount(llmSvc)
	if err := Delete[*v1alpha2.LLMInferenceService](ctx, r, nil, serviceAccount); err != nil {
		return fmt.Errorf("failed to delete metrics reader service account: %w", err)
	}

	secret := r.expectedMetricsReaderSecret(llmSvc)
	if err := Delete[*v1alpha2.LLMInferenceService](ctx, r, nil, secret); err != nil {
		return fmt.Errorf("failed to delete metrics reader secret: %w", err)
	}

	clusterRoleBinding := r.expectedMetricsReaderClusterRoleBinding(llmSvc)
	if err := Delete[*v1alpha2.LLMInferenceService](ctx, r, nil, clusterRoleBinding); err != nil {
		return fmt.Errorf("failed to delete metrics reader cluster role binding: %w", err)
	}

	return nil
}

// semanticSecretSATokenIsEqual checks equality for ServiceAccount token secrets
// by comparing type, labels, and annotations.
func semanticSecretSATokenIsEqual(expected *corev1.Secret, current *corev1.Secret) bool {
	return equality.Semantic.DeepDerivative(expected.Type, current.Type) &&
		equality.Semantic.DeepDerivative(expected.Labels, current.Labels) &&
		equality.Semantic.DeepDerivative(expected.Annotations, current.Annotations)
}

// semanticPodMonitorIsEqual checks equality for PodMonitor resources
// by comparing spec, labels, and annotations.
func semanticPodMonitorIsEqual(expected *monitoringv1.PodMonitor, current *monitoringv1.PodMonitor) bool {
	return equality.Semantic.DeepDerivative(expected.Spec, current.Spec) &&
		equality.Semantic.DeepDerivative(expected.Labels, current.Labels) &&
		equality.Semantic.DeepDerivative(expected.Annotations, current.Annotations)
}

// semanticServiceMonitorIsEqual checks equality for ServiceMonitor resources
// by comparing spec, labels, and annotations.
func semanticServiceMonitorIsEqual(expected *monitoringv1.ServiceMonitor, current *monitoringv1.ServiceMonitor) bool {
	return equality.Semantic.DeepDerivative(expected.Spec, current.Spec) &&
		equality.Semantic.DeepDerivative(expected.Labels, current.Labels) &&
		equality.Semantic.DeepDerivative(expected.Annotations, current.Annotations)
}
