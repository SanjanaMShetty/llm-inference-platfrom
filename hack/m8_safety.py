"""Validated local evidence paths and explicitly permitted measurement endpoints."""
import json
import os
from pathlib import Path
import tempfile
import urllib.error
import urllib.parse
import urllib.request


REPO = Path(__file__).resolve().parent.parent
# The rollout client runs with its script supplied over stdin and writes /tmp.
DEFAULT_ROOTS = (REPO / "experiments" / "m8-cloud-gpu", REPO / "bin", Path(tempfile.gettempdir()))


def evidence_path(value):
    """Resolve traversal and symlinks before restricting access to evidence roots."""
    path = Path(value).expanduser().resolve()
    roots = tuple(root.resolve() for root in DEFAULT_ROOTS)
    if not any(path.is_relative_to(root) and path != root for root in roots):
        raise ValueError("Evidence files must be under experiments/m8-cloud-gpu, bin, or the temporary directory")
    return path


def evidence_directory(value):
    path = evidence_path(value)
    if not path.is_dir():
        raise ValueError("Evidence input directory does not exist")
    return path


def prompt_path(value):
    path = Path(value).expanduser().resolve()
    repository_file = (REPO / "go.mod").is_file() and path.is_relative_to(REPO)
    if not (repository_file or path.is_relative_to(Path(tempfile.gettempdir()).resolve())):
        raise ValueError("Prompt file must be in the repository or temporary directory")
    return path


def endpoint_url(value):
    """Only permit HTTP measurement origins on known local or approved hosts."""
    parsed = urllib.parse.urlsplit(value)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError("Measurement URL must have an HTTP or HTTPS origin")
    if parsed.username or parsed.password or parsed.query or parsed.fragment or parsed.path not in ("", "/"):
        raise ValueError("Measurement URL must be an origin without credentials, path, query, or fragment")
    requested_host = parsed.hostname.lower()
    allowed_hosts = {
        "localhost", "127.0.0.1", "::1", "m8-llm-gateway", "demo-vllm",
        "m8-llm-gateway.m8.svc.cluster.local", "demo-vllm.m8.svc.cluster.local",
    }
    allowed_hosts.update(item.strip().lower() for item in os.environ.get("M8_ALLOWED_HOSTS", "").split(",") if item.strip())
    # Use the trusted allowlist's value to construct the destination.
    host = next((allowed for allowed in allowed_hosts if requested_host == allowed), None)
    if host is None:
        raise ValueError("Endpoint host is not allowed; approve a trusted measurement host through M8_ALLOWED_HOSTS")
    port = parsed.port
    authority = "[" + host + "]" if ":" in host else host
    if port is not None:
        authority += ":" + str(port)
    scheme = "https" if parsed.scheme == "https" else "http"
    return urllib.parse.urlunsplit((scheme, authority, "", "", ""))


def measurement_request(origin, route, timeout, *, query=None, payload=None, headers=None):
    """Build and send a request only after validating its destination and route."""
    routes = {"chat": "/v1/chat/completions", "metrics": "/api/v1/query_range"}
    path = routes[route]
    url = endpoint_url(origin) + path
    if query is not None:
        url += "?" + urllib.parse.urlencode(query)
    data = None if payload is None else json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(url, data=data, headers=headers or {})
    return open_measurement(request, timeout)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise urllib.error.HTTPError(req.full_url, code, "Measurement redirects are disabled", headers, fp)


def open_measurement(request, timeout):
    # These tools target the local tunnel or explicit origin. Ambient proxy
    # settings must not forward credentials to another host.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    return opener.open(request, timeout=timeout)
