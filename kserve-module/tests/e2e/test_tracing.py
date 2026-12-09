"""E2E tests for tracing endpoint synchronization across versioned presets."""

import copy
import json
import time

import pytest

from conftest import (
    LLMISVC_DEPLOYMENT,
    LLMISVC_CONFIG_RESOURCE,
    NAMESPACE,
    OPERATOR_DEPLOYMENT,
    TIMEOUT_120S,
    get_cr,
    get_jsonpath,
    run,
    wait_for,
    wait_for_deployment,
)


MONITORING_RESOURCE = "monitorings.services.platform.opendatahub.io"
MONITORING_NAME = "default-monitoring"
TRACING_PRESET_SUFFIX = "kserve-config-llm-tracing"
HISTORICAL_PRESET_PREFIX = "v0-0-0-e2e"
PLATFORM_SAMPLE_RATIO = "0.271"
HISTORICAL_SAMPLE_RATIO = "0.739"
PLATFORM_COLLECTOR_SERVICE = "data-science-collector-collector-headless"
PLATFORM_COLLECTOR_PORT = 4317
UPSTREAM_ENDPOINT = "http://otel-collector:4317"
TRACING_EXPORTER = "otlp"
TRACING_SAMPLER = "parentbased_traceidratio"


def _get_tracing_presets(kubectl):
    result = run(
        [
            kubectl,
            "get",
            LLMISVC_CONFIG_RESOURCE,
            "-n",
            NAMESPACE,
            "-o",
            "json",
        ]
    )
    items = json.loads(result.stdout).get("items", [])
    return {
        item["metadata"]["name"]: item
        for item in items
        if item["metadata"]["name"].endswith(TRACING_PRESET_SUFFIX)
    }


def _tracing_spec(preset):
    return preset.get("spec", {}).get("tracing", {})


def _monitoring(kubectl):
    result = run(
        [kubectl, "get", MONITORING_RESOURCE, MONITORING_NAME, "-o", "json"],
        check=False,
    )
    if result.returncode != 0:
        stderr = result.stderr.lower()
        if (
            "not found" in stderr
            or "no matches for kind" in stderr
            or "doesn't have a resource type" in stderr
        ):
            return None
        raise RuntimeError(
            f"Failed to get {MONITORING_RESOURCE}/{MONITORING_NAME}: {result.stderr}"
        )
    return json.loads(result.stdout)


def _configured_collector_endpoint(kubectl):
    monitoring_namespace = get_jsonpath(
        kubectl,
        "deployment",
        OPERATOR_DEPLOYMENT,
        "{.spec.template.spec.containers[*].env[?(@.name=='MONITORING_NAMESPACE')].value}",
        namespace=NAMESPACE,
    )
    monitoring_namespace = (
        monitoring_namespace.split()[0] if monitoring_namespace else NAMESPACE
    )
    services = json.loads(
        run(
            [kubectl, "get", "service", "-n", monitoring_namespace, "-o", "json"]
        ).stdout
    ).get("items", [])
    collector = next(
        (
            service
            for service in services
            if service.get("metadata", {}).get("name") == PLATFORM_COLLECTOR_SERVICE
            and any(
                port.get("port") == PLATFORM_COLLECTOR_PORT
                for port in service.get("spec", {}).get("ports", [])
            )
        ),
        None,
    )
    assert collector is not None, (
        f"No {PLATFORM_COLLECTOR_SERVICE} service exposing port "
        f"{PLATFORM_COLLECTOR_PORT} in {monitoring_namespace}"
    )
    return (
        f"https://{PLATFORM_COLLECTOR_SERVICE}.{monitoring_namespace}"
        f".svc.cluster.local:{PLATFORM_COLLECTOR_PORT}"
    )


def _current_preset_name(kubectl):
    version = get_jsonpath(
        kubectl,
        "configmap",
        "odh-kserve-config",
        "{.data.platformVersion}",
        namespace=NAMESPACE,
    )
    if not version:
        cr = get_cr(kubectl, check=False) or {}
        version = cr.get("metadata", {}).get("annotations", {}).get(
            "platform.opendatahub.io/version", ""
        )
    prefix = f"v{version.replace('.', '-')}-" if version else "v0-0-0-"
    return f"{prefix}{TRACING_PRESET_SUFFIX}"


def _assert_preset_state(kubectl, name, endpoint, sample_ratio=None):
    presets = _get_tracing_presets(kubectl)
    assert name in presets, f"tracing preset {name} was not found: {list(presets)}"
    tracing = _tracing_spec(presets[name])
    assert tracing.get("exporter") == TRACING_EXPORTER
    assert tracing.get("exporterEndpoint") == endpoint
    assert tracing.get("sampler") == TRACING_SAMPLER
    if sample_ratio is not None:
        assert tracing.get("samplerArg") == sample_ratio


@pytest.mark.tracing
class TestTracingPresetSynchronization:
    """Verify tracing changes through the deployed controller and API server."""

    def test_monitoring_updates_current_and_historical_presets(
        self, kubectl, apply_kserve_cr
    ):
        monitoring = _monitoring(kubectl)
        if monitoring is None:
            pytest.skip("Monitoring API is not installed in this cluster")

        current_name = _current_preset_name(kubectl)
        presets = _get_tracing_presets(kubectl)
        if current_name not in presets:
            pytest.skip(f"current tracing preset {current_name} is not installed")

        endpoint = _configured_collector_endpoint(kubectl)

        historical_name = (
            f"{HISTORICAL_PRESET_PREFIX}-{int(time.time())}-{TRACING_PRESET_SUFFIX}"
        )
        historical = copy.deepcopy(presets[current_name])
        historical["metadata"]["name"] = historical_name
        for field in (
            "resourceVersion",
            "uid",
            "managedFields",
            "creationTimestamp",
            "generation",
            "ownerReferences",
        ):
            historical["metadata"].pop(field, None)
        historical.pop("status", None)
        historical["spec"]["tracing"]["exporterEndpoint"] = UPSTREAM_ENDPOINT
        historical["spec"]["tracing"]["samplerArg"] = HISTORICAL_SAMPLE_RATIO

        original_spec = copy.deepcopy(monitoring.get("spec", {}))
        try:
            # The upgrade test run can leave the llmisvc webhook deployment
            # rolling just before this test applies a synthetic historical
            # LLMInferenceServiceConfig. Wait for the webhook-backed controller
            # deployment so the API server does not reject the apply with a
            # transient connection refused error.
            wait_for_deployment(kubectl, LLMISVC_DEPLOYMENT)
            run([kubectl, "apply", "-f", "-"], input_text=json.dumps(historical))
            run(
                [
                    kubectl,
                    "patch",
                    MONITORING_RESOURCE,
                    MONITORING_NAME,
                    "--type",
                    "merge",
                    "-p",
                    json.dumps(
                        {"spec": {"traces": {"sampleRatio": PLATFORM_SAMPLE_RATIO}}}
                    ),
                ]
            )
            wait_for(
                lambda: _assert_preset_state(
                    kubectl, current_name, endpoint, PLATFORM_SAMPLE_RATIO
                ),
                timeout=TIMEOUT_120S,
                interval=5,
            )
            wait_for(
                lambda: _assert_preset_state(
                    kubectl, historical_name, endpoint, HISTORICAL_SAMPLE_RATIO
                ),
                timeout=TIMEOUT_120S,
                interval=5,
            )

            run(
                [
                    kubectl,
                    "patch",
                    MONITORING_RESOURCE,
                    MONITORING_NAME,
                    "--type",
                    "merge",
                    "-p",
                    json.dumps({"spec": {"traces": None}}),
                ]
            )

            wait_for(
                lambda: _assert_preset_state(kubectl, current_name, UPSTREAM_ENDPOINT),
                timeout=TIMEOUT_120S,
                interval=5,
            )
            wait_for(
                lambda: _assert_preset_state(
                    kubectl, historical_name, UPSTREAM_ENDPOINT, HISTORICAL_SAMPLE_RATIO
                ),
                timeout=TIMEOUT_120S,
                interval=5,
            )
        finally:
            try:
                restore_spec = copy.deepcopy(original_spec)
                if "traces" not in restore_spec:
                    restore_spec["traces"] = None
                run(
                    [
                        kubectl,
                        "patch",
                        MONITORING_RESOURCE,
                        MONITORING_NAME,
                        "--type",
                        "merge",
                        "-p",
                        json.dumps({"spec": restore_spec}),
                    ]
                )
                expected_endpoint = (
                    endpoint
                    if original_spec.get("traces") is not None
                    else UPSTREAM_ENDPOINT
                )
                wait_for(
                    lambda: _assert_preset_state(
                        kubectl, current_name, expected_endpoint
                    ),
                    timeout=TIMEOUT_120S,
                    interval=5,
                )
            finally:
                # Always remove the historical preset, even if restoration times out.
                run(
                    [
                        kubectl,
                        "delete",
                        LLMISVC_CONFIG_RESOURCE,
                        historical_name,
                        "-n",
                        NAMESPACE,
                        "--ignore-not-found",
                    ],
                )
