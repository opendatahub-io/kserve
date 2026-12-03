package kservemodule

import (
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestConfigureCache(t *testing.T) {
	for _, ns := range []string{"", "custom-apps", modelCacheNamespace, consoleDashboardsNamespace} {
		t.Run(ns, func(t *testing.T) {
			t.Setenv("APPLICATIONS_NAMESPACE", ns)
			g := NewWithT(t)
			opts := ctrl.Options{}
			ConfigureCache(&opts)
			if ns == "" {
				ns = "opendatahub"
			}
			for obj, config := range opts.Cache.ByObject {
				expected := map[string]bool{ns: true, modelCacheNamespace: true}
				if _, ok := obj.(*corev1.ConfigMap); ok {
					expected[consoleDashboardsNamespace] = true
				}
				g.Expect(config.Namespaces).To(HaveLen(len(expected)))
				for name := range expected {
					g.Expect(config.Namespaces).To(HaveKey(name))
				}
				g.Expect(config.Label).To(BeNil())
				g.Expect(config.Field).To(BeNil())
			}
			g.Expect(opts.Cache.ByObject).To(HaveLen(2))
			g.Expect(opts.Client.Cache.DisableFor).To(ConsistOf(&corev1.ConfigMap{}, &corev1.Secret{}))
		})
	}
}

func TestAllocatableNamesEqualIncludesQuantities(t *testing.T) {
	quantity := func(value string) resource.Quantity { return resource.MustParse(value) }

	tests := []struct {
		name string
		a, b corev1.ResourceList
		want bool
	}{
		{name: "same", a: corev1.ResourceList{"nvidia.com/gpu": quantity("1")}, b: corev1.ResourceList{"nvidia.com/gpu": quantity("1")}, want: true},
		{name: "quantity changed", a: corev1.ResourceList{"nvidia.com/gpu": quantity("0")}, b: corev1.ResourceList{"nvidia.com/gpu": quantity("1")}, want: false},
		{name: "key missing", a: corev1.ResourceList{"nvidia.com/gpu": quantity("1")}, b: corev1.ResourceList{}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := allocatableNamesEqual(tc.a, tc.b); got != tc.want {
				t.Fatalf("allocatableNamesEqual() = %v, want %v", got, tc.want)
			}
		})
	}
}
