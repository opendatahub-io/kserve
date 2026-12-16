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
// When enableLLMInferenceServiceTLS is false, the workload and shadow DestinationRules are deleted since
// TLS origination is not needed; the scheduler DestinationRule is kept for its outlier detection.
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
	// The scheduler DestinationRule carries outlier detection for the ext_proc
	// cluster, which has nothing to do with TLS origination. Keep it whenever the
	// gateway is Istio, and omit the TLS settings when TLS is disabled.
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
	// Eject a terminated EPP endpoint across every port. The gateway only sends
	// ext_proc traffic to the EPP Service, so applying the policy at the top
	// level (rather than scoping it to a port) is sufficient and keeps the
	// TLS origination on all ports that we already ship.
	trafficPolicy := &istionetworking.TrafficPolicy{}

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

		var pool *igwapi.InferencePool
		if llmSvc.Spec.Router.Scheduler.Pool.HasRef() {
			var err error
			pool, err = r.getInferencePool(ctx, llmSvc)
			if err != nil {
				return nil, err
			}
			if pool != nil && pool.Spec.EndpointPickerRef != nil && pool.Spec.EndpointPickerRef.Name != "" {
				name = string(pool.Spec.EndpointPickerRef.Name)
			}
		}

		hostname := network.GetServiceHostname(name, llmSvc.GetNamespace())
		dr.Spec.Host = hostname
		dr.Spec.TrafficPolicy.OutlierDetection = newSchedulerOutlierDetection(schedulerFailOpen(llmSvc, pool))
		dr.Spec.TrafficPolicy.ConnectionPool = newSchedulerConnectionPool()
		if enableTLS {
			dr.Spec.TrafficPolicy.Tls = newIstioTlsSettings(schedulerTlsRotationEnabled(llmSvc), hostname)
		}
	}

	log.FromContext(ctx).V(2).Info("Expected destination rule for scheduler", "destinationrule", dr)

	return dr, nil
}

// schedulerFailOpen reports whether the scheduler's InferencePool fails open.
// For inline pools the value comes from the merged spec; for referenced pools
// it comes from the pool object, which defaults to FailClose in the CRD. When
// no pool information is available it matches the kserve-config-llm-scheduler
// preset (FailOpen).
func schedulerFailOpen(llmSvc *v1alpha2.LLMInferenceService, pool *igwapi.InferencePool) bool {
	if llmSvc.Spec.Router == nil || llmSvc.Spec.Router.Scheduler == nil {
		return true
	}
	if pool != nil {
		// A referenced pool may omit endpointPickerRef; the CRD then defaults to FailClose.
		if pool.Spec.EndpointPickerRef == nil {
			return false
		}
		return pool.Spec.EndpointPickerRef.FailureMode == igwapi.EndpointPickerFailOpen
	}
	if llmSvc.Spec.Router.Scheduler.Pool != nil &&
		llmSvc.Spec.Router.Scheduler.Pool.Spec != nil &&
		llmSvc.Spec.Router.Scheduler.Pool.Spec.EndpointPickerRef != nil {
		return llmSvc.Spec.Router.Scheduler.Pool.Spec.EndpointPickerRef.FailureMode == igwapi.EndpointPickerFailOpen
	}
	return true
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
	if settings.GetInsecureSkipVerify().GetValue() {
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
// maxEjectionPercent depends on the pool's failure mode: FailOpen pools set 100
// so that a single-replica EPP is ejected entirely (the gateway then skips the
// scheduler and routes directly); FailClose pools cap at 50 to avoid ejecting the
// sole endpoint, which would reject every request for the ejection window — worse
// than retrying the dead endpoint, which at least recovers immediately when the
// EPP restarts at the same address.
func newSchedulerOutlierDetection(failOpen bool) *istionetworking.OutlierDetection {
	maxEjectionPercent := int32(50)
	if failOpen {
		maxEjectionPercent = 100
	}
	return &istionetworking.OutlierDetection{
		Interval:                       durationpb.New(5 * time.Second),
		BaseEjectionTime:               durationpb.New(10 * time.Second),
		Consecutive_5XxErrors:          wrapperspb.UInt32(5),
		ConsecutiveLocalOriginFailures: wrapperspb.UInt32(1),
		SplitExternalLocalOriginErrors: true,
		MaxEjectionPercent:             maxEjectionPercent,
	}
}

// newSchedulerConnectionPool bounds how long the gateway can keep talking to an
// EPP endpoint that has gone silent.
//
// Outlier detection only sees endpoints that actively fail. A frozen process or
// a node that stops answering without a TCP reset leaves established HTTP/2
// connections open and quiet: the ext_proc call never errors, so nothing is
// counted and the endpoint is never ejected. Two keepalives turn silence into a
// connection failure the existing local-origin rule can act on:
//
//   - TCP keepalive probes the socket, so a dead node or a blackholed route
//     closes the connection after ~25s. Every supported dataplane applies it.
//   - HTTP/2 keepalive pings the connection, so it also catches a live kernel
//     with a frozen process. The field exists only on newer control planes;
//     older ones prune it and keep the TCP keepalive.
//
// connectTimeout bounds the reconnect that follows either failure.
//
// maxRequestsPerConnection is deliberately left unset. Sending one request per
// connection detects the same failure, but opens a connection for every
// concurrent request against the single leader EPP — at 100 req/s with 5s
// responses that is ~500 connections instead of ~2 — and costs more than it
// saves.
func newSchedulerConnectionPool() *istionetworking.ConnectionPoolSettings {
	return &istionetworking.ConnectionPoolSettings{
		Tcp: &istionetworking.ConnectionPoolSettings_TCPSettings{
			ConnectTimeout: durationpb.New(time.Second),
			TcpKeepalive: &istionetworking.ConnectionPoolSettings_TCPSettings_TcpKeepalive{
				Probes:   3,
				Time:     durationpb.New(10 * time.Second),
				Interval: durationpb.New(5 * time.Second),
			},
		},
		Http: &istionetworking.ConnectionPoolSettings_HTTPSettings{
			Http2KeepAlive: &istionetworking.ConnectionPoolSettings_HTTPSettings_ConnectionKeepalive{
				Interval: durationpb.New(10 * time.Second),
				Timeout:  durationpb.New(5 * time.Second),
			},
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
