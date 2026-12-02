package kservemodule

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// VerifyImageParams checks that every component image override can be applied
// from the packaged manifest tree. The reconciler applies RELATED_IMAGE
// overrides by rewriting each component's params.env, so a missing params.env
// (or an imageMap key absent from it) silently drops that override.
//
// Run this against the tree assembled by get_kserve_manifests.sh so packaging
// regressions such as RHOAIENG-89454 fail the operator image build.
func VerifyImageParams(manifestRoot string) error {
	var errs []error
	for _, comp := range components {
		if len(comp.imageMap) == 0 {
			continue
		}

		componentPath := filepath.Join(manifestRoot, comp.dirName(), comp.sourcePath)
		paramsPath, err := resolveParamsEnv(componentPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: resolving params.env: %w", comp.name, err))
			continue
		}

		params, err := parseParams(paramsPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: reading %s: %w", comp.name, paramsPath, err))
			continue
		}

		missing := make([]string, 0, len(comp.imageMap))
		for key := range comp.imageMap {
			if _, ok := params[key]; !ok {
				missing = append(missing, key)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			errs = append(errs, fmt.Errorf("%s: %s is missing image parameter(s): %s", comp.name, paramsPath, strings.Join(missing, ", ")))
		}
	}
	return errors.Join(errs...)
}
