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
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	routev1 "github.com/openshift/api/route/v1"
	clientsetfake "k8s.io/client-go/kubernetes/fake"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/kserve/kserve/pkg/apis/serving/v1alpha2"
	"github.com/kserve/kserve/pkg/controller/v1alpha2/llmisvc"
)

// serviceWithStatus builds addresses from "<origin kind> <url>" entries, "-" for no
// origin. URLs without a path get the service's own, /test-ns/test-svc.
func serviceWithStatus(t *testing.T, url string, addresses ...string) *v1alpha2.LLMInferenceService {
	t.Helper()
	parse := func(raw string) *apis.URL {
		u, err := apis.ParseURL(raw)
		NewWithT(t).Expect(err).ToNot(HaveOccurred())
		if u.Path == "" {
			u.Path = "/test-ns/test-svc"
		}

		return u
	}

	llmSvc := newTestLLMInferenceService()
	if url != "" {
		llmSvc.Status.URL = parse(url)
	}
	for _, a := range addresses {
		kind, raw, _ := strings.Cut(a, " ")
		address := v1alpha2.SourcedAddress{Addressable: duckv1.Addressable{URL: parse(raw)}}
		switch kind {
		case "-":
		case "Route":
			address.Origin = &gwapiv1.ObjectReference{Group: gwapiv1.Group(routev1.GroupName), Kind: "Route", Name: "r"}
		case "Gateway":
			address.Origin = gatewayOrigin("gw", "gw-ns")
		default:
			t.Fatalf("unknown origin kind %q in %q", kind, a)
		}
		llmSvc.Status.Addresses = append(llmSvc.Status.Addresses, address)
	}

	return llmSvc
}

func TestPreferHTTPSRouteURL(t *testing.T) {
	type list = []string
	const local = "http://gw-svc.gw-ns.svc.cluster.local"

	tests := []struct {
		name, url string
		addresses list
		want      string
	}{
		{
			"https Route replaces http Route", "http://plain.example.com",
			list{"Gateway " + local, "Route http://plain.example.com", "Route https://secure.example.com"},
			"https://secure.example.com",
		},
		{
			"first https address in address order", "http://plain.example.com",
			list{"Route http://plain.example.com", "Gateway https://a.example.com", "Route https://b.example.com"},
			"https://a.example.com",
		},
		{
			"https Route of another path", "http://plain.example.com",
			list{"Route http://plain.example.com", "Route https://secure.example.com/other"},
			"http://plain.example.com",
		},
		{
			"https Gateway address replaces http Route", "http://plain.example.com",
			list{"Gateway " + local, "Route http://plain.example.com", "Gateway https://gw.example.com"},
			"https://gw.example.com",
		},
		{
			"internal https Route for an external pick", "http://plain.example.com",
			list{"Route http://plain.example.com", "Route https://secure.bank.local"},
			"http://plain.example.com",
		},
		{
			"external https Route for an internal pick", "http://plain.bank.local",
			list{"Route http://plain.bank.local", "Route https://secure.example.com"},
			"http://plain.bank.local",
		},
		{
			"internal Route host that sorts before the Gateway", "http://a.bank.local",
			list{"Route http://a.bank.local", "Gateway " + local, "Route https://secure.bank.local"},
			"https://secure.bank.local",
		},
		{
			"cluster-local Gateway https for an internal Route pick", "http://a.bank.local",
			list{"Route http://a.bank.local", "Gateway " + local, "Gateway https://gw-svc.gw-ns.svc.cluster.local"},
			"http://a.bank.local",
		},
		{"picked address of no origin", "http://plain.example.com", list{"- http://plain.example.com", "Route https://secure.example.com"}, "http://plain.example.com"},
		{"status.url not in addresses", "http://gone.example.com", list{"Route https://secure.example.com"}, "http://gone.example.com"},
		{
			"cluster-local Gateway pick", local,
			list{"Gateway " + local, "Route https://secure.bank.local"},
			local,
		},
		{
			"http and https Gateway listeners", "http://gw.example.com",
			list{"Gateway http://gw.example.com", "Gateway https://gw.example.com"},
			"http://gw.example.com",
		},
		{
			"http Gateway pick next to an https Route", "http://gw.example.com",
			list{"Gateway http://gw.example.com", "Route https://secure.example.com"},
			"http://gw.example.com",
		},
		{
			"https Route pick", "https://b.example.com",
			list{"Route https://a.example.com", "Route https://b.example.com"},
			"https://b.example.com",
		},
		{"no status.url", "", list{"Route https://secure.example.com"}, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			llmSvc := serviceWithStatus(t, tt.url, tt.addresses...)
			want := serviceWithStatus(t, tt.want, tt.addresses...)

			llmisvc.PreferHTTPSRouteURLForTest(llmSvc)

			g.Expect(llmSvc.Status.URL).To(Equal(want.Status.URL))
			g.Expect(llmSvc.Status.Addresses).To(Equal(want.Status.Addresses))
		})
	}
}

// status.url is written even when the reconcile fails, so the choice comes before
// anything in the hook that can fail. Without the inferenceservice-config ConfigMap
// the hook fails right after it.
func TestReconcileRouterPlatformNetworkingPrefersHTTPSRouteURL(t *testing.T) {
	g := NewWithT(t)
	llmSvc := serviceWithStatus(t, "http://plain.example.com", "Route http://plain.example.com", "Route https://secure.example.com")
	r, _ := newReconciler(newFakeClient())
	r.Clientset = clientsetfake.NewClientset()

	err := llmisvc.ReconcileRouterPlatformNetworkingForTest(r, t.Context(), llmSvc)

	g.Expect(err).To(MatchError(ContainSubstring("failed to load config")))
	g.Expect(llmSvc.Status.URL).To(Equal(serviceWithStatus(t, "https://secure.example.com").Status.URL))
}
