package kservemodule

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	. "github.com/onsi/gomega"
)

// serviceMonitor builds a ServiceMonitor with one endpoint per serverName. An
// empty serverName produces an endpoint with a tlsConfig that has no serverName.
func serviceMonitor(name string, serverNames ...string) unstructured.Unstructured {
	endpoints := make([]interface{}, 0, len(serverNames))
	for _, serverName := range serverNames {
		tlsConfig := map[string]interface{}{"ca": map[string]interface{}{"configMap": map[string]interface{}{
			"name": "openshift-service-ca.crt", "key": "service-ca.crt",
		}}}
		if serverName != "" {
			tlsConfig["serverName"] = serverName
		}
		endpoints = append(endpoints, map[string]interface{}{
			"path": "/metrics", "port": "https", "scheme": "https", "tlsConfig": tlsConfig,
		})
	}

	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata":   map[string]interface{}{"name": name, "namespace": "opendatahub"},
		"spec":       map[string]interface{}{"endpoints": endpoints},
	}}
}

func serverNames(t *testing.T, res unstructured.Unstructured) []string {
	t.Helper()
	endpoints, _, err := unstructured.NestedSlice(res.Object, "spec", "endpoints")
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	names := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		name, _, err := unstructured.NestedString(endpoint.(map[string]interface{}), "tlsConfig", "serverName")
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		names = append(names, name)
	}

	return names
}

func TestRetargetServiceMonitorServerNames_RewritesNamespaceSegment(t *testing.T) {
	g := NewWithT(t)
	resources := []unstructured.Unstructured{
		// The namespace frozen in at kustomize build time, per RHAI-136553.
		serviceMonitor("odh-model-controller-metrics-monitor",
			"odh-model-controller-metrics-service.odh-model-controller-system.svc"),
		serviceMonitor("model-serving-api-metrics", "model-serving-api.opendatahub.svc"),
	}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(Equal(2))
	g.Expect(serverNames(t, resources[0])).To(ConsistOf(
		"odh-model-controller-metrics-service.redhat-ods-applications.svc"))
	g.Expect(serverNames(t, resources[1])).To(ConsistOf(
		"model-serving-api.redhat-ods-applications.svc"))
}

func TestRetargetServiceMonitorServerNames_HandlesEveryEndpoint(t *testing.T) {
	g := NewWithT(t)
	resources := []unstructured.Unstructured{serviceMonitor("multi",
		"metrics.odh-model-controller-system.svc",
		"metrics.odh-model-controller-system.svc.cluster.local",
		"", // endpoint whose tlsConfig omits serverName
	)}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(Equal(2))
	g.Expect(serverNames(t, resources[0])).To(Equal([]string{
		"metrics.redhat-ods-applications.svc",
		"metrics.redhat-ods-applications.svc.cluster.local",
		"",
	}))
}

func TestRetargetServiceMonitorServerNames_LeavesUnrelatedValuesAlone(t *testing.T) {
	g := NewWithT(t)
	// An external hostname, an already-correct name, and a non-ServiceMonitor
	// resource that happens to carry the same field path.
	monitor := serviceMonitor("mixed",
		"prometheus.example.com",
		"metrics.redhat-ods-applications.svc",
	)
	other := serviceMonitor("not-a-monitor", "metrics.odh-model-controller-system.svc")
	other.SetKind("PodMonitor")
	resources := []unstructured.Unstructured{monitor, other}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(Equal(0))
	g.Expect(serverNames(t, resources[0])).To(Equal([]string{
		"prometheus.example.com",
		"metrics.redhat-ods-applications.svc",
	}))
	g.Expect(serverNames(t, resources[1])).To(ConsistOf("metrics.odh-model-controller-system.svc"))
}

func TestRetargetServiceMonitorServerNames_NoEndpointsOrNoNamespace(t *testing.T) {
	g := NewWithT(t)
	bare := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata":   map[string]interface{}{"name": "bare"},
	}}

	retargeted, err := retargetServiceMonitorServerNames([]unstructured.Unstructured{bare}, "redhat-ods-applications")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(Equal(0))

	resources := []unstructured.Unstructured{serviceMonitor("m", "metrics.odh-model-controller-system.svc")}
	retargeted, err = retargetServiceMonitorServerNames(resources, "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(Equal(0))
	g.Expect(serverNames(t, resources[0])).To(ConsistOf("metrics.odh-model-controller-system.svc"))
}

func TestModelControllerPostRender_RetargetsServerNames(t *testing.T) {
	g := NewWithT(t)
	r := &KserveModuleReconciler{applicationsNamespace: "redhat-ods-applications"}
	resources := []unstructured.Unstructured{
		serviceMonitor("odh-model-controller-metrics-monitor",
			"odh-model-controller-metrics-service.odh-model-controller-system.svc"),
	}

	result, err := modelControllerPostRender(context.Background(), r, nil, resources)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result).To(HaveLen(1))
	g.Expect(serverNames(t, result[0])).To(ConsistOf(
		"odh-model-controller-metrics-service.redhat-ods-applications.svc"))
}
