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

package llmisvc_test

import (
	"testing"

	routev1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kserve/kserve/pkg/controller/manageropts"
	"github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc"
)

func TestRouteCacheDropsTLSKeyMaterial(t *testing.T) {
	const privateKey = "PRIVATE-KEY"

	tests := map[string]struct {
		obj  client.Object
		want client.Object
	}{
		"Route applied with kubectl": {
			obj: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gateway",
					Namespace: "gateways",
					Annotations: map[string]string{
						corev1.LastAppliedConfigAnnotation:    `{"spec":{"tls":{"key":"` + privateKey + `"}}}`,
						"haproxy.router.openshift.io/timeout": "5m",
					},
				},
				Spec: routev1.RouteSpec{
					Host: "gateway.apps.example.com",
					Path: "/path",
					To:   routev1.RouteTargetReference{Kind: "Service", Name: "gateway"},
					Port: &routev1.RoutePort{TargetPort: intstr.FromString("https")},
					TLS: &routev1.TLSConfig{
						Termination:                   routev1.TLSTerminationReencrypt,
						InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyRedirect,
						Key:                           privateKey,
						Certificate:                   "CERTIFICATE",
						CACertificate:                 "CA-CERTIFICATE",
						DestinationCACertificate:      "DESTINATION-CA-CERTIFICATE",
					},
				},
				Status: routev1.RouteStatus{Ingress: []routev1.RouteIngress{{Host: "gateway.apps.example.com"}}},
			},
			want: &routev1.Route{
				ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: "gateways"},
				Spec: routev1.RouteSpec{
					Host: "gateway.apps.example.com",
					Path: "/path",
					To:   routev1.RouteTargetReference{Kind: "Service", Name: "gateway"},
					Port: &routev1.RoutePort{TargetPort: intstr.FromString("https")},
					TLS: &routev1.TLSConfig{
						Termination:                   routev1.TLSTerminationReencrypt,
						InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyRedirect,
					},
				},
				Status: routev1.RouteStatus{Ingress: []routev1.RouteIngress{{Host: "gateway.apps.example.com"}}},
			},
		},
		"Route without TLS or annotations": {
			obj:  &routev1.Route{Spec: routev1.RouteSpec{Host: "plain.apps.example.com"}},
			want: &routev1.Route{Spec: routev1.RouteSpec{Host: "plain.apps.example.com"}},
		},
		"other kinds": {
			obj:  &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{corev1.LastAppliedConfigAnnotation: "{}"}}},
			want: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{corev1.LastAppliedConfigAnnotation: "{}"}}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			// given
			opts := ctrl.Options{Scheme: runtime.NewScheme()}
			require.NoError(t, manageropts.Apply(&opts, llmisvc.PlatformOptions(nil)...))
			require.NotNil(t, opts.Cache.DefaultTransform)

			// when
			got, err := opts.Cache.DefaultTransform(tt.obj.DeepCopyObject())

			// then
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
