# Manifest lint profile registry for kube-linter.
#
# Include from the root Makefile (GNU Make):
#
#     include hack/lint-manifests.mk
#
# One explicit target per deployment context calls the generic engine
# (hack/lint-manifests.sh), which lints exactly one profile per
# invocation and never changes when profiles change. Targets are
# enumerated — not a pattern rule — so a mistyped profile name fails
# with "No rule to make target" instead of linting nothing.
#
# Per-profile failure level: findings fail by default. To make one
# profile advisory (findings warn; operational errors still fail), set a
# target-specific variable next to its target, with the rationale and
# re-arm path (delete the override line; tracking issue) in a comment:
#
#     # Vendored manifests; fixes are upstream (tracked in ISSUE-1).
#     # Re-arm: delete the override line.
#     # lint-manifests/vendored-rhai: KUBE_LINTER_FAIL_ON_FINDINGS = false
#
# Profiles (RHAI deployment path, see .kube-linter.yaml for scope evidence):
#   module         kserve-module/config — applied by the ODH operator
#                  (opendatahub-operator manifests-config.yaml)
#   odh, odh-crds, odh-xks, odh-modelcache, dashboards, dashboards-odc —
#                  rendered and applied by the kserve-module operator
#                  (kserve-module/pkg/kservemodule/constants.go)
# Renderer: Kustomize at the repository's single pin — KUSTOMIZE_VERSION
# in kserve-deps.env, the one Makefile.tools.mk consumes — with
# --load-restrictor LoadRestrictionsNone (hack/validate-manifests.sh
# precedent). Linter: kube-linter v0.8.3 via module-pinned go run.

LINT_PROFILES := module odh odh-crds odh-xks odh-modelcache dashboards dashboards-odc

.PHONY: lint-manifests print-lint-profiles $(addprefix lint-manifests/,$(LINT_PROFILES))

lint-manifests/module:
	bash ./hack/lint-manifests.sh module kserve-module/config/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone kserve-module/config

lint-manifests/odh:
	bash ./hack/lint-manifests.sh odh config/overlays/odh/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/overlays/odh

lint-manifests/odh-crds:
	bash ./hack/lint-manifests.sh odh-crds config/overlays/odh-crds/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/overlays/odh-crds

lint-manifests/odh-xks:
	bash ./hack/lint-manifests.sh odh-xks config/overlays/odh-xks/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/overlays/odh-xks

lint-manifests/odh-modelcache:
	bash ./hack/lint-manifests.sh odh-modelcache config/overlays/odh-modelcache/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/overlays/odh-modelcache

lint-manifests/dashboards:
	bash ./hack/lint-manifests.sh dashboards config/monitoring/llmisvc/dashboards/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/monitoring/llmisvc/dashboards

lint-manifests/dashboards-odc:
	bash ./hack/lint-manifests.sh dashboards-odc config/monitoring/llmisvc/dashboards-odc/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION) build \
	  --enable-helm --load-restrictor LoadRestrictionsNone config/monitoring/llmisvc/dashboards-odc

lint-manifests: ## Lint every manifest profile (all run; fails afterwards)
	@failed=0; for profile in $(LINT_PROFILES); do \
	  $(MAKE) --no-print-directory lint-manifests/$$profile || failed=1; done; exit $$failed

print-lint-profiles: ## Print the lint profile list, one per line
	@printf '%s\n' $(LINT_PROFILES)
