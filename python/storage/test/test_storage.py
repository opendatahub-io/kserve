# Copyright 2021 The KServe Authors.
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

import io
import json
import os
import tempfile
import binascii
import unittest.mock as mock
import mimetypes
import socket
from pathlib import Path

import pytest
import requests

from kserve_storage import Storage
from kserve_storage.kserve_storage import (
    _pinned_http_get,
    _pinned_http_get_with_redirects,
    _resolve_http_storage_uri,
)

STORAGE_MODULE = "kserve_storage.kserve_storage"
HTTPS_URI_TARGZ = "https://foo.bar/model.tar.gz"
HTTPS_URI_TARGZ_WITH_QUERY = HTTPS_URI_TARGZ + "?foo=bar"


@pytest.fixture(autouse=True)
def mock_public_http_dns(monkeypatch):
    """Keep HTTP unit tests independent from the host's DNS availability."""
    monkeypatch.setattr(
        f"{STORAGE_MODULE}.socket.getaddrinfo",
        lambda *_args: [
            (socket.AF_INET, socket.SOCK_STREAM, 6, "", ("93.184.216.34", 443))
        ],
    )


@pytest.mark.parametrize(
    "uri",
    [
        "http://127.0.0.1/model",
        "http://169.254.169.254/latest/meta-data",
        "http://10.0.0.1/model",
        "http://100.64.0.1/model",
        "http://100.127.255.254/model",
        "http://0.1.2.3/model",
        "http://240.0.0.1/model",
        "http://255.255.255.255/model",
        "http://[::ffff:127.0.0.1]/model",
        "http://192.0.2.1/model",
        "http://198.18.0.1/model",
        "http://203.0.113.1/model",
        "http://192.88.99.1/model",
        "http://[2001::1]/model",
        "http://[64:ff9b::1]/model",
        "https://kubernetes.default.svc/api",
    ],
)
def test_http_storage_uri_rejects_internal_targets(uri):
    with pytest.raises(RuntimeError, match="blocked host or IP"):
        _resolve_http_storage_uri(uri)


def test_http_storage_uri_rejects_private_dns(monkeypatch):
    monkeypatch.setattr(
        "kserve_storage.kserve_storage.socket.getaddrinfo",
        lambda *_args: [(2, 1, 6, "", ("169.254.169.254", 443))],
    )
    with pytest.raises(RuntimeError, match="blocked host or IP"):
        _resolve_http_storage_uri("https://evil.example/model")


def test_http_storage_uri_fails_closed_when_dns_resolution_fails(monkeypatch):
    def fail_resolution(*_args):
        raise socket.gaierror(-3, "Temporary failure in name resolution")

    monkeypatch.setattr(f"{STORAGE_MODULE}.socket.getaddrinfo", fail_resolution)
    with pytest.raises(RuntimeError, match="Unable to safely resolve"):
        _resolve_http_storage_uri("https://unresolved.example/model")


def test_http_storage_uri_rejects_redirect_to_internal_target(monkeypatch, tmp_path):
    monkeypatch.setattr(
        f"{STORAGE_MODULE}.socket.getaddrinfo",
        lambda *_args: [(2, 1, 6, "", ("93.184.216.34", 443))],
    )
    response = mock.MagicMock()
    response.status_code = 302
    response.headers = {"Location": "http://169.254.169.254/latest/meta-data"}
    monkeypatch.setattr(
        f"{STORAGE_MODULE}.requests.Session.get", mock.Mock(return_value=response)
    )

    with pytest.raises(RuntimeError, match="blocked host or IP"):
        Storage._download_from_uri("https://example.com/model", str(tmp_path))
    response.close.assert_called_once()


def test_http_storage_uri_strips_sensitive_headers_on_cross_origin_redirect(
    monkeypatch, tmp_path
):
    redirect = mock.MagicMock()
    redirect.status_code = 302
    redirect.headers = {"Location": "https://other.example/model"}
    success = MockHttpResponse(
        status_code=200,
        raw=b"model",
        content_type="application/octet-stream",
    )
    request = mock.Mock(side_effect=[redirect, success])
    monkeypatch.setattr(f"{STORAGE_MODULE}.requests.Session.get", request)
    headers = {
        "Authorization": "Bearer secret",
        "Cookie": "session=secret",
        "Proxy-Authorization": "Basic secret",
        "X-Model-Header": "preserved",
    }

    with mock.patch.dict(os.environ, {"example.com-headers": json.dumps(headers)}):
        Storage._download_from_uri("https://example.com/model", str(tmp_path))

    redirected_headers = request.call_args_list[1].kwargs["headers"]
    assert redirected_headers == {"X-Model-Header": "preserved"}
    redirect.close.assert_called_once()


@pytest.mark.parametrize("status_code", [300, 301, 302, 303, 307, 308])
def test_http_storage_uri_rejects_redirect_without_location(monkeypatch, status_code):
    response = mock.MagicMock(status_code=status_code, headers={})
    monkeypatch.setattr(
        f"{STORAGE_MODULE}._pinned_http_get", mock.Mock(return_value=response)
    )

    with pytest.raises(RuntimeError, match="missing a Location header"):
        _pinned_http_get_with_redirects("https://example.com/model")
    response.close.assert_called_once()


def test_http_storage_uri_rejects_use_proxy_response(monkeypatch):
    response = mock.MagicMock(status_code=305, headers={"Location": "http://proxy"})
    monkeypatch.setattr(
        f"{STORAGE_MODULE}._pinned_http_get", mock.Mock(return_value=response)
    )

    with pytest.raises(RuntimeError, match="305 Use Proxy"):
        _pinned_http_get_with_redirects("https://example.com/model")
    response.close.assert_called_once()


def test_http_storage_uri_pins_validated_ip_against_dns_rebinding(monkeypatch):
    lookups = 0

    def changing_dns(*_args):
        nonlocal lookups
        lookups += 1
        address = "93.184.216.34" if lookups == 1 else "10.0.0.1"
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (address, 443))]

    captured = {}

    def fake_adapter_send(adapter, request, *args, **kwargs):
        captured["url"] = request.url
        captured["host"] = request.headers["Host"]
        _, pool_kwargs = adapter.build_connection_pool_key_attributes(request, True)
        captured["server_hostname"] = pool_kwargs["server_hostname"]
        captured["assert_hostname"] = pool_kwargs["assert_hostname"]
        return MockHttpResponse(
            status_code=200,
            raw=b"model",
            content_type="application/octet-stream",
        )

    def fake_session_get(session, uri, **kwargs):
        request = requests.Request("GET", uri, headers=kwargs.get("headers")).prepare()
        return session.adapters["https://"].send(request)

    monkeypatch.setattr(f"{STORAGE_MODULE}.socket.getaddrinfo", changing_dns)
    monkeypatch.setattr(requests.adapters.HTTPAdapter, "send", fake_adapter_send)
    monkeypatch.setattr(requests.Session, "get", fake_session_get)

    _pinned_http_get("https://rebind.example/model", stream=True, timeout=30)

    assert lookups == 1
    assert captured == {
        "url": "https://93.184.216.34/model",
        "host": "rebind.example",
        "server_hostname": "rebind.example",
        "assert_hostname": "rebind.example",
    }


# *.tar.gz contains a single empty file model.pth
FILE_TAR_GZ_RAW = binascii.unhexlify(
    "1f8b0800bac550600003cbcd4f49cdd12b28c960a01d3030303033315100d1e666a660dac008c28"
    "701054313a090a189919981998281a1b1b1a1118382010ddd0407a5c525894540a754656466e464e"
    "2560754969686c71ca83fe0f4281805a360140c7200009f7e1bb400060000"
)
# *.zip contains a single empty file model.pth
FILE_ZIP_RAW = binascii.unhexlify(
    "504b030414000800080035b67052000000000000000000000000090020006d6f64656c2e70746855540"
    "d000786c5506086c5506086c5506075780b000104f501000004140000000300504b07080000000002000"
    "00000000000504b0102140314000800080035b6705200000000020000000000000009002000000000000"
    "0000000a481000000006d6f64656c2e70746855540d000786c5506086c5506086c5506075780b000104f"
    "50100000414000000504b0506000000000100010057000000590000000000"
)


def test_storage_local_path():
    abs_path = "file:///"
    relative_path = "file://."
    assert Storage.download(abs_path) == abs_path.replace("file://", "", 1)
    assert Storage.download(relative_path) == relative_path.replace("file://", "", 1)


def test_storage_local_path_exception():
    not_exist_path = "file:///some/random/path"
    with pytest.raises(Exception):
        Storage.download(not_exist_path)


def test_no_prefix_local_path():
    abs_path = "/"
    relative_path = "."
    assert Storage.download(abs_path) == abs_path
    assert Storage.download(relative_path) == relative_path


def test_local_path_with_out_dir_exist():
    abs_path = "file:///tmp"
    out_dir = "/tmp"
    assert Storage.download(abs_path, out_dir=out_dir) == out_dir


def test_local_path_with_out_dir_not_exist():
    abs_path = "file:///tmp"
    out_dir = "/tmp/test-abc"
    assert Storage.download(abs_path, out_dir=out_dir) == out_dir


class MockHttpResponse(object):
    def __init__(self, status_code=404, raw=b"", content_type=""):
        self.status_code = status_code
        self.raw = io.BytesIO(raw)
        self.headers = {"Content-Type": content_type}

    def __enter__(self):
        return self

    def __exit__(self, ex_type, ex_val, traceback):
        pass


@mock.patch(
    f"{STORAGE_MODULE}._pinned_http_get",
    return_value=MockHttpResponse(
        status_code=200, content_type="application/octet-stream"
    ),
)
def test_http_uri_path(_):
    http_uri = "http://foo.bar/model.joblib"
    http_with_query_uri = "http://foo.bar/model.joblib?foo=bar"
    out_dir = "."
    assert Storage.download(http_uri, out_dir=out_dir) == out_dir
    assert Storage.download(http_with_query_uri, out_dir=out_dir) == out_dir
    os.remove("./model.joblib")


@mock.patch(
    f"{STORAGE_MODULE}._pinned_http_get",
    return_value=MockHttpResponse(
        status_code=200, content_type="application/octet-stream"
    ),
)
def test_https_uri_path(_):
    https_uri = "https://foo.bar/model.joblib"
    https_with_query_uri = "https://foo.bar/model.joblib?foo=bar"
    out_dir = "."
    assert Storage.download(https_uri, out_dir=out_dir) == out_dir
    assert Storage.download(https_with_query_uri, out_dir=out_dir) == out_dir
    os.remove("./model.joblib")


http_uri_path_testparams = [
    (
        HTTPS_URI_TARGZ,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-tar"),
        None,
    ),
    (
        HTTPS_URI_TARGZ,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-gtar"),
        None,
    ),
    (
        HTTPS_URI_TARGZ,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-gzip"),
        None,
    ),
    (HTTPS_URI_TARGZ, MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/gzip"), None),
    (
        HTTPS_URI_TARGZ,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/zip"),
        RuntimeError,
    ),
    (
        HTTPS_URI_TARGZ_WITH_QUERY,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-tar"),
        None,
    ),
    (
        HTTPS_URI_TARGZ_WITH_QUERY,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-gtar"),
        None,
    ),
    (
        HTTPS_URI_TARGZ_WITH_QUERY,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/x-gzip"),
        None,
    ),
    (
        HTTPS_URI_TARGZ_WITH_QUERY,
        MockHttpResponse(200, FILE_TAR_GZ_RAW, "application/gzip"),
        None,
    ),
    (
        "https://foo.bar/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip"),
        None,
    ),
    (
        "https://foo.bar/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/x-zip-compressed"),
        None,
    ),
    (
        "https://foo.bar/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip-compressed"),
        None,
    ),
    (
        "https://foo.bar/model.zip?foo=bar",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip"),
        None,
    ),
    (
        "https://foo.bar/model.zip?foo=bar",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/x-zip-compressed"),
        None,
    ),
    (
        "https://foo.bar/model.zip?foo=bar",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip-compressed"),
        None,
    ),
    ("https://theabyss.net/model.joblib", MockHttpResponse(404), RuntimeError),
    (
        "https://some.site.com/test.model",
        MockHttpResponse(status_code=200, content_type="text/html"),
        RuntimeError,
    ),
    ("https://foo.bar/test/", MockHttpResponse(200), ValueError),
    (
        "https://foo.bar/download?path=/20210530/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip"),
        None,
    ),
    (
        "https://foo.bar/download?path=/20210530/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/x-zip" "-compressed"),
        None,
    ),
    (
        "https://foo.bar/download?path=/20210530/model.zip",
        MockHttpResponse(200, FILE_ZIP_RAW, "application/zip" "-compressed"),
        None,
    ),
]


@pytest.mark.parametrize("uri,response,expected_error", http_uri_path_testparams)
def test_http_uri_paths(uri, response, expected_error):
    if expected_error:

        def test(_):
            with pytest.raises(expected_error):
                Storage.download(uri)

    else:

        def test(_):
            with tempfile.TemporaryDirectory() as out_dir:
                assert Storage.download(uri, out_dir=out_dir) == out_dir
                assert os.path.exists(os.path.join(out_dir, "model.pth"))

    mock.patch(f"{STORAGE_MODULE}._pinned_http_get", return_value=response)(test)()


def test_storage_blob_exception():
    blob_path = "https://accountname.blob.core.windows.net/container/some/blob/"
    with pytest.raises(Exception):
        Storage.download(blob_path)


def test_unpack_tar_file():
    out_dir = "."
    tar_file = os.path.join(out_dir, "model.tgz")
    Path(tar_file).write_bytes(FILE_TAR_GZ_RAW)
    mimetype, _ = mimetypes.guess_type(tar_file)
    Storage._unpack_archive_file(tar_file, mimetype, out_dir)
    assert os.path.exists(os.path.join(out_dir, "model.pth"))
    os.remove(os.path.join(out_dir, "model.pth"))


def test_unpack_zip_file():
    out_dir = "."
    tar_file = os.path.join(out_dir, "model.zip")
    Path(tar_file).write_bytes(FILE_ZIP_RAW)
    mimetype, _ = mimetypes.guess_type(tar_file)
    Storage._unpack_archive_file(tar_file, mimetype, out_dir)
    assert os.path.exists(os.path.join(out_dir, "model.pth"))
    os.remove(os.path.join(out_dir, "model.pth"))


@mock.patch(STORAGE_MODULE + ".Storage._download_azure_blob")
def test_download_azure_blob_called_with_matching_uri(mock_download_azure_blob):
    azure_blob_uris = [
        "https://accountname.blob.core.windows.net/container/some/blob/",
        "https://accountname.z20.blob.storage.azure.net/container/some/blob/",
        "https://accountname.z2.blob.storage.azure.net/container/some/blob/",
    ]

    for uri in azure_blob_uris:
        Storage.download(uri, out_dir="dest_path")

    expected_calls = [mock.call(uri, "dest_path") for uri in azure_blob_uris]
    mock_download_azure_blob.assert_has_calls(expected_calls)


@mock.patch(STORAGE_MODULE + ".Storage._download_azure_file_share")
def test_download_azure_file_share_called_with_matching_uri(
    mock_download_azure_file_share,
):
    azure_file_uris = [
        "https://accountname.file.core.windows.net/container/some/blob",
        "https://accountname.z20.file.storage.azure.net/container/some/blob",
        "https://accountname.z2.file.storage.azure.net/container/some/blob",
    ]

    for uri in azure_file_uris:
        Storage.download(uri, out_dir="dest_path")

    expected_calls = [mock.call(uri, "dest_path") for uri in azure_file_uris]
    mock_download_azure_file_share.assert_has_calls(expected_calls)
