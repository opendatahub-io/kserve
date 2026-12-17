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

package inferencegraph

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha1"
	"github.com/kserve/kserve/pkg/constants"
)

const odhTestGraphName = "basic-ig"

var (
	odhTestRouterConfig = RouterConfig{
		Image:         "kserve/router:v0.10.0",
		CpuRequest:    "100m",
		CpuLimit:      "100m",
		MemoryRequest: "100Mi",
		MemoryLimit:   "500Mi",
	}

	odhTestRouterConfigWithHeaders = RouterConfig{
		Image:         "kserve/router:v0.10.0",
		CpuRequest:    "100m",
		CpuLimit:      "100m",
		MemoryRequest: "100Mi",
		MemoryLimit:   "500Mi",
		Headers: map[string][]string{
			"propagate": {
				"Authorization",
				"Intuit_tid",
			},
		},
	}

	odhSSLCertFileEnv = corev1.EnvVar{
		Name:  "SSL_CERT_FILE",
		Value: constants.ServiceCaBundleMountPath + "/" + constants.ServiceCaBundleCertFile,
	}

	odhPropagateHeadersEnv = corev1.EnvVar{
		Name:  "PROPAGATE_HEADERS",
		Value: "Authorization,Intuit_tid",
	}

	odhServiceCaBundleMount = corev1.VolumeMount{
		Name:      constants.ServiceCaBundleVolumeName,
		MountPath: constants.ServiceCaBundleMountPath,
	}

	odhServiceCaBundleVolume = corev1.Volume{
		Name: constants.ServiceCaBundleVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: constants.OpenShiftServiceCaConfigMapName,
				},
			},
		},
	}
)

func odhTestGraph(annotations map[string]string, serviceAccountName string) *v1alpha1.InferenceGraph {
	return &v1alpha1.InferenceGraph{
		ObjectMeta: metav1.ObjectMeta{
			Name:        odhTestGraphName,
			Namespace:   "basic-ig-namespace",
			Annotations: annotations,
		},
		Spec: v1alpha1.InferenceGraphSpec{
			Nodes: map[string]v1alpha1.InferenceRouter{
				v1alpha1.GraphRootNodeName: {
					RouterType: v1alpha1.Sequence,
					Steps: []v1alpha1.InferenceStep{
						{
							InferenceTarget: v1alpha1.InferenceTarget{
								ServiceURL: "http://someservice.example.com",
							},
						},
					},
				},
			},
			ServiceAccountName: serviceAccountName,
		},
	}
}

func odhTestGraphJSON(t *testing.T, graph *v1alpha1.InferenceGraph) string {
	t.Helper()
	bytes, err := json.Marshal(graph.Spec)
	if err != nil {
		t.Fatalf("failed to marshal graph spec: %v", err)
	}
	return string(bytes)
}

func odhExpectedRouterPodSpec(args []string, env []corev1.EnvVar, serviceAccountName string, automountServiceAccountToken bool) *corev1.PodSpec {
	return odhExpectedRouterPodSpecScheme(args, env, serviceAccountName, automountServiceAccountToken, corev1.URISchemeHTTPS)
}

func odhExpectedRouterPodSpecScheme(args []string, env []corev1.EnvVar, serviceAccountName string, automountServiceAccountToken bool, scheme corev1.URIScheme) *corev1.PodSpec {
	readinessProbe := constants.GetRouterReadinessProbe()
	readinessProbe.HTTPGet.Scheme = scheme

	return &corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Image: "kserve/router:v0.10.0",
				Name:  odhTestGraphName,
				Args:  args,
				Env:   env,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("100Mi"),
					},
				},
				ReadinessProbe: readinessProbe,
				SecurityContext: &corev1.SecurityContext{
					Privileged:               proto.Bool(false),
					RunAsNonRoot:             proto.Bool(true),
					ReadOnlyRootFilesystem:   proto.Bool(true),
					AllowPrivilegeEscalation: proto.Bool(false),
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{corev1.Capability("ALL")},
					},
					SeccompProfile: &corev1.SeccompProfile{
						Type: corev1.SeccompProfileTypeRuntimeDefault,
					},
				},
				VolumeMounts: []corev1.VolumeMount{odhServiceCaBundleMount},
			},
		},
		Volumes:                      []corev1.Volume{odhServiceCaBundleVolume},
		AutomountServiceAccountToken: proto.Bool(automountServiceAccountToken),
		ServiceAccountName:           serviceAccountName,
		ImagePullSecrets:             []corev1.LocalObjectReference{},
	}
}

func TestCustomizeRouterPodSpec(t *testing.T) {
	authEnabled := map[string]string{constants.ODHKserveRawAuth: "true"}
	authDisabled := map[string]string{constants.ODHKserveRawAuth: "false"}

	scenarios := []struct {
		name     string
		graph    *v1alpha1.InferenceGraph
		config   *RouterConfig
		expected func(graphJSON string) *corev1.PodSpec
	}{
		{
			name:   "TLS and service CA bundle go ahead of the upstream args and env",
			graph:  odhTestGraph(nil, ""),
			config: &odhTestRouterConfig,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpec(
					[]string{"--enable-tls", "--graph-json", graphJSON},
					[]corev1.EnvVar{odhSSLCertFileEnv},
					"default", false)
			},
		},
		{
			name:   "SSL_CERT_FILE precedes PROPAGATE_HEADERS",
			graph:  odhTestGraph(nil, ""),
			config: &odhTestRouterConfigWithHeaders,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpec(
					[]string{"--enable-tls", "--graph-json", graphJSON},
					[]corev1.EnvVar{odhSSLCertFileEnv, odhPropagateHeadersEnv},
					"default", false)
			},
		},
		{
			name:   "auth args follow the graph JSON and the router runs as the auth-verifier",
			graph:  odhTestGraph(authEnabled, ""),
			config: &odhTestRouterConfigWithHeaders,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpec(
					[]string{"--enable-tls", "--graph-json", graphJSON, "--enable-auth", "--inferencegraph-name", odhTestGraphName},
					[]corev1.EnvVar{odhSSLCertFileEnv, odhPropagateHeadersEnv},
					odhTestGraphName+"-auth-verifier", true)
			},
		},
		{
			name:   "auth annotation other than true keeps auth off",
			graph:  odhTestGraph(authDisabled, ""),
			config: &odhTestRouterConfig,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpec(
					[]string{"--enable-tls", "--graph-json", graphJSON},
					[]corev1.EnvVar{odhSSLCertFileEnv},
					"default", false)
			},
		},
		{
			name:   "the default ServiceAccount replaces spec.serviceAccountName",
			graph:  odhTestGraph(nil, "custom-sa"),
			config: &odhTestRouterConfig,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpec(
					[]string{"--enable-tls", "--graph-json", graphJSON},
					[]corev1.EnvVar{odhSSLCertFileEnv},
					"default", false)
			},
		},
		{
			name:   "enable-tls false serves HTTP and still trusts the service CA",
			graph:  odhTestGraph(map[string]string{constants.ODHKserveEnableTLS: "false"}, ""),
			config: &odhTestRouterConfig,
			expected: func(graphJSON string) *corev1.PodSpec {
				return odhExpectedRouterPodSpecScheme(
					[]string{"--graph-json", graphJSON},
					[]corev1.EnvVar{odhSSLCertFileEnv},
					"default", false, corev1.URISchemeHTTP)
			},
		},
	}

	for _, tt := range scenarios {
		t.Run(tt.name, func(t *testing.T) {
			result := createInferenceGraphPodSpec(tt.graph, tt.config)
			if err := customizeRouterPodSpec(context.Background(), nil, tt.graph, result); err != nil {
				t.Fatalf("customizeRouterPodSpec: %v", err)
			}

			if diff := cmp.Diff(tt.expected(odhTestGraphJSON(t, tt.graph)), result); diff != "" {
				t.Errorf("unexpected router pod spec (-want +got): %v", diff)
			}
		})
	}
}

func TestCustomizeRouterPodSpecRejectsAuthWithoutTLS(t *testing.T) {
	graph := odhTestGraph(map[string]string{
		constants.ODHKserveEnableTLS: "false",
		constants.ODHKserveRawAuth:   "true",
	}, "")
	podSpec := createInferenceGraphPodSpec(graph, &odhTestRouterConfig)
	original := podSpec.DeepCopy()

	err := customizeRouterPodSpec(context.Background(), nil, graph, podSpec)
	require.ErrorContains(t, err, "require TLS")
	require.Equal(t, original, podSpec)
}

func TestCustomizeRouterPodSpecToleratesMissingPodSpec(t *testing.T) {
	graph := odhTestGraph(map[string]string{constants.ODHKserveRawAuth: "true"}, "")

	if err := customizeRouterPodSpec(context.Background(), nil, graph, nil); err != nil {
		t.Fatalf("nil pod spec: %v", err)
	}

	empty := &corev1.PodSpec{}
	if err := customizeRouterPodSpec(context.Background(), nil, graph, empty); err != nil {
		t.Fatalf("empty pod spec: %v", err)
	}
	if diff := cmp.Diff(&corev1.PodSpec{}, empty); diff != "" {
		t.Errorf("pod spec without containers should stay untouched (-want +got): %v", diff)
	}

	withoutProbe := &corev1.PodSpec{Containers: []corev1.Container{{Name: odhTestGraphName}}}
	if err := customizeRouterPodSpec(context.Background(), nil, graph, withoutProbe); err != nil {
		t.Fatalf("pod spec without probe: %v", err)
	}
	if withoutProbe.Containers[0].ReadinessProbe != nil {
		t.Errorf("readiness probe should not be created, got %v", withoutProbe.Containers[0].ReadinessProbe)
	}
}

func TestCustomizeRouterPodSpecProjectsClusterTLSProfile(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	strictModern := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: configv1.APIServerSpec{
			TLSAdherence:       configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
		},
	}).Build()

	podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
	require.NoError(t, customizeRouterPodSpec(context.Background(), strictModern, odhTestGraph(nil, ""), podSpec))

	router := podSpec.Containers[0]
	require.Equal(t, "--enable-tls", router.Args[0])
	// The profile args follow the graph JSON argument.
	minIdx := slices.Index(router.Args, "--tls-min-version")
	require.NotEqual(t, -1, minIdx)
	require.Equal(t, "VersionTLS13", router.Args[minIdx+1])
	curveIdx := slices.Index(router.Args, "--tls-curve-preferences")
	require.NotEqual(t, -1, curveIdx)
	// The router sidecar is built as a strict-FIPS binary, so the projection
	// filters the profile groups to the FIPS-approved set: Modern's
	// X25519MLKEM768 and X25519 drop out, leaving P-256 and P-384.
	require.Equal(t, "23,24", router.Args[curveIdx+1])
	// TLS 1.3 manages cipher selection internally, so no cipher flag is added.
	require.NotContains(t, router.Args, "--tls-cipher-suites")
}

func TestCustomizeRouterPodSpecRespectsAdherenceGate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))

	tests := []struct {
		name      string
		adherence configv1.TLSAdherencePolicy
	}{
		{"NoOpinion", configv1.TLSAdherencePolicyNoOpinion},
		{"Legacy", configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Spec: configv1.APIServerSpec{
					TLSAdherence:       tt.adherence,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
				},
			}).Build()

			podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
			require.NoError(t, customizeRouterPodSpec(context.Background(), reader, odhTestGraph(nil, ""), podSpec))

			router := podSpec.Containers[0]
			require.Equal(t, "--enable-tls", router.Args[0])
			require.NotContains(t, router.Args, "--tls-min-version")
			require.NotContains(t, router.Args, "--tls-cipher-suites")
			require.NotContains(t, router.Args, "--tls-curve-preferences")
		})
	}
}

func TestCustomizeRouterPodSpecRollsPodTemplateOnProfileChange(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	profile := func(profileType configv1.TLSProfileType) client.Reader {
		return fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&configv1.APIServer{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: configv1.APIServerSpec{
				TLSAdherence:       configv1.TLSAdherencePolicyStrictAllComponents,
				TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: profileType},
			},
		}).Build()
	}

	customize := func(reader client.Reader) []string {
		podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
		require.NoError(t, customizeRouterPodSpec(context.Background(), reader, odhTestGraph(nil, ""), podSpec))
		return podSpec.Containers[0].Args
	}

	// The router args are part of the pod template: changing the cluster
	// profile changes the args, which rolls the deployment.
	intermediateArgs := customize(profile(configv1.TLSProfileIntermediateType))
	modernArgs := customize(profile(configv1.TLSProfileModernType))
	require.NotEqual(t, intermediateArgs, modernArgs)
	require.Contains(t, modernArgs, "VersionTLS13")
	require.Contains(t, intermediateArgs, "VersionTLS12")
}

func TestCustomizeRouterPodSpecFailsClosedOnUnresolvableProfile(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	unavailable := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: configv1.APIServerSpec{
			TLSAdherence:       configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileCustomType},
		},
	}).Build()

	podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
	err := customizeRouterPodSpec(context.Background(), unavailable, odhTestGraph(nil, ""), podSpec)
	require.Error(t, err)
}

func TestRouterTLSEnabled(t *testing.T) {
	on := true
	off := false
	tests := []struct {
		name       string
		annotation *string
		configured *bool
		want       bool
	}{
		{name: "no annotation and no config", want: true},
		{name: "no annotation and config false", configured: &off, want: false},
		{name: "no annotation and config true", configured: &on, want: true},
		{name: "annotation false overrides config true", annotation: proto.String("false"), configured: &on, want: false},
		{name: "annotation true overrides config false", annotation: proto.String("true"), configured: &off, want: true},
		{name: "annotation false is case insensitive", annotation: proto.String(" FALSE "), want: false},
		{name: "annotation true is case insensitive", annotation: proto.String(" TRUE "), configured: &off, want: true},
		{name: "other annotation falls through to config false", annotation: proto.String("no"), configured: &off, want: false},
		{name: "other annotation falls through to the default", annotation: proto.String(""), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var annotations map[string]string
			if tt.annotation != nil {
				annotations = map[string]string{constants.ODHKserveEnableTLS: *tt.annotation}
			}
			require.Equal(t, tt.want, routerTLSEnabled(odhTestGraph(annotations, ""), tt.configured))
		})
	}
	require.True(t, routerTLSEnabled(nil, nil))
}

func TestCustomizeRouterPodSpecHonorsRouterEnableTLS(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, configv1.AddToScheme(scheme))
	reader := func(router string) client.Reader {
		return fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      constants.InferenceServiceConfigMapName,
				Namespace: constants.KServeNamespace,
			},
			Data: map[string]string{"router": router},
		}).Build()
	}

	t.Run("config false disables TLS", func(t *testing.T) {
		podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
		require.NoError(t, customizeRouterPodSpec(context.Background(), reader(`{"enableTLS": false}`), odhTestGraph(nil, ""), podSpec))
		require.NotContains(t, podSpec.Containers[0].Args, "--enable-tls")
		require.Equal(t, corev1.URISchemeHTTP, podSpec.Containers[0].ReadinessProbe.HTTPGet.Scheme)
	})

	t.Run("config false with auth enabled is rejected", func(t *testing.T) {
		graph := odhTestGraph(map[string]string{constants.ODHKserveRawAuth: "true"}, "")
		podSpec := createInferenceGraphPodSpec(graph, &odhTestRouterConfig)
		err := customizeRouterPodSpec(context.Background(), reader(`{"enableTLS": false}`), graph, podSpec)
		require.ErrorContains(t, err, "require TLS")
	})

	t.Run("annotation true overrides config false", func(t *testing.T) {
		graph := odhTestGraph(map[string]string{constants.ODHKserveEnableTLS: "true"}, "")
		podSpec := createInferenceGraphPodSpec(graph, &odhTestRouterConfig)
		require.NoError(t, customizeRouterPodSpec(context.Background(), reader(`{"enableTLS": false}`), graph, podSpec))
		require.Equal(t, "--enable-tls", podSpec.Containers[0].Args[0])
		require.Equal(t, corev1.URISchemeHTTPS, podSpec.Containers[0].ReadinessProbe.HTTPGet.Scheme)
	})

	t.Run("invalid router document fails the reconcile", func(t *testing.T) {
		podSpec := createInferenceGraphPodSpec(odhTestGraph(nil, ""), &odhTestRouterConfig)
		err := customizeRouterPodSpec(context.Background(), reader(`{"enableTLS":`), odhTestGraph(nil, ""), podSpec)
		require.Error(t, err)
	})
}

func TestCustomizeRouterPodSpecSkipsProfileWhenTLSDisabled(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, configv1.AddToScheme(scheme))
	unavailable := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(&configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: configv1.APIServerSpec{
			TLSAdherence:       configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileCustomType},
		},
	}).Build()

	graph := odhTestGraph(map[string]string{constants.ODHKserveEnableTLS: "false"}, "")
	podSpec := createInferenceGraphPodSpec(graph, &odhTestRouterConfig)
	require.NoError(t, customizeRouterPodSpec(context.Background(), unavailable, graph, podSpec))
	require.NotContains(t, podSpec.Containers[0].Args, "--enable-tls")
	require.NotContains(t, podSpec.Containers[0].Args, "--tls-min-version")
	require.Equal(t, corev1.URISchemeHTTP, podSpec.Containers[0].ReadinessProbe.HTTPGet.Scheme)
}
