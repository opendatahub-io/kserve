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

package llmisvc

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/env"
	"knative.dev/pkg/kmeta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/utils"
)

const (
	// monitoringNamespaceEnvVar, if set on the controller, replaces the RHOAI
	// default monitoring namespace (redhat-ods-monitoring) as the Prometheus
	// scrape peer. It does not add a second namespace.
	monitoringNamespaceEnvVar = "MONITORING_NAMESPACE"

	// defaultMonitoringNamespace is where Platform Prometheus runs on OpenShift.
	defaultMonitoringNamespace = "openshift-monitoring"

	// defaultUserWorkloadMonitoringNamespace is where User Workload Monitoring Prometheus runs.
	defaultUserWorkloadMonitoringNamespace = "openshift-user-workload-monitoring"

	// defaultRHOAIMonitoringNamespace is the RHOAI DSCI default monitoring namespace.
	defaultRHOAIMonitoringNamespace = "redhat-ods-monitoring"

	monitoringNetworkPolicyNotOwnedReason = "MonitoringNetworkPolicyNotOwned"

	// vllmPortBase is the base port for vLLM inference traffic. Data-parallel
	// presets derive 8000+rank for up to dpMaxLocalRanks local ranks
	// (workload_data_parallel.go).
	vllmPortBase int32 = 8000

	// eppExtProcPort is the EPP ext_proc gRPC port.
	eppExtProcPort int32 = 9002

	// metricsPort is the scheduler/EPP metrics scrape port.
	metricsPort int32 = 9090
)

// rhoaiWorkloadMonitoringNamespace returns the RHOAI / DSCI monitoring namespace
// from config, the controller env var, or the historical default.
func rhoaiWorkloadMonitoringNamespace(config *Config) string {
	if config != nil && config.MonitoringNamespace != "" {
		return config.MonitoringNamespace
	}
	if ns := env.GetString(monitoringNamespaceEnvVar, ""); ns != "" {
		return ns
	}
	return defaultRHOAIMonitoringNamespace
}

// prometheusPeerNamespaces is the union of OpenShift Platform Monitoring, User
// Workload Monitoring, and the RHOAI/DSCI workload monitoring namespace.
func prometheusPeerNamespaces(config *Config) []string {
	return uniqueNamespaces(
		defaultMonitoringNamespace,
		defaultUserWorkloadMonitoringNamespace,
		rhoaiWorkloadMonitoringNamespace(config),
	)
}

func uniqueNamespaces(nss ...string) []string {
	seen := make(map[string]struct{}, len(nss))
	out := make([]string, 0, len(nss))
	for _, ns := range nss {
		if ns == "" {
			continue
		}
		if _, ok := seen[ns]; ok {
			continue
		}
		seen[ns] = struct{}{}
		out = append(out, ns)
	}
	return out
}

// ingressNamespace is the namespace of the cluster default Gateway.
// Distro builds run on RHOAI (OCP) and RHAII (xKS/OCP), so this must come from
// Config (kserveIngressGateway), not an OpenShift-only default.
// If config is missing, use POD_NAMESPACE like NewConfig, never openshift-ingress.
func ingressNamespace(config *Config) string {
	if config != nil && config.IngressGatewayNamespace != "" {
		return config.IngressGatewayNamespace
	}
	return constants.KServeNamespace
}

func monitoringNetworkPolicyName(llmSvc *v1alpha2.LLMInferenceService) string {
	return kmeta.ChildName(llmSvc.GetName(), "-prometheus-scraping")
}

// gatewayPeerNamespaces is the managed Gateway namespace plus any
// spec.router.gateway.refs namespaces that are not this service's namespace.
// Same-namespace Gateways are already allowed by the intra-namespace rule.
func gatewayPeerNamespaces(llmSvc *v1alpha2.LLMInferenceService, ingressNs string) []string {
	if ingressNs == "" {
		ingressNs = constants.KServeNamespace
	}
	seen := map[string]struct{}{ingressNs: {}}
	out := []string{ingressNs}
	if llmSvc == nil || llmSvc.Spec.Router == nil || !llmSvc.Spec.Router.Gateway.HasRefs() {
		return out
	}
	svcNs := llmSvc.GetNamespace()
	for _, ref := range llmSvc.Spec.Router.Gateway.Refs {
		ns := string(ref.Namespace)
		if ns == "" {
			ns = svcNs
		}
		if ns == "" || ns == svcNs {
			continue
		}
		if _, ok := seen[ns]; ok {
			continue
		}
		seen[ns] = struct{}{}
		out = append(out, ns)
	}
	return out
}

func namespaceSelectorPeer(ns string) netv1.NetworkPolicyPeer {
	return netv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"kubernetes.io/metadata.name": ns,
			},
		},
	}
}

// reconcileNetworkPolicies reconciles the distro-specific per-service network
// policies. The compatibility or restrictive NetworkPolicy is always reconciled
// regardless of LLMISVC_MONITORING_DISABLED, because the policy must exist so
// the workload remains reachable under an administrator's default-deny baseline.
// Tracing policy reconciliation remains independent of monitoring.
func (r *LLMISVCReconciler) reconcileNetworkPolicies(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, config *Config) error {
	logger := log.FromContext(ctx).WithName("reconcileNetworkPolicies")

	if err := r.reconcileTracingNetworkPolicy(ctx, llmSvc); err != nil {
		var notOwnedErr *tracingNetworkPolicyNotOwnedError
		if errors.As(err, &notOwnedErr) {
			r.Eventf(llmSvc, corev1.EventTypeWarning, tracingNetworkPolicyNotOwnedReason,
				"Tracing NetworkPolicy ownership conflict; leaving it unchanged and continuing monitoring reconciliation: %v",
				notOwnedErr)
		} else {
			return fmt.Errorf("failed to reconcile tracing network policy: %w", err)
		}
	}

	if utils.GetForceStopRuntime(llmSvc) {
		return r.deleteOwnedMonitoringNetworkPolicy(ctx, llmSvc)
	}

	var expected *netv1.NetworkPolicy
	if config != nil && config.FeatureGates.MonitoringIngressNetworkPolicy {
		logger.Info("Reconciling restrictive monitoring NetworkPolicy for Prometheus scraping")
		expected = expectedMonitoringNetworkPolicy(llmSvc, ingressNamespace(config), config)
	} else {
		logger.Info("Reconciling compatibility NetworkPolicy to preserve traffic under default-deny baselines")
		expected = expectedCompatibilityNetworkPolicy(llmSvc)
	}

	if err := Reconcile(ctx, r, llmSvc, &netv1.NetworkPolicy{}, expected, semanticNetworkPolicyIsEqual); err != nil {
		if isTracingNetworkPolicyOwnershipConflict(err, expected, llmSvc) {
			r.Eventf(llmSvc, corev1.EventTypeWarning, monitoringNetworkPolicyNotOwnedReason,
				"Monitoring NetworkPolicy %s/%s is not controlled by this LLMInferenceService; leaving it unchanged",
				expected.GetNamespace(), expected.GetName())
			return nil
		}
		return fmt.Errorf("failed to reconcile monitoring network policy %s/%s: %w", expected.GetNamespace(), expected.GetName(), err)
	}

	return nil
}

// rankAndServicePorts returns NetworkPolicyPorts for all vLLM rank ports
// (8000 through 8000+dpMaxLocalRanks-1), the EPP ext_proc port, and the
// metrics port. Both policy profiles use this set so the port lists cannot
// drift between profiles.
func rankAndServicePorts(tcp corev1.Protocol) []netv1.NetworkPolicyPort {
	ports := make([]netv1.NetworkPolicyPort, 0, dpMaxLocalRanks+2)
	for i := int32(0); i < dpMaxLocalRanks; i++ {
		p := intstr.FromInt32(vllmPortBase + i)
		ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &p})
	}
	epp := intstr.FromInt32(eppExtProcPort)
	ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &epp})
	metrics := intstr.FromInt32(metricsPort)
	ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &metrics})
	return ports
}

// gatewayAndServicePorts returns NetworkPolicyPorts for all vLLM rank ports
// and the EPP ext_proc port, without the metrics port. Used by the gateway
// rule in the restrictive profile.
func gatewayAndServicePorts(tcp corev1.Protocol) []netv1.NetworkPolicyPort {
	ports := make([]netv1.NetworkPolicyPort, 0, dpMaxLocalRanks+1)
	for i := int32(0); i < dpMaxLocalRanks; i++ {
		p := intstr.FromInt32(vllmPortBase + i)
		ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &p})
	}
	p := intstr.FromInt32(eppExtProcPort)
	ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &p})
	return ports
}

// scrapePorts returns NetworkPolicyPorts for all vLLM rank ports and the
// metrics port, used by the Prometheus rule in the restrictive profile.
func scrapePorts(tcp corev1.Protocol) []netv1.NetworkPolicyPort {
	ports := make([]netv1.NetworkPolicyPort, 0, dpMaxLocalRanks+1)
	for i := int32(0); i < dpMaxLocalRanks; i++ {
		p := intstr.FromInt32(vllmPortBase + i)
		ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &p})
	}
	p := intstr.FromInt32(metricsPort)
	ports = append(ports, netv1.NetworkPolicyPort{Protocol: &tcp, Port: &p})
	return ports
}

// monitoringNetworkPolicyObjectMeta returns the shared ObjectMeta for both
// policy profiles so labels, owner refs, and naming cannot drift.
func monitoringNetworkPolicyObjectMeta(llmSvc *v1alpha2.LLMInferenceService) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      monitoringNetworkPolicyName(llmSvc),
		Namespace: llmSvc.GetNamespace(),
		Labels: map[string]string{
			constants.KubernetesComponentLabelKey: "llm-monitoring",
			constants.KubernetesPartOfLabelKey:    constants.LLMInferenceServicePartOfValue,
			constants.KubernetesAppNameLabelKey:   llmSvc.GetName(),
		},
		OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(llmSvc, v1alpha2.LLMInferenceServiceGVK),
		},
	}
}

// monitoringNetworkPolicyPodSelector returns the shared pod selector for both
// policy profiles: the workload pods owned by this LLMInferenceService.
func monitoringNetworkPolicyPodSelector(llmSvc *v1alpha2.LLMInferenceService) metav1.LabelSelector {
	return metav1.LabelSelector{
		MatchLabels: map[string]string{
			constants.KubernetesPartOfLabelKey:  constants.LLMInferenceServicePartOfValue,
			constants.KubernetesAppNameLabelKey: llmSvc.GetName(),
		},
	}
}

// intraNamespaceIngressRule allows all pods within the service namespace to
// communicate on any port. Shared by both profiles so same-namespace traffic
// (DP/NCCL coordination, scheduler zmq, intra-namespace gateway) is never blocked.
func intraNamespaceIngressRule() netv1.NetworkPolicyIngressRule {
	return netv1.NetworkPolicyIngressRule{
		From: []netv1.NetworkPolicyPeer{
			{
				PodSelector: &metav1.LabelSelector{},
			},
		},
	}
}

// allowAllEgressRule explicitly permits unrestricted outbound traffic per the
// ADR requirement. LLMISVC workloads need unrestricted outbound (model
// downloads, storage, DNS, etc.) that cannot be represented with narrow peers.
// Both profiles declare this identically so toggling the gate cannot change
// egress behavior.
func allowAllEgressRule() netv1.NetworkPolicyEgressRule {
	return netv1.NetworkPolicyEgressRule{}
}

// expectedCompatibilityNetworkPolicy returns a per-service NetworkPolicy that
// preserves required traffic when the restrictive monitoring ingress gate is
// off. Per the ODH-ADR-Operator-0016 compatibility profile, the policy must
// always exist so the workload remains reachable under an administrator's
// default-deny baseline. It allows ingress from any source on the workload's
// documented service ports, permits all same-namespace traffic on any port,
// and declares allow-all egress explicitly.
func expectedCompatibilityNetworkPolicy(llmSvc *v1alpha2.LLMInferenceService) *netv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP

	return &netv1.NetworkPolicy{
		ObjectMeta: monitoringNetworkPolicyObjectMeta(llmSvc),
		Spec: netv1.NetworkPolicySpec{
			PodSelector: monitoringNetworkPolicyPodSelector(llmSvc),
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress},
			Ingress: []netv1.NetworkPolicyIngressRule{
				// Compatibility profile: allow any source to reach the workload's
				// documented service ports so existing callers continue to work
				// (RHAI-4088 upgrade regression, OCP 5 default-deny baselines).
				{
					Ports: rankAndServicePorts(tcp),
				},
				// Same-namespace pods on any port: DP/NCCL coordination between
				// worker pods, scheduler cross-pod zmq, and in-namespace callers.
				intraNamespaceIngressRule(),
			},
			Egress: []netv1.NetworkPolicyEgressRule{
				allowAllEgressRule(),
			},
		},
	}
}

// deleteOwnedMonitoringNetworkPolicy removes the per-service monitoring policy
// when the gate is off or the runtime is force-stopped. A same-name policy not
// controlled by this LLMInferenceService is left unchanged and surfaced as a warning.
func (r *LLMISVCReconciler) deleteOwnedMonitoringNetworkPolicy(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) error {
	expected := expectedMonitoringNetworkPolicy(llmSvc, "", nil)
	if err := Delete[*v1alpha2.LLMInferenceService](ctx, r, llmSvc, expected); err != nil {
		if isTracingNetworkPolicyOwnershipConflict(err, expected, llmSvc) {
			r.Eventf(llmSvc, corev1.EventTypeWarning, monitoringNetworkPolicyNotOwnedReason,
				"Monitoring NetworkPolicy %s/%s is not controlled by this LLMInferenceService; leaving it unchanged",
				expected.GetNamespace(), expected.GetName())
			return nil
		}
		return fmt.Errorf("failed to delete monitoring network policy: %w", err)
	}
	return nil
}

func (r *LLMISVCReconciler) cleanupMonitoringNetworkPolicy(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) error {
	expected := expectedMonitoringNetworkPolicy(llmSvc, "", nil)
	existing := &netv1.NetworkPolicy{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(expected), existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get monitoring network policy %s/%s: %w", expected.GetNamespace(), expected.GetName(), err)
	}
	if !metav1.IsControlledBy(existing, llmSvc) {
		return nil
	}
	// Owner is nil so Delete actually removes the object during finalize.
	// envtest has no GC, and Delete skips work when the owner is deleting.
	if err := Delete[*v1alpha2.LLMInferenceService](ctx, r, nil, expected); err != nil {
		return fmt.Errorf("failed to delete monitoring network policy: %w", err)
	}
	return nil
}

// expectedMonitoringNetworkPolicy returns a per-service NetworkPolicy that allows:
//  1. Prometheus in Platform Monitoring, User Workload Monitoring, and the
//     RHOAI/DSCI workload monitoring namespace (from config, MONITORING_NAMESPACE
//     env, or redhat-ods-monitoring) to scrape metrics on rank ports 8000-8007 & 9090
//  2. The managed Gateway and any cross-namespace spec.router.gateway.refs to reach
//     vLLM rank ports (8000-8007) and EPP ext_proc (9002)
//  3. All pods within the namespace to communicate on any port (intra-namespace service-to-service)
//  4. Unrestricted outbound traffic (explicit allow-all egress, shared with the
//     compatibility profile so toggling the gate cannot change egress behavior)
func expectedMonitoringNetworkPolicy(llmSvc *v1alpha2.LLMInferenceService, ingressNs string, config *Config) *netv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP

	peerNs := gatewayPeerNamespaces(llmSvc, ingressNs)
	gatewayPeers := make([]netv1.NetworkPolicyPeer, 0, len(peerNs))
	for _, ns := range peerNs {
		gatewayPeers = append(gatewayPeers, namespaceSelectorPeer(ns))
	}

	promNs := prometheusPeerNamespaces(config)
	prometheusPeers := make([]netv1.NetworkPolicyPeer, 0, len(promNs))
	for _, ns := range promNs {
		prometheusPeers = append(prometheusPeers, namespaceSelectorPeer(ns))
	}

	return &netv1.NetworkPolicy{
		ObjectMeta: monitoringNetworkPolicyObjectMeta(llmSvc),
		Spec: netv1.NetworkPolicySpec{
			PodSelector: monitoringNetworkPolicyPodSelector(llmSvc),
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeIngress, netv1.PolicyTypeEgress},
			Ingress: []netv1.NetworkPolicyIngressRule{
				// Allow Prometheus scraping from Platform, UWM, RHOAI monitoring
				{
					From: prometheusPeers,
					Ports: scrapePorts(tcp),
				},
				// Allow managed Gateway and cross-namespace custom gateway.refs
				{
					From:  gatewayPeers,
					Ports: gatewayAndServicePorts(tcp),
				},
				// Allow all pods within the namespace to communicate on any port
				intraNamespaceIngressRule(),
			},
			// Explicit allow-all egress, shared with the compatibility profile.
			Egress: []netv1.NetworkPolicyEgressRule{
				allowAllEgressRule(),
			},
		},
	}
}

func semanticNetworkPolicyIsEqual(expected *netv1.NetworkPolicy, current *netv1.NetworkPolicy) bool {
	return equality.Semantic.DeepEqual(expected.Spec, current.Spec) &&
		equality.Semantic.DeepDerivative(expected.Labels, current.Labels) &&
		equality.Semantic.DeepDerivative(expected.Annotations, current.Annotations)
}
