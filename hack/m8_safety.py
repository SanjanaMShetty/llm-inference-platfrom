"""Validated local evidence paths and explicitly permitted measurement endpoints."""
import ipaddress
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
    host = parsed.hostname.lower()
    try:
        local = ipaddress.ip_address(host).is_loopback
    except ValueError:
        local = host in {"localhost", "m8-llm-gateway", "demo-vllm", "m8-llm-gateway.m8.svc.cluster.local", "demo-vllm.m8.svc.cluster.local"}
    approved = {item.strip().lower() for item in os.environ.get("M8_ALLOWED_HOSTS", "").split(",") if item.strip()}
    if not local and host not in approved:
        raise ValueError("Endpoint host is not allowed; approve a trusted measurement host through M8_ALLOWED_HOSTS")
    # Access port to reject malformed numeric ports before any request.
    port = parsed.port
    authority = "[" + host + "]" if ":" in host else host
    if port is not None:
        authority += ":" + str(port)
    return urllib.parse.urlunsplit((parsed.scheme, authority, "", "", ""))


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise urllib.error.HTTPError(req.full_url, code, "Measurement redirects are disabled", headers, fp)


def open_measurement(request, timeout):
    # These tools target the local tunnel or explicit origin. Ambient proxy
    # settings must not forward credentials to another host.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    return opener.open(request, timeout=timeout)
