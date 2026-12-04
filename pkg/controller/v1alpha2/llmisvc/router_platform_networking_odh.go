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
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/coreos/go-semver/semver"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	istionetworking "istio.io/api/networking/v1alpha3"
	istioapi "istio.io/client-go/pkg/apis/networking/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/network"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	igwapi "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/utils"
)

const (
	// istioInferencePoolLabelName is the label name that Istio uses to label the "shadow service" and reference the
	// associated InferencePool.
	istioInferencePoolLabelName = "istio.io/inferencepool-name"

	// llmManagedLabelKey marks resources managed by the LLM controller for Istio integration.
	llmManagedLabelKey = "llm-d.ai/managed"
)

// istioGatewayControllerNames lists the GatewayClass controller names that identify an Istio-based gateway.
var istioGatewayControllerNames = []string{
	"istio.io/gateway-controller",
	"istio.io/unmanaged-gateway",
	"openshift.io/gateway-controller/v1",
}

// IstioCACertificatePath is the path to the CA certificate used by Istio DestinationRules for TLS verification.
// Default is the OpenShift service-ca path. Override via ISTIO_CA_CERTIFICATE_PATH environment variable.
var IstioCACertificatePath = constants.GetEnvOrDefault("ISTIO_CA_CERTIFICATE_PATH", "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt")

// SchedulerCertRotationMinVersionStr is the minimum scheduler (EPP) version that supports TLS
// certificate rotation via --enable-cert-reload. Older versions must use InsecureSkipVerify=true.
const SchedulerCertRotationMinVersionStr = "0.7.0"

var schedulerCertRotationMinVersion = semver.New(SchedulerCertRotationMinVersionStr)

// enableCertReloadRegexp matches all boolean-true pflag forms of --enable-cert-reload:
// bare (--enable-cert-reload), or with =VALUE where VALUE is one of the boolean-true strings
// accepted by pflag / strconv.ParseBool: 1, t, T, true, True, TRUE.
var enableCertReloadRegexp = regexp.MustCompile(`^--enable-cert-reload(=(1|t|T|true|True|TRUE))?$`)

func isIstioGatewayController(name string) bool {
	return slices.Contains(istioGatewayControllerNames, name)
}

func (r *LLMISVCReconciler) hasIstioGateway(ctx context.Context, routes []*gwapiv1.HTTPRoute) (bool, error) {
	for _, route := range routes {
		gateways, err := DiscoverGateways(ctx, r.Client, route)
		if err != nil {
			return false, err
		}
		for _, g := range gateways {
			if g.GatewayClass != nil && isIstioGatewayController(string(g.GatewayClass.Spec.ControllerName)) {
				return true, nil
			}
		}
	}
	return false, nil
}

// reconcileRouterPlatformNetworking configures Istio DestinationRules so the gateway can communicate with the
// scheduler and workload pods over TLS using self-signed certificates without injected sidecars.
// When enableLLMInferenceServiceTLS is false, existing DestinationRules are deleted since TLS origination is not needed.
func (r *LLMISVCReconciler) reconcileRouterPlatformNetworking(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) error {
	log.FromContext(ctx).Info("Reconciling Istio Destination Rules")

	config, err := r.loadConfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	if llmSvc.Spec.Router == nil {
		return r.reconcileIstioDestinationRules(ctx, llmSvc, false, config.EnableTLS)
	}

	routes, err := r.collectReferencedRoutes(ctx, llmSvc)
	if err != nil {
		return fmt.Errorf("failed to collect referenced routes: %w", err)
	}

	if llmSvc.Spec.Router.Route != nil && !llmSvc.Spec.Router.Route.HTTP.HasRefs() {
		cfg, err := r.loadConfig(ctx)
		if err != nil {
			return fmt.Errorf("failed to load config: %w", err)
		}
		route, err := r.expectedHTTPRoute(ctx, llmSvc, cfg)
		if err != nil {
			return fmt.Errorf("failed to build expected HTTPRoute: %w", err)
		}
		routes = append(routes, route)
	}

	isIstio, err := r.hasIstioGateway(ctx, routes)
	if err != nil {
		return fmt.Errorf("failed to discover gateways: %w", err)
	}

	return r.reconcileIstioDestinationRules(ctx, llmSvc, isIstio, config.EnableTLS)
}

func (r *LLMISVCReconciler) reconcileIstioDestinationRules(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, isIstio bool, enableTLS bool) error {
	shouldDelete := !isIstio || !enableTLS || utils.GetForceStopRuntime(llmSvc)
	// The scheduler DestinationRule carries outlier detection and connection pool
	// settings for the ext_proc cluster, which have nothing to do with TLS
	// origination. Keep it whenever the gateway is Istio, and omit the TLS
	// settings when TLS is disabled.
	shouldDeleteScheduler := !isIstio || utils.GetForceStopRuntime(llmSvc)
	if err := r.reconcileIstioDestinationRuleForScheduler(ctx, llmSvc, shouldDeleteScheduler, enableTLS); err != nil {
		return fmt.Errorf("failed to reconcile Istio destination rule for scheduler: %w", err)
	}
	if err := r.reconcileIstioDestinationRuleForWorkload(ctx, llmSvc, shouldDelete); err != nil {
		return fmt.Errorf("failed to reconcile Istio destination rule for workload: %w", err)
	}
	if err := r.reconcileIstioDestinationRuleForShadowService(ctx, llmSvc, shouldDelete); err != nil {
		return fmt.Errorf("failed to reconcile Istio destination rule for shadow service: %w", err)
	}
	return nil
}

func (r *LLMISVCReconciler) reconcileIstioDestinationRuleForShadowService(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, shouldDelete bool) error {
	expected, err := r.expectedIstioDestinationRuleForShadowService(ctx, llmSvc)
	if err != nil {
		return fmt.Errorf("failed to get expected Istio destination rule for shadow service: %w", err)
	}
	if shouldDelete || llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil {
		return Delete(ctx, r, llmSvc, expected)
	}
	if expected.Spec.GetHost() == "" {
		// Host is required. This happens when the shadow service hasn't been created yet.
		// The resource will get re-queued once the shadow service is created.
		log.FromContext(ctx).Info("Istio shadow service is not present yet, skipping DestinationRule reconciliation")
		return nil
	}
	return Reconcile(ctx, r, llmSvc, &istioapi.DestinationRule{}, expected, semanticDestinationRuleIsEqual)
}

func (r *LLMISVCReconciler) reconcileIstioDestinationRuleForWorkload(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, shouldDelete bool) error {
	expected := r.expectedIstioDestinationRuleForWorkload(ctx, llmSvc)
	if shouldDelete || llmSvc.Spec.Router == nil {
		return Delete(ctx, r, llmSvc, expected)
	}
	return Reconcile(ctx, r, llmSvc, &istioapi.DestinationRule{}, expected, semanticDestinationRuleIsEqual)
}

func (r *LLMISVCReconciler) reconcileIstioDestinationRuleForScheduler(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, shouldDelete bool, enableTLS bool) error {
	expected, err := r.expectedIstioDestinationRuleForScheduler(ctx, llmSvc, enableTLS)
	if err != nil {
		return fmt.Errorf("failed to get expected Istio destination rule for scheduler: %w", err)
	}
	if shouldDelete || llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil {
		return Delete(ctx, r, llmSvc, expected)
	}
	return Reconcile(ctx, r, llmSvc, &istioapi.DestinationRule{}, expected, semanticDestinationRuleIsEqual)
}

func (r *LLMISVCReconciler) expectedIstioDestinationRuleForScheduler(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService, enableTLS bool) (*istioapi.DestinationRule, error) {
	trafficPolicy := &istionetworking.TrafficPolicy{
		OutlierDetection: newSchedulerOutlierDetection(),
		ConnectionPool:   newSchedulerConnectionPool(),
	}
	if enableTLS {
		trafficPolicy.Tls = newIstioTlsSettings(schedulerTlsRotationEnabled(llmSvc), "")
	}

	dr := &istioapi.DestinationRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kmeta.ChildName(llmSvc.GetName(), "-kserve-scheduler"),
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				constants.KubernetesComponentLabelKey: "llminferenceservice-router-scheduler",
				constants.KubernetesAppNameLabelKey:   llmSvc.GetName(),
				constants.KubernetesPartOfLabelKey:    constants.LLMInferenceServicePartOfValue,
				llmManagedLabelKey:                    "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(llmSvc, v1alpha2.LLMInferenceServiceGVK),
			},
		},
		Spec: istionetworking.DestinationRule{
			TrafficPolicy: trafficPolicy,
			ExportTo:      []string{"*"},
		},
	}

	if llmSvc.Spec.Router != nil && llmSvc.Spec.Router.Scheduler != nil {
		name := llmSvc.Spec.Router.EPPServiceName(llmSvc)
		if llmSvc.Spec.Router.Scheduler.Pool.HasRef() {
			pool, err := r.getInferencePool(ctx, llmSvc)
			if err != nil {
				return nil, err
			}
			if pool != nil && pool.Spec.EndpointPickerRef.Name != "" {
				name = string(pool.Spec.EndpointPickerRef.Name)
			}
		}
		hostname := network.GetServiceHostname(name, llmSvc.GetNamespace())
		dr.Spec.Host = hostname
		if dr.Spec.GetTrafficPolicy().GetTls() != nil {
			dr.Spec.TrafficPolicy.Tls.Sni = hostname
		}
	}

	log.FromContext(ctx).V(2).Info("Expected destination rule for scheduler", "destinationrule", dr)

	return dr, nil
}

func (r *LLMISVCReconciler) expectedIstioDestinationRuleForShadowService(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) (*istioapi.DestinationRule, error) {
	shadowSvc, err := r.getIstioShadowInferencePoolService(ctx, llmSvc)
	if err != nil {
		return nil, fmt.Errorf("failed to get istio inference pool service: %w", err)
	}

	tlsSettings := newIstioTlsSettings(schedulerTlsRotationEnabled(llmSvc), "")

	dr := &istioapi.DestinationRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kmeta.ChildName(llmSvc.GetName(), "-kserve-shadow-svc"),
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				constants.KubernetesComponentLabelKey: "llminferenceservice-shadow-service",
				constants.KubernetesAppNameLabelKey:   llmSvc.GetName(),
				constants.KubernetesPartOfLabelKey:    constants.LLMInferenceServicePartOfValue,
				llmManagedLabelKey:                    "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(llmSvc, v1alpha2.LLMInferenceServiceGVK),
			},
		},
		Spec: istionetworking.DestinationRule{
			TrafficPolicy: &istionetworking.TrafficPolicy{
				Tls: tlsSettings,
			},
			ExportTo: []string{"*"},
		},
	}
	if shadowSvc != nil {
		hostname := network.GetServiceHostname(shadowSvc.GetName(), shadowSvc.GetNamespace())
		dr.Spec.Host = hostname
		dr.Spec.TrafficPolicy.Tls.Sni = network.GetServiceHostname(kmeta.ChildName(llmSvc.GetName(), "-kserve-workload-svc"), llmSvc.GetNamespace())
	}

	log.FromContext(ctx).V(2).Info("Expected destination rule for workload shadow service", "destinationrule", dr)

	return dr, nil
}

func (r *LLMISVCReconciler) expectedIstioDestinationRuleForWorkload(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) *istioapi.DestinationRule {
	hostname := network.GetServiceHostname(kmeta.ChildName(llmSvc.GetName(), "-kserve-workload-svc"), llmSvc.GetNamespace())

	tlsSettings := newIstioTlsSettings(llmSvcHasTlsRotationEnabled(llmSvc), hostname)

	dr := &istioapi.DestinationRule{
		ObjectMeta: metav1.ObjectMeta{
			Name:      kmeta.ChildName(llmSvc.GetName(), "-kserve-workload-svc"),
			Namespace: llmSvc.GetNamespace(),
			Labels: map[string]string{
				constants.KubernetesComponentLabelKey: constants.LLMComponentWorkload,
				constants.KubernetesAppNameLabelKey:   llmSvc.GetName(),
				constants.KubernetesPartOfLabelKey:    constants.LLMInferenceServicePartOfValue,
				llmManagedLabelKey:                    "true",
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(llmSvc, v1alpha2.LLMInferenceServiceGVK),
			},
		},
		Spec: istionetworking.DestinationRule{
			Host: hostname,
			TrafficPolicy: &istionetworking.TrafficPolicy{
				Tls: tlsSettings,
			},
			ExportTo: []string{"*"},
		},
	}

	log.FromContext(ctx).V(2).Info("Expected destination rule for workload service", "destinationrule", dr)

	return dr
}

func (r *LLMISVCReconciler) getIstioShadowInferencePoolService(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) (*corev1.Service, error) {
	if llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil {
		return nil, nil
	}

	svcs := &corev1.ServiceList{}
	err := r.List(ctx, svcs, client.InNamespace(llmSvc.GetNamespace()), client.MatchingLabels{
		istioInferencePoolLabelName: llmSvc.Spec.Router.Scheduler.InferencePoolName(llmSvc),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list services in namespace %q: %w", llmSvc.GetNamespace(), err)
	}
	if len(svcs.Items) == 0 {
		return nil, nil
	}
	return &svcs.Items[0], nil
}

func (r *LLMISVCReconciler) getInferencePool(ctx context.Context, llmSvc *v1alpha2.LLMInferenceService) (*igwapi.InferencePool, error) {
	if llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil || llmSvc.Spec.Router.Scheduler.Pool == nil || !llmSvc.Spec.Router.Scheduler.Pool.HasRef() {
		return nil, nil
	}
	pool := &igwapi.InferencePool{}
	if err := r.Get(ctx, client.ObjectKey{Name: llmSvc.Spec.Router.Scheduler.Pool.Ref.Name, Namespace: llmSvc.GetNamespace()}, pool); err != nil {
		return nil, fmt.Errorf("failed to get inference pool %s/%s: %w", llmSvc.GetNamespace(), llmSvc.Spec.Router.Scheduler.Pool.Ref.Name, err)
	}
	return pool, nil
}

func semanticDestinationRuleIsEqual(expected *istioapi.DestinationRule, curr *istioapi.DestinationRule) bool {
	return cmp.Equal(&expected.Spec, &curr.Spec, protocmp.Transform()) &&
		equality.Semantic.DeepDerivative(expected.Labels, curr.Labels) &&
		equality.Semantic.DeepDerivative(expected.Annotations, curr.Annotations)
}

// newIstioTlsSettings builds a ClientTLSSettings for SIMPLE TLS mode. When rotationEnabled is
// true, CA verification is configured against IstioCACertificatePath and InsecureSkipVerify is
// false; when false, InsecureSkipVerify is true and CaCertificates is cleared so Prometheus does
// not depend on a CA that will not be used.
//
// sni is set on the returned settings; callers that derive the SNI after constructing the struct
// can overwrite it directly on the returned pointer.
func newIstioTlsSettings(rotationEnabled bool, sni string) *istionetworking.ClientTLSSettings {
	settings := &istionetworking.ClientTLSSettings{
		Mode:               istionetworking.ClientTLSSettings_SIMPLE,
		CaCertificates:     IstioCACertificatePath,
		InsecureSkipVerify: &wrapperspb.BoolValue{Value: !rotationEnabled},
		Sni:                sni,
	}
	if settings.GetInsecureSkipVerify().Value {
		settings.CaCertificates = ""
	}
	return settings
}

// newSchedulerOutlierDetection returns the outlier detection policy applied to the
// scheduler DestinationRule, which configures the cluster carrying the gateway's
// ext_proc calls to the endpoint picker (EPP).
//
// When an EPP pod is terminated abruptly (OOMKill, node failure without drain) it
// stays in the cluster's endpoint list until kubelet removes it, and Envoy keeps
// opening ext_proc streams to it. failureModeAllow only applies at stream
// establishment, so requests whose body has already been forwarded fail with 500
// (ext_proc_error_gRPC_error_14) for the whole window. Outlier detection removes
// the dead endpoint from load balancing, which turns that into a fast, local
// failure the configured failure mode can act on.
//
// A dead gRPC endpoint produces no HTTP response, so failures are attributed as
// local-origin (connection refused/reset) rather than 5xx; the 5xx threshold is a
// guard for endpoints that do answer, and is deliberately looser so a single bad
// request cannot eject a healthy EPP.
//
// Ejecting on the first failure and allowing 100% ejection is intentional: the EPP
// is typically a single replica and there is nothing else to route to, so the goal
// is to stop stream establishment attempts quickly. Istio sets the Envoy panic
// threshold to 0 whenever outlier detection is configured (it is "not typically
// applicable in k8s environments with few pods per service"), so ejection stays
// effective for a single-endpoint cluster.
func newSchedulerOutlierDetection() *istionetworking.OutlierDetection {
	return &istionetworking.OutlierDetection{
		Interval: durationpb.New(5 * time.Second),
		// Ejection is time-based, not health-based: a recovered EPP is only
		// re-admitted when the ejection expires, and every request during that
		// window skips the scheduler. 30s kept a recovered EPP out of rotation
		// for 36-39s (and the next ejection doubles it); 10s measured 12-14s at
		// the cost of roughly 12 more failed requests per minute of outage.
		BaseEjectionTime:               durationpb.New(10 * time.Second),
		Consecutive_5XxErrors:          wrapperspb.UInt32(5),
		ConsecutiveLocalOriginFailures: wrapperspb.UInt32(1),
		SplitExternalLocalOriginErrors: true,
		// Fail-open EPP, typically one replica. Envoy skips an ejection that would
		// exceed this cap, so a single-endpoint cluster needs 100 to eject at all.
		MaxEjectionPercent: 100,
	}
}

// newSchedulerConnectionPool returns connection settings for the scheduler cluster.
//
// Outlier detection alone does not cover a dead node: the node does not refuse
// connections, so the ext_proc stream simply goes quiet and no local-origin
// failure is recorded, leaving the endpoint in rotation. Capping the connect
// timeout surfaces a silent endpoint as a connection failure, and dialing a new
// connection per request stops requests from being multiplexed onto a stream that
// has already gone quiet. Together these reduced failed requests on a stopped node
// from 608 to 22 in measurement.
//
// The cost is one TLS handshake per ext_proc stream instead of connection reuse,
// measured at roughly one extra EPP core at 1000 requests per second.
func newSchedulerConnectionPool() *istionetworking.ConnectionPoolSettings {
	return &istionetworking.ConnectionPoolSettings{
		Tcp: &istionetworking.ConnectionPoolSettings_TCPSettings{
			ConnectTimeout: durationpb.New(time.Second),
		},
		Http: &istionetworking.ConnectionPoolSettings_HTTPSettings{
			MaxRequestsPerConnection: 1,
		},
	}
}

// schedulerTlsRotationEnabled returns true when the scheduler spec indicates cert-rotation support:
// the scheduler's annotations carry app.kubernetes.io/version >= schedulerCertRotationMinVersion
// AND the main container command includes --enable-cert-reload in any boolean-true pflag form.
// Both conditions must hold.
//
// Reading from llmSvc.Spec (rather than the running Deployment) is correct because the config
// merge process sets both the version annotation and the --enable-cert-reload flag directly in
// the spec before this function is called, making the spec the authoritative source and avoiding
// a dependency on a Deployment that may not yet exist.
//
// Returns false when the scheduler spec is absent, the version annotation is missing or below
// the minimum, or the flag is absent — the safe fallback of InsecureSkipVerify=true.
func schedulerTlsRotationEnabled(llmSvc *v1alpha2.LLMInferenceService) bool {
	if llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil {
		// No scheduler configured: default to rotation enabled so that any future
		// caller gets the stricter TLS setting, consistent with FIPS environments.
		return true
	}

	scheduler := llmSvc.Spec.Router.Scheduler

	versionStr, ok := scheduler.Annotations["app.kubernetes.io/version"]
	if !ok || versionStr == "" {
		return false
	}

	v, err := semver.NewVersion(versionStr)
	if err != nil {
		return false
	}

	if v.Compare(*schedulerCertRotationMinVersion) < 0 {
		return false
	}

	if scheduler.Template == nil {
		// No managed scheduler template (e.g. external InferencePool ref): default to rotation
		// enabled for the stricter FIPS-safe posture.
		return true
	}

	container := utils.GetContainerWithName(scheduler.Template, "main")
	if container == nil {
		return false
	}
	for _, cmdEntry := range container.Command {
		if enableCertReloadRegexp.MatchString(cmdEntry) {
			return true
		}
	}
	return false
}
