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
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	osv1 "github.com/openshift/api/route/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// manualRouteHost labels the specs that report the Route host themselves.
const manualRouteHost = "manual-route-host"

// envtest runs no OpenShift router, so nothing reports a host on the Routes the controller
// creates, and a running graph is not Ready without one. The specs shared with upstream do not
// know about Routes, so every spec gets a stand-in router unless it is labelled manualRouteHost.
var _ = BeforeEach(func() {
	if slices.Contains(CurrentSpecReport().Labels(), manualRouteHost) {
		return
	}

	watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithCancel(context.Background())
	routes, err := watcher.Watch(ctx, &osv1.RouteList{})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		routes.Stop()
		cancel()
	})

	go func() {
		for event := range routes.ResultChan() {
			route, ok := event.Object.(*osv1.Route)
			if !ok || len(route.Status.Ingress) > 0 {
				continue
			}
			route.Status.Ingress = []osv1.RouteIngress{{Host: route.Name + "." + route.Namespace + ".apps.example.test"}}
			// A conflict or a deleted Route needs no handling: the next event for it comes anyway.
			_ = watcher.Status().Update(ctx, route)
		}
	}()
})
