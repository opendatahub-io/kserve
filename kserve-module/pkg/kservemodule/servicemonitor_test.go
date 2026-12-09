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
	g.Expect(serverNames(t, resources[0])).To(ConsistOf(
		"odh-model-controller-metrics-service.redhat-ods-applications.svc"))
	g.Expect(serverNames(t, resources[1])).To(ConsistOf(
		"model-serving-api.redhat-ods-applications.svc"))
	// The report names each endpoint and both sides of the change, so the log
	// line says what moved rather than just how much.
	g.Expect(retargeted).To(ConsistOf(
		"odh-model-controller-metrics-monitor endpoints[0]: "+
			"odh-model-controller-metrics-service.odh-model-controller-system.svc -> "+
			"odh-model-controller-metrics-service.redhat-ods-applications.svc",
		"model-serving-api-metrics endpoints[0]: "+
			"model-serving-api.opendatahub.svc -> model-serving-api.redhat-ods-applications.svc",
	))
}

func TestRetargetServiceMonitorServerNames_HandlesEveryEndpoint(t *testing.T) {
	g := NewWithT(t)
	resources := []unstructured.Unstructured{serviceMonitor("odh-model-controller-metrics-monitor",
		"metrics.odh-model-controller-system.svc",
		"metrics.odh-model-controller-system.svc.cluster.local",
		"", // endpoint whose tlsConfig omits serverName
	)}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(HaveLen(2))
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
	monitor := serviceMonitor("odh-model-controller-metrics-monitor",
		"prometheus.example.com",
		"metrics.redhat-ods-applications.svc",
	)
	other := serviceMonitor("model-serving-api-metrics", "metrics.odh-model-controller-system.svc")
	other.SetKind("PodMonitor")
	resources := []unstructured.Unstructured{monitor, other}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(BeEmpty())
	g.Expect(serverNames(t, resources[0])).To(Equal([]string{
		"prometheus.example.com",
		"metrics.redhat-ods-applications.svc",
	}))
	g.Expect(serverNames(t, resources[1])).To(ConsistOf("metrics.odh-model-controller-system.svc"))
}

func TestRetargetServiceMonitorServerNames_OnlyManagedMonitors(t *testing.T) {
	g := NewWithT(t)
	// A monitor this module does not ship may point at a Service in another
	// namespace deliberately, so its serverName is none of our business.
	foreign := serviceMonitor("third-party-metrics", "exporter.some-other-namespace.svc")
	managed := serviceMonitor("model-serving-api-metrics", "model-serving-api.opendatahub.svc")
	resources := []unstructured.Unstructured{foreign, managed}

	retargeted, err := retargetServiceMonitorServerNames(resources, "redhat-ods-applications")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(HaveLen(1))
	g.Expect(serverNames(t, resources[0])).To(ConsistOf("exporter.some-other-namespace.svc"))
	g.Expect(serverNames(t, resources[1])).To(ConsistOf("model-serving-api.redhat-ods-applications.svc"))
}

func TestRetargetServiceDNSName_OnlyClusterLocalServiceNames(t *testing.T) {
	g := NewWithT(t)
	rewritten := map[string]string{
		"metrics.odh-model-controller-system.svc":               "metrics.redhat-ods-applications.svc",
		"metrics.odh-model-controller-system.svc.cluster.local": "metrics.redhat-ods-applications.svc.cluster.local",
	}
	for in, want := range rewritten {
		got, ok := retargetServiceDNSName(in, "redhat-ods-applications")
		g.Expect(ok).To(BeTrue(), "expected %q to be a Service DNS name", in)
		g.Expect(got).To(Equal(want))
	}

	// A name is only retargeted when it is exactly <service>.<namespace>.svc,
	// optionally suffixed with .cluster.local. Everything else is somebody
	// else's hostname, even when an svc label sits in the third position.
	for _, in := range []string{
		"metrics.team.svc.example.com",
		"metrics.ns.svc.cluster",
		"metrics.ns.svc.cluster.local.example.com",
		"metrics..svc",
		".ns.svc",
		"metrics.ns.service",
		"prometheus.example.com",
		"metrics",
		"",
	} {
		got, ok := retargetServiceDNSName(in, "redhat-ods-applications")
		g.Expect(ok).To(BeFalse(), "expected %q to be left alone", in)
		g.Expect(got).To(Equal(in))
	}
}

func TestRetargetServiceMonitorServerNames_NoEndpointsOrNoNamespace(t *testing.T) {
	g := NewWithT(t)
	bare := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "monitoring.coreos.com/v1",
		"kind":       "ServiceMonitor",
		"metadata":   map[string]interface{}{"name": "odh-model-controller-metrics-monitor"},
	}}

	retargeted, err := retargetServiceMonitorServerNames([]unstructured.Unstructured{bare}, "redhat-ods-applications")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(BeEmpty())

	resources := []unstructured.Unstructured{serviceMonitor("odh-model-controller-metrics-monitor", "metrics.odh-model-controller-system.svc")}
	retargeted, err = retargetServiceMonitorServerNames(resources, "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(retargeted).To(BeEmpty())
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
