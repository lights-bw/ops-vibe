"""Tests for relay.py (Alertmanager -> Hermes webhook relay)."""

import contextlib
import functools
import hashlib
import hmac
import io
import json
import pathlib
import socket
import threading
import time
import unittest
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

import relay

FIXTURES = pathlib.Path(__file__).parent / "fixtures"
SAMPLE_BODY = (FIXTURES / "alertmanager-sample.json").read_bytes()
SECRET = "test-secret"


class TestSignature(unittest.TestCase):
    def test_matches_fixture(self):
        expected = (FIXTURES / "relay.sig").read_text().strip()
        self.assertEqual(
            relay.compute_signature(SECRET, "1700000000", SAMPLE_BODY), expected)

    def test_is_64_char_hex(self):
        sig = relay.compute_signature("s", "1", b"")
        self.assertEqual(len(sig), 64)
        self.assertTrue(all(c in "0123456789abcdef" for c in sig))


class TestConfig(unittest.TestCase):
    def test_missing_secret_exits_4(self):
        with contextlib.redirect_stderr(io.StringIO()) as err:
            code = relay.main({})
        self.assertEqual(code, 4)
        line = json.loads(err.getvalue().splitlines()[0])
        self.assertEqual(line["level"], "error")
        self.assertTrue(line["msg"])

    def test_bad_port_exits_4(self):
        env = {"HERMES_WEBHOOK_SECRET": "x", "RELAY_PORT": "abc"}
        with contextlib.redirect_stderr(io.StringIO()):
            code = relay.main(env)
        self.assertEqual(code, 4)

    def test_empty_url_exits_4(self):
        env = {"HERMES_WEBHOOK_SECRET": "x", "HERMES_WEBHOOK_URL": ""}
        with contextlib.redirect_stderr(io.StringIO()):
            code = relay.main(env)
        self.assertEqual(code, 4)

    def test_port_in_use_exits_2(self):
        with socket.socket() as s:
            s.bind(("0.0.0.0", 0))
            port = s.getsockname()[1]
            env = {"HERMES_WEBHOOK_SECRET": "x", "RELAY_PORT": str(port)}
            with contextlib.redirect_stderr(io.StringIO()):
                code = relay.main(env)
        self.assertEqual(code, 2)


class MockUpstream(BaseHTTPRequestHandler):
    """Minimal Hermes stand-in: captures the POST, answers 204 by default."""

    captured = {}

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n)
        type(self).captured["body"] = body
        type(self).captured["headers"] = self.headers
        payload = b'{"ok":true}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *args):  # silence default access log
        pass


def serve_in_thread(handler):
    srv = HTTPServer(("127.0.0.1", 0), handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def post(url, body=None):
    req = urllib.request.Request(url, data=body, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def expected_sig(ts, body):
    return hmac.new(SECRET.encode(), ts.encode() + b"." + body,
                    hashlib.sha256).hexdigest()


class TestEndToEnd(unittest.TestCase):
    def test_passthrough_and_headers(self):
        upstream = serve_in_thread(MockUpstream)
        relay_srv = serve_in_thread(functools.partial(
            relay.RelayHandler, secret=SECRET,
            hermes_url="http://127.0.0.1:%d/webhooks/alertmanager"
            % upstream.server_address[1]))
        try:
            MockUpstream.captured.clear()
            with contextlib.redirect_stderr(io.StringIO()):
                status, resp = post(
                    "http://127.0.0.1:%d/alerts" % relay_srv.server_address[1],
                    body=SAMPLE_BODY)
            self.assertEqual(status, 200)
            self.assertEqual(resp, b'{"ok":true}')
            cap = MockUpstream.captured
            self.assertEqual(cap["body"], SAMPLE_BODY)
            headers = cap["headers"]
            self.assertEqual(headers.get("Content-Type"), "application/json")
            ts = headers.get("X-Webhook-Timestamp")
            self.assertTrue(ts and abs(int(ts) - int(time.time())) <= 5)
            self.assertEqual(headers.get("X-Webhook-Signature-V2"),
                             expected_sig(ts, SAMPLE_BODY))
        finally:
            relay_srv.shutdown()
            upstream.shutdown()
            relay_srv.server_close()
            upstream.server_close()

    def test_empty_body_is_signed_and_forwarded(self):
        upstream = serve_in_thread(MockUpstream)
        relay_srv = serve_in_thread(functools.partial(
            relay.RelayHandler, secret=SECRET,
            hermes_url="http://127.0.0.1:%d/webhooks/alertmanager"
            % upstream.server_address[1]))
        try:
            MockUpstream.captured.clear()
            with contextlib.redirect_stderr(io.StringIO()):
                status, _ = post(
                    "http://127.0.0.1:%d/alerts" % relay_srv.server_address[1])
            self.assertEqual(status, 200)
            cap = MockUpstream.captured
            self.assertEqual(cap["body"], b"")
            ts = cap["headers"].get("X-Webhook-Timestamp")
            self.assertEqual(cap["headers"].get("X-Webhook-Signature-V2"),
                             expected_sig(ts, b""))
        finally:
            relay_srv.shutdown()
            upstream.shutdown()
            relay_srv.server_close()
            upstream.server_close()

    def test_upstream_down_returns_502_and_json_log(self):
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            dead_port = s.getsockname()[1]
        relay_srv = serve_in_thread(functools.partial(
            relay.RelayHandler, secret=SECRET,
            hermes_url="http://127.0.0.1:%d/webhooks/alertmanager" % dead_port))
        try:
            with contextlib.redirect_stderr(io.StringIO()) as err:
                status, resp = post(
                    "http://127.0.0.1:%d/alerts" % relay_srv.server_address[1],
                    body=b"{}")
            self.assertEqual(status, 502)
            self.assertTrue(json.loads(resp)["error"])
            line = json.loads(err.getvalue().splitlines()[0])
            self.assertEqual(line["level"], "error")
            self.assertEqual(line["hermes_status"], 502)
            self.assertTrue(line["error"])
        finally:
            relay_srv.shutdown()
            relay_srv.server_close()


if __name__ == "__main__":
    unittest.main()
