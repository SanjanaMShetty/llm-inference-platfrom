"""Regression checks for M8 evidence inputs and the HTTP measurement boundary."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

from m8_safety import endpoint_url, evidence_path, open_measurement, measurement_request


class MeasurementHandler(BaseHTTPRequestHandler):
    redirected_calls = 0

    def log_message(self, *_args):
        pass

    def do_GET(self):
        type(self).redirected_calls += 1
        self.send_response(200)
        self.end_headers()

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if body["messages"][0]["content"] == "redirect":
            self.send_response(302)
            self.send_header("Location", "/redirect-target")
            self.end_headers()
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(b'data: {"choices":[{"delta":{"content":"hello"}}]}\n\n')
        self.wfile.write(b'data: {"choices":[],"usage":{"completion_tokens":1}}\n\n')
        self.wfile.write(b'data: [DONE]\n\n')


class EvidenceSecurityTests(unittest.TestCase):
    def test_path_cannot_escape_via_traversal_or_symlink(self):
        for path in ("/etc/passwd", "/tmp/../etc/passwd"):
            with self.subTest(path=path), self.assertRaises(ValueError):
                evidence_path(path)
        with tempfile.TemporaryDirectory() as folder:
            alias = Path(folder) / "escape"
            alias.symlink_to("/etc", target_is_directory=True)
            with self.assertRaises(ValueError):
                evidence_path(alias / "passwd")
            safe = Path(folder) / "requests.csv"
            self.assertEqual(evidence_path(safe), safe)

    def test_destination_requires_explicit_permission(self):
        with patch.dict(os.environ, {"M8_ALLOWED_HOSTS": ""}):
            for url in ("file:///etc/passwd", "http://169.254.169.254", "http://example.com",
                        "http://localhost@evil.invalid", "http://localhost/?token=x"):
                with self.subTest(url=url), self.assertRaises(ValueError):
                    endpoint_url(url)
            self.assertEqual(endpoint_url("http://127.0.0.1:8000/"), "http://127.0.0.1:8000")
            self.assertEqual(endpoint_url("http://m8-llm-gateway:8080"), "http://m8-llm-gateway:8080")
        with patch.dict(os.environ, {"M8_ALLOWED_HOSTS": "model.example"}):
            self.assertEqual(endpoint_url("https://model.example"), "https://model.example")

    def test_rejected_destination_never_sends_request(self):
        with patch.dict(os.environ, {"M8_ALLOWED_HOSTS": ""}), patch("m8_safety.open_measurement") as sender:
            for origin in ("http://169.254.169.254", "file:///etc/passwd", "http://localhost@evil.invalid"):
                with self.subTest(origin=origin), self.assertRaises(ValueError):
                    measurement_request(origin, "chat", 1, payload={})
            sender.assert_not_called()

    def test_metrics_request_uses_fixed_path_and_encoded_query(self):
        with patch("m8_safety.open_measurement") as sender:
            measurement_request("http://127.0.0.1:9090", "metrics", 3,
                                query={"query": "a&b", "start": 10, "end": 20})
            request, timeout = sender.call_args.args
            self.assertEqual(timeout, 3)
            self.assertEqual(request.full_url, "http://127.0.0.1:9090/api/v1/query_range?query=a%26b&start=10&end=20")
            self.assertIsNone(request.data)

    def test_stream_runs_in_each_mode_and_redirect_is_blocked(self):
        server = ThreadingHTTPServer(("127.0.0.1", 0), MeasurementHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            origin = f"http://127.0.0.1:{server.server_port}"
            with tempfile.TemporaryDirectory() as folder:
                for mode in ("smoke", "open", "closed"):
                    output = Path(folder) / (mode + ".csv")
                    run = subprocess.run([
                        sys.executable, str(Path(__file__).with_name("m8-benchmark.py")),
                        "--url", origin, "--model", "fixture", "--mode", mode,
                        "--duration", "1", "--warmup", "0", "--rate", "2", "--output", str(output),
                    ], capture_output=True, text=True, timeout=10)
                    self.assertEqual(run.returncode, 0, run.stderr)
                    if mode != "smoke":
                        self.assertIn("cohort_completion_tokens_per_second=", run.stdout)
                request = urllib.request.Request(origin, data=json.dumps({
                    "messages": [{"content": "redirect"}],
                }).encode())
                with self.assertRaises(urllib.error.HTTPError) as response:
                    open_measurement(request, 2)
                self.assertEqual(response.exception.code, 302)
                response.exception.close()
                self.assertEqual(MeasurementHandler.redirected_calls, 0)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()


if __name__ == "__main__":
    unittest.main()
