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
	"testing"

	osv1 "github.com/openshift/api/route/v1"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha1"
	"github.com/kserve/kserve/pkg/constants"
)

func TestOpenShiftRouteReconcilerHostname(t *testing.T) {
	const (
		graphName = "route-ig"
		namespace = "team-a"
		routeHost = "route-ig-team-a.apps.example.com"
		noHostYet = "has no ingress host yet"
	)

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, osv1.AddToScheme(scheme))

	graph := func(annotations, labels map[string]string) *v1alpha1.InferenceGraph {
		return &v1alpha1.InferenceGraph{
			ObjectMeta: metav1.ObjectMeta{
				Name:        graphName,
				Namespace:   namespace,
				Annotations: annotations,
				Labels:      labels,
			},
		}
	}
	stopped := map[string]string{constants.StopAnnotationKey: "true"}
	clusterLocal := map[string]string{constants.NetworkVisibility: constants.ClusterLocalVisibility}

	scenarios := []struct {
		name string
		// graph is what the reconciler is called with.
		graph *v1alpha1.InferenceGraph
		// routeExists says whether the graph's Route is there before the call, and
		// ingress is the status a router wrote on it.
		routeExists bool
		ingress     []osv1.RouteIngress
		wantHost    string
		wantErr     string
		wantRoute   bool
	}{
		{
			name:      "a Route created in this call has no host yet",
			graph:     graph(nil, nil),
			wantErr:   noHostYet,
			wantRoute: true,
		},
		{
			name:        "a Route no router has picked up has no host yet",
			graph:       graph(nil, nil),
			routeExists: true,
			wantErr:     noHostYet,
			wantRoute:   true,
		},
		{
			name:        "the host a router reported is returned",
			graph:       graph(nil, nil),
			routeExists: true,
			ingress:     []osv1.RouteIngress{{Host: routeHost}},
			wantHost:    routeHost,
			wantRoute:   true,
		},
		{
			name:        "a stopped graph does not wait for a host",
			graph:       graph(stopped, nil),
			routeExists: true,
			wantRoute:   true,
		},
		{
			name:      "a stopped graph does not wait for the host of a new Route",
			graph:     graph(stopped, nil),
			wantRoute: true,
		},
		{
			name:        "a cluster-local graph gets the Service hostname and loses its Route",
			graph:       graph(nil, clusterLocal),
			routeExists: true,
			ingress:     []osv1.RouteIngress{{Host: routeHost}},
			wantHost:    graphName + "." + namespace + ".svc.cluster.local",
		},
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			builder := fakeclient.NewClientBuilder().WithScheme(scheme)
			reconciler := OpenShiftRouteReconciler{Scheme: scheme}
			if tc.routeExists {
				// Built from a public graph, so its spec matches what Reconcile wants
				// whenever Reconcile keeps the Route.
				route, err := reconciler.buildOpenShiftRoute(graph(nil, nil))
				require.NoError(t, err)
				route.Status.Ingress = tc.ingress
				builder = builder.WithObjects(&route)
			}
			reconciler.Client = builder.Build()

			host, err := reconciler.Reconcile(t.Context(), tc.graph)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantHost, host)

			route := &osv1.Route{}
			err = reconciler.Client.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: graphName + "-route"}, route)
			if tc.wantRoute {
				require.NoError(t, err)
			} else {
				require.True(t, apierrors.IsNotFound(err), "Route still exists: %v", err)
			}
		})
	}
}
