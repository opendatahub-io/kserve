# Copyright 2025 The KServe Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import logging
import os
import ssl
from types import SimpleNamespace

import pytest
import websocket
from kserve import KServeClient
from kubernetes import client
from kubernetes.stream import stream as k8s_stream

from .fixtures import (
    generate_test_id,
    inject_k8s_proxy,
)
from .logging import log_execution
from .diagnostic import collect_diagnostics
from ..common.utils import KSERVE_NAMESPACE
from .test_llm_inference_service import (
    TestCase,
    completions_payload,
    create_llmisvc,
    create_response_assertion,
    delete_llmisvc,
    wait_for,
    wait_for_llm_isvc_ready,
    wait_for_model_response,
)

logger = logging.getLogger(__name__)

GO_TLS_CIPHER_SUITES = (
    "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
    "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
    "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
    "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
)

GO_TO_OPENSSL_CIPHER_SUITE = {
    "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA": "ECDHE-ECDSA-AES128-SHA",
    "TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA": "ECDHE-ECDSA-AES256-SHA",
    "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA": "ECDHE-RSA-AES128-SHA",
    "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA": "ECDHE-RSA-AES256-SHA",
    "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256": "ECDHE-ECDSA-AES128-GCM-SHA256",
    "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384": "ECDHE-ECDSA-AES256-GCM-SHA384",
    "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256": "ECDHE-RSA-AES128-GCM-SHA256",
    "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384": "ECDHE-RSA-AES256-GCM-SHA384",
    "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256": "ECDHE-RSA-CHACHA20-POLY1305",
    "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256": "ECDHE-ECDSA-CHACHA20-POLY1305",
}
OPENSSL_TLS_CIPHER_SUITES = {
    GO_TO_OPENSSL_CIPHER_SUITE[cipher] for cipher in GO_TLS_CIPHER_SUITES
}


def _convert_cipher_suites(cipher_suites: str) -> list[str]:
    """Convert the configured Go/IANA cipher names to vLLM/OpenSSL names."""
    if not cipher_suites.strip():
        return []
    return [
        GO_TO_OPENSSL_CIPHER_SUITE[cipher.strip()]
        for cipher in cipher_suites.split(",")
    ]


@pytest.mark.llminferenceservice
def test_converted_cipher_suite_names_are_accepted_by_python_ssl():
    """The OpenSSL names rendered for vLLM must configure Python SSL."""
    converted = _convert_cipher_suites(",".join(GO_TLS_CIPHER_SUITES))
    assert set(converted) == OPENSSL_TLS_CIPHER_SUITES

    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.set_ciphers(":".join(converted))

    configured_ciphers = {
        cipher["name"]
        for cipher in context.get_ciphers()
        if cipher["protocol"] != "TLSv1.3"
    }
    assert configured_ciphers == OPENSSL_TLS_CIPHER_SUITES


def _get_tls_config() -> tuple[bool, str, str]:
    """Read the LLMInferenceService TLS settings from inferenceservice-config."""
    inject_k8s_proxy()
    core_v1 = client.CoreV1Api()
    cm = core_v1.read_namespaced_config_map("inferenceservice-config", KSERVE_NAMESPACE)
    ingress = json.loads(cm.data.get("ingress", "{}"))
    return (
        ingress.get("enableLLMInferenceServiceTLS", False),
        ingress.get("llmInferenceServiceTLSMinVersion", ""),
        ingress.get("llmInferenceServiceTLSCipherSuites", ""),
    )


def _list_destination_rules(namespace, label_selector):
    """List Istio DestinationRules matching a label selector."""
    custom_api = client.CustomObjectsApi()
    try:
        result = custom_api.list_namespaced_custom_object(
            group="networking.istio.io",
            version="v1",
            namespace=namespace,
            plural="destinationrules",
            label_selector=label_selector,
        )
        return result.get("items", [])
    except client.rest.ApiException as e:
        if e.status == 404:
            return []
        raise


def _get_secret(namespace, name):
    """Get a Kubernetes secret, returning None if not found."""
    core_v1 = client.CoreV1Api()
    try:
        return core_v1.read_namespaced_secret(name, namespace)
    except client.rest.ApiException as e:
        if e.status == 404:
            return None
        raise


def _get_service(namespace, name):
    """Get a Kubernetes service, returning None if not found."""
    core_v1 = client.CoreV1Api()
    try:
        return core_v1.read_namespaced_service(name, namespace)
    except client.rest.ApiException as e:
        if e.status == 404:
            return None
        raise


def _get_container_tls_state(namespace, service_name):
    """Return configured Go commands and the running vLLM command."""
    core_v1 = client.CoreV1Api()
    pods = core_v1.list_namespaced_pod(
        namespace,
        label_selector=(
            f"app.kubernetes.io/part-of=llminferenceservice,"
            f"app.kubernetes.io/name={service_name}"
        ),
    )

    commands = {"epp": [], "sidecar": [], "vllm": []}
    for pod in pods.items:
        containers = [
            *(pod.spec.init_containers or []),
            *(pod.spec.containers or []),
        ]
        for container in containers:
            command = [*(container.command or []), *(container.args or [])]
            if "/app/epp" in command:
                commands["epp"].append(command)
            elif "/app/pd-sidecar" in command:
                commands["sidecar"].append(command)
            elif any("vllm serve" in arg for arg in command):
                try:
                    runtime_state = k8s_stream(
                        core_v1.connect_get_namespaced_pod_exec,
                        pod.metadata.name,
                        namespace,
                        container=container.name,
                        command=[
                            "/bin/bash",
                            "-c",
                            "tr '\\0' '\\n' < /proc/1/cmdline",
                        ],
                        stderr=True,
                        stdin=False,
                        stdout=True,
                        tty=False,
                    )
                except (
                    client.rest.ApiException,
                    websocket.WebSocketException,
                ) as error:
                    raise AssertionError(
                        f"Failed to exec into vLLM container {container.name} "
                        f"in pod {pod.metadata.name}: {error}"
                    ) from error
                commands["vllm"].append(runtime_state.splitlines())
    return commands


@pytest.mark.llminferenceservice
@pytest.mark.parametrize("exec_error", ["kubernetes", "websocket"])
def test_get_container_tls_state_wraps_exec_failure(monkeypatch, exec_error):
    container = SimpleNamespace(
        name="workload",
        command=["vllm serve model"],
        args=[],
    )
    pod = SimpleNamespace(
        metadata=SimpleNamespace(name="workload-pod"),
        spec=SimpleNamespace(init_containers=None, containers=[container]),
    )
    core_v1 = SimpleNamespace(
        list_namespaced_pod=lambda *args, **kwargs: SimpleNamespace(items=[pod]),
        connect_get_namespaced_pod_exec=lambda *args, **kwargs: None,
    )
    monkeypatch.setattr(client, "CoreV1Api", lambda: core_v1)
    if exec_error == "kubernetes":
        failure = client.rest.ApiException(status=500, reason="exec failed")
    else:
        failure = websocket.WebSocketException("exec failed")

    def fail_exec(*args, **kwargs):
        raise failure

    monkeypatch.setitem(globals(), "k8s_stream", fail_exec)

    with pytest.raises(AssertionError, match="Failed to exec") as error:
        _get_container_tls_state("namespace", "service")

    assert error.value.__cause__ is failure


@pytest.mark.llminferenceservice
@pytest.mark.asyncio(loop_scope="session")
@pytest.mark.parametrize(
    "test_case",
    [
        pytest.param(
            TestCase(
                base_refs=[
                    "router-managed",
                    "workload-pd-cpu",
                    "model-fb-opt-125m",
                ],
                prompt="KServe is a",
                payload_formatter=completions_payload,
                response_assertion=create_response_assertion(with_field="choices"),
                service_name="tls-verification-test",
            ),
            marks=[pytest.mark.cluster_cpu, pytest.mark.cluster_single_node],
        ),
    ],
    indirect=["test_case"],
    ids=generate_test_id,
)
@log_execution
def test_llm_tls_resources(test_case: TestCase):
    """Verify that TLS-related resources (DestinationRules, cert secrets, service port)
    are correctly present or absent based on the enableLLMInferenceServiceTLS flag."""
    inject_k8s_proxy()

    tls_enabled, _, _ = _get_tls_config()

    kserve_client = KServeClient(
        config_file=os.environ.get("KUBECONFIG", "~/.kube/config"),
        client_configuration=client.Configuration(),
    )

    service_name = test_case.llm_service.metadata.name

    try:
        create_llmisvc(kserve_client, test_case.llm_service)
        wait_for_llm_isvc_ready(
            kserve_client, test_case.llm_service, test_case.wait_timeout
        )
        wait_for_model_response(kserve_client, test_case, test_case.wait_timeout)

        tls_enabled, tls_min_version, tls_cipher_suites = _get_tls_config()
        logger.info(
            "LLMInferenceService TLS config: enabled=%s, min_version=%s, cipher_suites=%s",
            tls_enabled,
            tls_min_version,
            tls_cipher_suites,
        )

        wait_for(
            lambda: _verify_tls_arguments(
                service_name,
                test_case.namespace,
                tls_enabled,
                tls_min_version,
                tls_cipher_suites,
            ),
            timeout=test_case.wait_timeout,
            interval=2.0,
        )
        _verify_tls_resources(service_name, test_case.namespace, tls_enabled)

    except Exception as e:
        logger.error(f"Failed TLS verification for {service_name}: {e}")
        collect_diagnostics(
            service_name,
            test_case.llm_service.metadata.namespace,
            kserve_client=kserve_client,
            log=logger.info,
        )
        raise
    finally:
        try:
            if os.getenv("SKIP_RESOURCE_DELETION", "False").lower() in (
                "false",
                "0",
                "f",
            ):
                delete_llmisvc(kserve_client, test_case.llm_service)
        except Exception as e:
            logger.warning(f"Warning: Failed to cleanup service {service_name}: {e}")


def _assert_scheduler_connection_pool(dr):
    """Assert the scheduler DestinationRule bounds a silent EPP endpoint.

    connectTimeout alone does not help once a connection is established. TCP
    keepalive closes a dead node or blackholed route on every supported control
    plane; HTTP/2 keepalive additionally catches a frozen process, but control
    planes that predate the field prune it, so it is only checked when stored.
    """
    pool = dr.get("spec", {}).get("trafficPolicy", {}).get("connectionPool", {})
    tcp = pool.get("tcp", {})
    assert tcp.get("connectTimeout") == "1s", (
        f"Expected connectionPool.tcp.connectTimeout='1s' on "
        f"{dr['metadata']['name']}, got connectionPool={pool}"
    )
    tcp_keepalive = tcp.get("tcpKeepalive", {})
    assert (
        tcp_keepalive.get("probes") == 3
        and tcp_keepalive.get("time") == "10s"
        and tcp_keepalive.get("interval") == "5s"
    ), (
        f"Expected tcpKeepalive probes=3 time='10s' interval='5s' on "
        f"{dr['metadata']['name']}, got connectionPool={pool}"
    )

    # istio 1.28 and earlier prune http2KeepAlive; those clusters rely on the
    # TCP keepalive above for node loss and keep the #2215 outlier detection.
    http2_keepalive = pool.get("http", {}).get("http2KeepAlive")
    if http2_keepalive is not None:
        assert (
            http2_keepalive.get("interval") == "10s"
            and http2_keepalive.get("timeout") == "5s"
        ), (
            f"Expected http2KeepAlive interval='10s' timeout='5s' on "
            f"{dr['metadata']['name']}, got connectionPool={pool}"
        )


def _verify_tls_resources(service_name, namespace, tls_enabled):
    """Assert TLS resource state matches the enableLLMInferenceServiceTLS flag."""
    label_selector = (
        f"app.kubernetes.io/part-of=llminferenceservice,"
        f"app.kubernetes.io/name={service_name},"
        f"llm-d.ai/managed=true"
    )

    dest_rules = _list_destination_rules(namespace, label_selector)
    cert_secret = _get_secret(namespace, f"{service_name}-kserve-self-signed-certs")
    workload_svc = _get_service(namespace, f"{service_name}-kserve-workload-svc")

    if tls_enabled:
        assert len(dest_rules) > 0, (
            f"Expected DestinationRules to exist when TLS is enabled, but found none "
            f"(label_selector={label_selector})"
        )
        for dr in dest_rules:
            tls_settings = dr.get("spec", {}).get("trafficPolicy", {}).get("tls", {})
            assert tls_settings.get("mode") == "SIMPLE", (
                f"DestinationRule {dr['metadata']['name']} should use SIMPLE TLS mode, "
                f"got: {tls_settings}"
            )

        scheduler_rule = f"{service_name}-kserve-scheduler"
        scheduler_dr = next(
            (dr for dr in dest_rules if dr["metadata"]["name"] == scheduler_rule), None
        )
        assert scheduler_dr is not None, (
            f"Expected the scheduler DestinationRule {scheduler_rule} among {dest_rules}"
        )
        _assert_scheduler_connection_pool(scheduler_dr)

        assert cert_secret is not None, (
            "Expected self-signed cert secret to exist when TLS is enabled"
        )
        assert "tls.crt" in cert_secret.data, "Cert secret missing tls.crt"
        assert "tls.key" in cert_secret.data, "Cert secret missing tls.key"

        assert workload_svc is not None, "Workload service should exist"
        port = workload_svc.spec.ports[0]
        assert port.name == "https", (
            f"Workload service port name should be 'https' when TLS enabled, got '{port.name}'"
        )
        assert port.app_protocol == "https", (
            f"Workload service appProtocol should be 'https' when TLS enabled, got '{port.app_protocol}'"
        )
    else:
        # The scheduler DestinationRule carries outlier detection for the ext_proc
        # cluster, unrelated to TLS origination, so on an Istio gateway it is kept
        # even when TLS is disabled — with its TLS settings omitted. On a non-Istio
        # gateway the controller deletes it too. Workload and shadow DestinationRules
        # exist only for TLS origination and are always removed.
        scheduler_rule = f"{service_name}-kserve-scheduler"
        dr_names = [dr["metadata"]["name"] for dr in dest_rules]
        assert set(dr_names) <= {scheduler_rule}, (
            f"Unexpected DestinationRules when TLS is disabled (only the scheduler "
            f"rule may remain): {dr_names}"
        )
        for dr in dest_rules:
            traffic_policy = dr.get("spec", {}).get("trafficPolicy", {})
            assert traffic_policy.get("outlierDetection"), (
                f"Expected outlier detection on {dr['metadata']['name']} when TLS is "
                f"disabled, got trafficPolicy={traffic_policy}"
            )
            assert "tls" not in traffic_policy, (
                f"Expected no TLS settings on {dr['metadata']['name']} when TLS is "
                f"disabled, got trafficPolicy={traffic_policy}"
            )
            _assert_scheduler_connection_pool(dr)

        # Cert secret may or may not exist (Option 2: kept from previous TLS=on state).
        # We only verify it is NOT actively reconciled by checking DestinationRules and ports.

        assert workload_svc is not None, "Workload service should exist"
        port = workload_svc.spec.ports[0]
        assert port.name == "http", (
            f"Workload service port name should be 'http' when TLS disabled, got '{port.name}'"
        )
        assert port.app_protocol == "http", (
            f"Workload service appProtocol should be 'http' when TLS disabled, got '{port.app_protocol}'"
        )

    logger.info(
        f"TLS resource verification passed (tls_enabled={tls_enabled}, "
        f"dest_rules={len(dest_rules)}, "
        f"cert_secret={'present' if cert_secret else 'absent'}, "
        f"svc_port={workload_svc.spec.ports[0].name if workload_svc else 'N/A'})"
    )


def _verify_tls_arguments(
    service_name, namespace, tls_enabled, tls_min_version, tls_cipher_suites
):
    """Assert that the TLS profile reaches Go components and the running vLLM."""
    commands = _get_container_tls_state(namespace, service_name)
    assert commands["epp"], "Expected to find the EPP container command"
    assert commands["sidecar"], "Expected to find the routing sidecar command"
    assert commands["vllm"], "Expected to find the vLLM workload command"

    expected_args = {
        "--tls-min-version": tls_min_version,
        "--tls-cipher-suites": tls_cipher_suites,
    }
    for component in ("epp", "sidecar"):
        for command in commands[component]:
            for flag, value in expected_args.items():
                matching_args = [arg for arg in command if arg.startswith(f"{flag}=")]
                if value:
                    assert f"{flag}={value}" in matching_args, (
                        f"Expected {component} command to receive {flag}={value}, "
                        f"got: {matching_args}"
                    )
                else:
                    assert not matching_args, (
                        f"Expected {component} command to omit {flag}, "
                        f"got: {matching_args}"
                    )

    expected_vllm_ciphers = ":".join(_convert_cipher_suites(tls_cipher_suites))
    for command in commands["vllm"]:
        matching_args = [
            command[index + 1]
            for index, arg in enumerate(command[:-1])
            if arg == "--ssl-ciphers"
        ]
        matching_args.extend(
            arg.removeprefix("--ssl-ciphers=")
            for arg in command
            if arg.startswith("--ssl-ciphers=")
        )
        if tls_enabled and expected_vllm_ciphers:
            assert matching_args == [expected_vllm_ciphers], (
                "Expected the running vLLM process to receive only the configured "
                f"cipher suites {expected_vllm_ciphers}, got: {matching_args} "
                f"from {command}"
            )
        else:
            assert not matching_args, (
                f"Expected the running vLLM process to omit --ssl-ciphers, got: {command}"
            )

    logger.info("TLS argument verification passed for components: %s", sorted(commands))


@pytest.mark.llminferenceservice
@pytest.mark.parametrize("component", ("epp", "sidecar"))
def test_verify_tls_arguments_rejects_mixed_replica_flags(monkeypatch, component):
    tls_cipher_suites = "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256"
    expected_cipher = "ECDHE-RSA-AES128-GCM-SHA256"
    good_command = [
        "--tls-min-version=VersionTLS12",
        f"--tls-cipher-suites={tls_cipher_suites}",
    ]
    bad_command = [
        "--tls-min-version=VersionTLS10",
        f"--tls-cipher-suites={tls_cipher_suites}",
    ]
    commands = {
        "epp": [good_command],
        "sidecar": [good_command],
        "vllm": [["--ssl-ciphers", expected_cipher]],
    }
    commands[component].append(bad_command)
    monkeypatch.setitem(
        globals(),
        "_get_container_tls_state",
        lambda *_args, **_kwargs: commands,
    )

    with pytest.raises(
        AssertionError,
        match=rf"Expected {component} command to receive --tls-min-version=VersionTLS12",
    ):
        _verify_tls_arguments(
            "service",
            "namespace",
            True,
            "VersionTLS12",
            tls_cipher_suites,
        )
