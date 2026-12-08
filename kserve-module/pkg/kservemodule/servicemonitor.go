package kservemodule

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// managedServerNameMonitors names the ServiceMonitors whose serverName the
// component manifests resolve at build time, and so the only ones this module
// corrects. A monitor outside this set is left alone: its serverName may name a
// Service in another namespace on purpose, and nothing here can tell that apart
// from a stale value.
var managedServerNameMonitors = map[string]struct{}{
	"odh-model-controller-metrics-monitor": {},
	"model-serving-api-metrics":            {},
}

// TODO(RHAI-149685): remove this file once odh-model-controller resolves
// serverName from its own NAMESPACE param and that change has reached the
// prefetched manifests. The rewrite below is then a no-op.
//
// retargetServiceMonitorServerNames rewrites the namespace segment of the
// managed ServiceMonitors' tlsConfig.serverName to applicationsNS, and reports
// the endpoints it changed, each as "<monitor> endpoints[<i>]: <old> -> <new>".
//
// The component manifests resolve serverName with a kustomize `replacements`
// block that copies the metrics Service's namespace into the string, so the
// rendered value freezes whichever namespace the kustomization declared
// (odh-model-controller-system, then opendatahub). The real applications
// namespace is only applied afterwards, by a namespace transformer that rewrites
// metadata.namespace plus RBAC and webhook references -- serverName is an opaque
// string to it. On a cluster whose applications namespace is anything else
// (redhat-ods-applications on RHOAI) the scrape then asks TLS for a name the
// service-CA certificate does not carry, and the target stays down with an x509
// hostname mismatch.
//
// Within those monitors, only cluster-local Service DNS names are rewritten;
// see retargetServiceDNSName.
func retargetServiceMonitorServerNames(resources []unstructured.Unstructured, applicationsNS string) ([]string, error) {
	if applicationsNS == "" {
		return nil, nil
	}

	var retargeted []string
	for i := range resources {
		if resources[i].GroupVersionKind().GroupKind() != serviceMonitorGK {
			continue
		}
		name := resources[i].GetName()
		if _, managed := managedServerNameMonitors[name]; !managed {
			continue
		}

		// NestedSlice deep-copies, so the endpoints have to be written back.
		endpoints, found, err := unstructured.NestedSlice(resources[i].Object, "spec", "endpoints")
		if err != nil {
			return retargeted, fmt.Errorf("reading endpoints of ServiceMonitor %s: %w", name, err)
		}
		if !found {
			continue
		}

		changed := false
		for j := range endpoints {
			endpoint, ok := endpoints[j].(map[string]interface{})
			if !ok {
				continue
			}
			current, found, err := unstructured.NestedString(endpoint, "tlsConfig", "serverName")
			if err != nil {
				return retargeted, fmt.Errorf("reading serverName of ServiceMonitor %s: %w", name, err)
			}
			if !found {
				continue
			}
			wanted, ok := retargetServiceDNSName(current, applicationsNS)
			if !ok || wanted == current {
				continue
			}
			if err := unstructured.SetNestedField(endpoint, wanted, "tlsConfig", "serverName"); err != nil {
				return retargeted, fmt.Errorf("setting serverName of ServiceMonitor %s: %w", name, err)
			}
			changed = true
			retargeted = append(retargeted,
				fmt.Sprintf("%s endpoints[%d]: %s -> %s", name, j, current, wanted))
		}

		if !changed {
			continue
		}
		if err := unstructured.SetNestedSlice(resources[i].Object, endpoints, "spec", "endpoints"); err != nil {
			return retargeted, fmt.Errorf("setting endpoints of ServiceMonitor %s: %w", name, err)
		}
	}

	return retargeted, nil
}

// retargetServiceDNSName replaces the namespace segment of a cluster-local
// Service DNS name, i.e. exactly <service>.<namespace>.svc or
// <service>.<namespace>.svc.cluster.local. It reports false for anything else,
// leaving a serverName that names something other than a Service untouched --
// including a name that merely happens to carry an svc label, such as
// metrics.team.svc.example.com.
func retargetServiceDNSName(name, namespace string) (string, bool) {
	parts := strings.Split(name, ".")

	switch len(parts) {
	case 3:
	case 5:
		if parts[3] != "cluster" || parts[4] != "local" {
			return name, false
		}
	default:
		return name, false
	}

	if parts[0] == "" || parts[1] == "" || parts[2] != "svc" {
		return name, false
	}
	parts[1] = namespace

	return strings.Join(parts, "."), true
}
