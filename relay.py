#!/usr/bin/env python3
"""Alertmanager -> Hermes webhook relay with HMAC signing.

Alertmanager webhook_configs cannot send custom headers; Hermes requires
X-Webhook-Signature-V2. This relay receives the raw POST, signs it,
forwards it to Hermes and passes the response back unchanged.

Config (env):
  HERMES_WEBHOOK_URL    Hermes webhook endpoint
                        (default http://127.0.0.1:8644/webhooks/alertmanager)
  RELAY_PORT            listen port (default 8645)
  HERMES_WEBHOOK_SECRET HMAC secret shared with Hermes (required)

Exit codes: 0 clean shutdown / 2 port in use / 4 bad config.
"""

import functools
import hashlib
import hmac
import json
import os
import signal
import sys
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

DEFAULT_HERMES_URL = "http://127.0.0.1:8644/webhooks/alertmanager"
DEFAULT_RELAY_PORT = 8645
FORWARD_TIMEOUT = 30  # seconds


def compute_signature(secret, ts, body):
    """Hermes V2 signature: hex(HMAC-SHA256(secret, "<ts>.<body>"))."""
    return hmac.new(secret.encode(), str(ts).encode() + b"." + body,
                    hashlib.sha256).hexdigest()


def log_startup(level, msg):
    print(json.dumps({"ts": int(time.time()), "level": level, "msg": msg}),
          file=sys.stderr, flush=True)


class RelayHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def __init__(self, *args, secret, hermes_url,
                 timeout=FORWARD_TIMEOUT, **kwargs):
        self.secret = secret
        self.hermes_url = hermes_url
        self.timeout = timeout
        super().__init__(*args, **kwargs)

    def _log_request(self, level, path, hermes_status, body_len, error=None):
        rec = {
            "ts": int(time.time()),
            "level": level,
            "path": path,
            "hermes_status": hermes_status,
            "body_len": body_len,
        }
        if error is not None:
            rec["error"] = error
        print(json.dumps(rec), file=sys.stderr, flush=True)

    def log_message(self, format, *args):
        """Silence the default access log; we emit JSON lines instead."""

    def _send(self, code, payload):
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        try:
            n = int(self.headers.get("Content-Length") or 0)
        except ValueError:
            n = 0
        body = self.rfile.read(n)
        ts = str(int(time.time()))
        sig = compute_signature(self.secret, ts, body)
        req = urllib.request.Request(
            self.hermes_url, data=body, method="POST",
            headers={
                "Content-Type": "application/json",
                "X-Webhook-Timestamp": ts,
                "X-Webhook-Signature-V2": sig,
            })
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as r:
                code, resp = r.status, r.read()
            self._log_request("info", self.path, code, len(body))
        except urllib.error.HTTPError as e:
            code, resp = e.code, e.read()
            self._log_request("info", self.path, code, len(body))
        except Exception as e:
            code, resp = 502, json.dumps({"error": str(e)}).encode()
            self._log_request("error", self.path, code, len(body), error=str(e))
        self._send(code, resp)


def _parse_config(env):
    secret = env.get("HERMES_WEBHOOK_SECRET", "").strip()
    hermes_url = env.get("HERMES_WEBHOOK_URL", DEFAULT_HERMES_URL).strip()
    port_raw = env.get("RELAY_PORT", str(DEFAULT_RELAY_PORT)).strip()
    errors = []
    if not secret:
        errors.append("HERMES_WEBHOOK_SECRET is empty")
    if not hermes_url:
        errors.append("HERMES_WEBHOOK_URL is empty")
    try:
        port = int(port_raw)
    except ValueError:
        port = 0
        errors.append("RELAY_PORT is not an integer: %r" % port_raw)
    else:
        if not 1 <= port <= 65535:
            errors.append("RELAY_PORT out of range: %r" % port_raw)
    return secret, hermes_url, port, errors


def main(env=None):
    env = os.environ if env is None else env
    secret, hermes_url, port, errors = _parse_config(env)
    for msg in errors:
        log_startup("error", msg)
    if errors:
        return 4

    handler = functools.partial(RelayHandler, secret=secret,
                                hermes_url=hermes_url)
    try:
        server = HTTPServer(("0.0.0.0", port), handler)
    except OSError as e:
        log_startup("error", "cannot bind 0.0.0.0:%d: %s" % (port, e))
        return 2

    def _stop(signum, frame):
        # shutdown() blocks, so run it in a side thread and let
        # serve_forever() observe the flag and return.
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    log_startup("info", "relay listening on 0.0.0.0:%d -> %s" % (port, hermes_url))
    try:
        server.serve_forever()
    finally:
        server.server_close()
    log_startup("info", "relay stopped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
