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

package llmisvc

import (
	routev1 "github.com/openshift/api/route/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"

	"github.com/kserve/kserve/pkg/constants"
	"github.com/kserve/kserve/pkg/controller/manageropts"
)

// PlatformOptions adds ODH Route support and cache scopes to the LLMI manager.
func PlatformOptions(_ *rest.Config) []manageropts.Option {
	return []manageropts.Option{
		manageropts.WithSchemes(routev1.AddToScheme),
		manageropts.WithDirectReads(&routev1.Route{}),
		withoutRouteSecrets,
		applyODHCacheOptions,
	}
}

// withoutRouteSecrets keeps Route keys and certificates out of the cache. The Route watch
// covers all namespaces, and the controller reads no Route keys, certificates or annotations.
// All annotations go: kubectl apply copies the whole Route, key included, into one, and other
// tools may do the same. Cached Routes have no annotations, so a reader of one needs a change here.
func withoutRouteSecrets(opts *ctrl.Options) error {
	opts.Cache.DefaultTransform = stripRouteSecrets
	return nil
}

func stripRouteSecrets(obj any) (any, error) {
	route, ok := obj.(*routev1.Route)
	if !ok {
		return obj, nil
	}

	route.Annotations = nil
	if tls := route.Spec.TLS; tls != nil {
		tls.Key = ""
		tls.Certificate = ""
		tls.CACertificate = ""
		tls.DestinationCACertificate = ""
	}

	return route, nil
}

func applyODHCacheOptions(opts *ctrl.Options) error {
	// Include the installed helper definitions as well as the global config.
	for obj, cfg := range opts.Cache.ByObject {
		if _, ok := obj.(*corev1.ConfigMap); ok {
			if cfg.Namespaces == nil {
				cfg.Namespaces = make(map[string]cache.Config)
			}
			cfg.Namespaces[constants.KServeNamespace] = cache.Config{}
			opts.Cache.ByObject[obj] = cfg
		}
	}

	// Watch the platform CA signing Secret in its dedicated namespace while
	// retaining the existing label-based cache for workload Secrets.
	for obj, cfg := range opts.Cache.ByObject {
		if _, ok := obj.(*corev1.Secret); !ok {
			continue
		}
		labelSel := cfg.Label
		if labelSel == nil {
			labelSel = cfg.Namespaces[cache.AllNamespaces].LabelSelector
		}

		opts.Cache.ByObject[obj] = cache.ByObject{
			Namespaces: map[string]cache.Config{
				ServiceCASigningSecretNamespace: {
					FieldSelector: fields.SelectorFromSet(map[string]string{
						"metadata.name": ServiceCASigningSecretName,
					}),
				},
				cache.AllNamespaces: {
					LabelSelector: labelSel,
				},
			},
		}
		return nil
	}

	ctrl.Log.WithName("llmisvc").WithValues("distro", "opendatahub").Info(
		"WARNING: Secret entry not found in cache.ByObject; CA signing secret will not be watched",
	)
	return nil
}
