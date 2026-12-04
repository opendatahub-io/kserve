package kservemodule

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

// TestVerifyImageParamsAgainstPackagedLayout mirrors the manifest tree that
// kserve-module-controller.Dockerfile assembles with get_kserve_manifests.sh:
// in-repo components keep params.env in the rendered overlay, while the
// external modelcontroller and modelexpress bundles keep it in base/.
//
// Fixtures are generated from the image maps because this test exercises the
// resolution and fallback logic; the image build runs the same check against
// the real cloned manifests.
func TestVerifyImageParamsAgainstPackagedLayout(t *testing.T) {
	g := NewWithT(t)
	root := t.TempDir()
	repoRoot := kserveRepoRoot(t)

	copyFileIntoTree(t,
		filepath.Join(repoRoot, "config", "overlays", "odh", "params.env"),
		filepath.Join(root, "kserve", "overlays", "odh", "params.env"))
	copyFileIntoTree(t,
		filepath.Join(repoRoot, "config", "overlays", "odh-modelcache", "params.env"),
		filepath.Join(root, "kserve", "overlays", "odh-modelcache", "params.env"))

	// Upstream params.env files also carry non-image keys; they must not make
	// the verification fail.
	writeImageParamFixture(t,
		filepath.Join(root, "modelcontroller", "base", "params.env"),
		modelControllerImageParamMap,
		map[string]string{
			"kserve-state":            "managed",
			"modelregistry-state":     "removed",
			"nim-state":               "managed",
			"ray-tls-generator-image": "placeholder:latest",
			"tgis-image":              "placeholder:latest",
		})
	writeImageParamFixture(t,
		filepath.Join(root, "modelexpress", "base", "params.env"),
		modelExpressImageParamMap, nil)

	g.Expect(VerifyImageParams(root)).Should(Succeed())
}

// TestVerifyImageParamsFailsWhenPackagedParamsEnvIsMissing reproduces the
// RHOAIENG-89454 layout: the overlay is rendered, but no params.env is present
// in either the overlay or its sibling base directory.
func TestVerifyImageParamsFailsWhenPackagedParamsEnvIsMissing(t *testing.T) {
	g := NewWithT(t)
	root := t.TempDir()

	writeFile(t,
		filepath.Join(root, "modelcontroller", "overlays", "odh", "kustomization.yaml"),
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n")

	err := VerifyImageParams(root)
	g.Expect(err).Should(HaveOccurred())
	g.Expect(err.Error()).Should(ContainSubstring("modelcontroller"))
	g.Expect(err.Error()).Should(ContainSubstring("params.env"))
}

func TestVerifyImageParamsFailsWhenImageKeyHasNoParamsEntry(t *testing.T) {
	g := NewWithT(t)
	root := t.TempDir()

	writeFile(t,
		filepath.Join(root, "modelcontroller", "base", "params.env"),
		"odh-model-controller=placeholder:latest\n")

	err := VerifyImageParams(root)
	g.Expect(err).Should(HaveOccurred())
	g.Expect(err.Error()).Should(ContainSubstring("odh-model-serving-api"))
}

// TestInRepoParamsEnvKeysHaveImageOverrides guards the opposite direction for
// manifests checked into this repository: a new image parameter that has no
// imageMap entry can never be overridden via RELATED_IMAGE. External bundles
// are excluded because their params.env also carries non-image state keys.
func TestInRepoParamsEnvKeysHaveImageOverrides(t *testing.T) {
	repoRoot := kserveRepoRoot(t)

	for _, comp := range components {
		if comp.name != KserveComponentName && comp.name != ModelCacheComponentName {
			continue
		}

		t.Run(comp.name, func(t *testing.T) {
			g := NewWithT(t)
			paramsPath := filepath.Join(repoRoot, "config", comp.sourcePath, "params.env")
			params, err := parseParams(paramsPath)
			g.Expect(err).ShouldNot(HaveOccurred(), "reading %s", paramsPath)

			for key := range params {
				g.Expect(comp.imageMap).Should(HaveKey(key),
					"%s has key %q with no imageMap entry; RELATED_IMAGE cannot override it", paramsPath, key)
			}
		})
	}
}

func kserveRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			repoRoot := filepath.Dir(dir)
			if _, err := os.Stat(filepath.Join(repoRoot, "config")); err == nil {
				return repoRoot
			}
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("cannot find go.mod above %s", dir)
		}
		dir = parent
	}
}

func copyFileIntoTree(t *testing.T, src, dst string) {
	t.Helper()
	contents, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dst, string(contents))
}

func writeImageParamFixture(t *testing.T, path string, imageMap, extra map[string]string) {
	t.Helper()

	keys := make([]string, 0, len(imageMap))
	for key := range imageMap {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	extraKeys := make([]string, 0, len(extra))
	for key := range extra {
		extraKeys = append(extraKeys, key)
	}
	slices.Sort(extraKeys)

	lines := make([]string, 0, len(keys)+len(extraKeys))
	for _, key := range keys {
		lines = append(lines, key+"=placeholder:latest")
	}
	for _, key := range extraKeys {
		lines = append(lines, key+"="+extra[key])
	}
	writeFile(t, path, strings.Join(lines, "\n")+"\n")
}
