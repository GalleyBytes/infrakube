#!/usr/bin/env python3
"""Exercise the built TUI in a real PTY against a private, infrastructure-free API fixture."""

import argparse
import base64
import contextlib
import datetime
import fcntl
import http.server
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import select
import signal
import struct
import subprocess
import termios
import tempfile
import threading
import time
import unittest
from urllib.parse import parse_qs, urlsplit


BINARY = Path("bin/infractl").resolve()
DIGEST = "a" * 64
ANSI = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07]*(?:\x07|\x1b\\)")


class Fixture:
    def __init__(self, blocked=False, device_login=False):
        self.token = secrets.token_urlsafe(32)
        self.blocked = blocked
        self.release = threading.Event()
        self.requested = threading.Event()
        self.decisions = []
        self.disconnects = 0
        self.device_login = device_login
        self.authorization = threading.Event()
        self.revoked = False
        self.devices = {}
        self.failures = []
        self.identity_checks = 0
        self.source_reads = 0
        self.config = tempfile.TemporaryDirectory(prefix="infrakube-tui-config-")
        fixture = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_GET(self):
                if self.path == "/realm/.well-known/openid-configuration" and fixture.device_login:
                    self.respond({"issuer": fixture.url + "/realm", "device_authorization_endpoint": fixture.url + "/realm/device", "token_endpoint": fixture.url + "/realm/token"})
                    return
                if self.headers.get("Authorization") != "Bearer " + fixture.token or fixture.revoked:
                    self.send_error(401)
                    return
                url = urlsplit(self.path)
                query = parse_qs(url.query)
                offset = int(query.get("offset", ["0"])[0])
                if url.path == "/api/v1/me":
                    fixture.identity_checks += 1
                    fixture.requested.set()
                    if fixture.blocked:
                        fixture.release.wait(15)
                    body = {"subject": "reviewer", "username": "Release reviewer"}
                elif url.path == "/api/v1/modules":
                    body = [{"name": "session-cache", "release": "1.0", "description": "Approved example module", "engines": ["tofu"]}]
                elif url.path == "/api/v1/modules/session-cache":
                    body = {"name": "session-cache", "release": "1.0", "documentation": "Module documentation from the API", "files": [{"name": "main.tf", "content": 'resource "terraform_data" "cache" {}'}]}
                elif url.path == "/api/v1/stacks":
                    items = [self.stack(i) for i in range(55)]
                    for key in ("team", "environment"):
                        if key in query:
                            items = [item for item in items if item[key] == query[key][0]]
                    if "search" in query:
                        items = [item for item in items if query["search"][0].lower() in json.dumps(item).lower()]
                    body = {"items": items[offset:offset + 25], "total": len(items), "hasMore": len(items) > offset + 25}
                elif re.fullmatch(r"/api/v1/stacks/cache-\d+", url.path):
                    body = self.stack(int(url.path.rsplit("-", 1)[1]))
                    body["capabilities"] = {"operate": True}
                elif url.path.endswith("/source"):
                    fixture.source_reads += 1
                    body = {"ownership": "kubernetes", "summary": "Current desired configuration", "manifest": {"content": "apiVersion: platform.infrakube.io/v1alpha1\nkind: Stack"}}
                elif url.path.endswith("/runs"):
                    items = [self.run(i) for i in range(28)]
                    body = {"items": items[offset:offset + 25], "total": len(items), "hasMore": len(items) > offset + 25, "latestRun": "plan-0"}
                elif url.path.endswith("/logs"):
                    body = {"lines": ["Fixture worker evidence", "Planning the approved module", "Saved plan ready for independent review"]}
                elif re.fullmatch(r"/api/v1/runs/plan-\d+", url.path):
                    body = self.run(int(url.path.rsplit("-", 1)[1]))
                else:
                    self.send_error(404)
                    return
                self.respond(body)

            @staticmethod
            def stack(index):
                return {"id": f"cache-{index:02}", "name": f"Cache {index:02}", "namespace": "platform", "team": "payments", "environment": "test", "module": "session-cache", "release": "1.0", "engine": "tofu", "status": "AwaitingApproval", "account": "sandbox", "region": "local"}

            @staticmethod
            def run(index):
                created = datetime.datetime(2026, 12, 1, tzinfo=datetime.timezone.utc) - datetime.timedelta(hours=index)
                return {"id": f"plan-{index}", "stackId": "cache-00", "kind": "plan", "status": "AwaitingApproval", "requestedBy": "operator", "createdAt": created.isoformat(), "planDigest": DIGEST, "capabilities": {"approve": True, "deny": True}, "changes": [
                    {"address": "terraform_data.cache", "actions": ["update"], "before": {"size": "small"}, "after": {"size": "medium", "entries": [f"detail-evidence-{i:02}" for i in range(45)]}},
                    {"address": "terraform_data.queue", "actions": ["create"], "after": {"size": "small"}},
                ]}

            def do_POST(self):
                if self.path.startswith("/realm/") and fixture.device_login:
                    self.device_authorization()
                    return
                if self.headers.get("Authorization") != "Bearer " + fixture.token:
                    self.send_error(401)
                    return
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                fixture.decisions.append((self.path, body))
                self.respond({"recorded": True})

            def device_authorization(self):
                form = parse_qs(self.rfile.read(int(self.headers["Content-Length"])).decode())
                if self.headers.get("Authorization"):
                    fixture.failures.append("API bearer token leaked to issuer")
                if self.path == "/realm/device":
                    if form.get("code_challenge_method") != ["S256"] or form.get("scope") != ["openid profile email groups"]:
                        fixture.failures.append("incorrect PKCE/scopes")
                    device = secrets.token_urlsafe(24)
                    fixture.devices[device] = form["code_challenge"][0]
                    self.respond({"device_code": device, "user_code": "PUBLIC-LOGIN", "verification_uri": fixture.url + "/realm/verify", "expires_in": 60, "interval": 1})
                elif self.path == "/realm/token":
                    verifier = form.get("code_verifier", [""])[0]
                    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
                    if fixture.devices.get(form.get("device_code", [""])[0]) != challenge:
                        fixture.failures.append("device polling did not prove PKCE")
                        self.respond({"error": "access_denied"}, 400)
                    elif fixture.authorization.is_set():
                        payload = {"iss": fixture.url + "/realm", "aud": "infrakube", "sub": "reviewer", "exp": int(time.time()) + 600}
                        encoded = base64.urlsafe_b64encode(json.dumps(payload).encode()).decode().rstrip("=")
                        fixture.token = "eyJhbGciOiJSUzI1NiJ9." + encoded + "." + secrets.token_urlsafe(16)
                        fixture.revoked = False
                        self.respond({"id_token": fixture.token})
                    else:
                        self.respond({"error": "authorization_pending"}, 400)
                else:
                    self.send_error(404)

            def respond(self, body, status=200):
                raw = json.dumps(body).encode()
                try:
                    self.send_response(status)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                except (BrokenPipeError, ConnectionResetError):
                    # Navigation and exit intentionally cancel in-flight reads.
                    fixture.disconnects += 1

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.url = f"http://127.0.0.1:{self.server.server_port}"

    def close(self):
        self.release.set()
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=3)
        self.config.cleanup()


class Terminal:
    def __init__(self, fixture, width=144, height=40, token=None):
        self.master, self.slave = os.openpty()
        self.original = termios.tcgetattr(self.slave)
        self.resize(width, height)
        self.pending = b""
        self.transcript = b""
        self.cursor = 0
        env = dict(os.environ, TERM="xterm-256color", COLORTERM="truecolor", INFRAKUBE_TOKEN=fixture.token if token is None else token,
                   INFRAKUBE_CLIENT_CONFIG="", XDG_CONFIG_HOME=fixture.config.name,
                   INFRAKUBE_ISSUER=fixture.url + "/realm" if fixture.device_login else "", INFRAKUBE_CLIENT_ID="infrakube")
        self.process = subprocess.Popen(
            [str(BINARY), "--url", fixture.url, "--allow-http", "tui"],
            stdin=self.slave, stdout=self.slave, stderr=self.slave, env=env, start_new_session=True,
        )

    def resize(self, width, height):
        fcntl.ioctl(self.slave, termios.TIOCSWINSZ, struct.pack("HHHH", height, width, 0, 0))
        if hasattr(self, "process"):
            self.process.send_signal(signal.SIGWINCH)

    def send(self, value):
        os.write(self.master, value.encode())

    def read(self, timeout=0.1):
        if select.select([self.master], [], [], timeout)[0]:
            raw = os.read(self.master, 65536)
            self.pending += raw
            self.transcript += raw

    def expect(self, text, timeout=5):
        until = time.monotonic() + timeout
        while time.monotonic() < until:
            clean = ANSI.sub("", self.transcript.decode(errors="replace"))
            index = clean.find(text, self.cursor)
            if index >= 0:
                self.cursor = index + len(text)
                return
            if self.process.poll() is not None:
                break
            self.read()
        tail = ANSI.sub("", self.pending.decode(errors="replace"))[-1600:]
        raise AssertionError(f"terminal did not display {text!r}; last output:\n{tail}")

    def exited(self):
        until = time.monotonic() + 4
        while self.process.poll() is None and time.monotonic() < until:
            self.read()
        self.process.wait(timeout=1)
        while select.select([self.master], [], [], 0.05)[0]:
            self.read(0)
        if self.process.returncode != 0:
            raise AssertionError(f"TUI exited with {self.process.returncode}")
        restored, original = termios.tcgetattr(self.slave), list(self.original)
        # macOS may set this kernel-managed retype flag when canonical mode returns.
        restored[3] &= ~getattr(termios, "PENDIN", 0)
        original[3] &= ~getattr(termios, "PENDIN", 0)
        if restored != original:
            raise AssertionError("TUI failed to restore terminal attributes")
        if b"\x1b[?1049l" not in self.transcript:
            raise AssertionError("TUI failed to leave the alternate screen")
        if b"\x1b[?25h" not in self.transcript:
            raise AssertionError("TUI failed to restore the cursor")

    def close(self):
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=4)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait(timeout=4)
        os.close(self.master)
        os.close(self.slave)


@contextlib.contextmanager
def session(blocked=False, device_login=False, **terminal_options):
    fixture = Fixture(blocked, device_login)
    terminal = Terminal(fixture, **terminal_options)
    try:
        yield fixture, terminal
    finally:
        terminal.close()
        fixture.close()


class TerminalAcceptance(unittest.TestCase):
    def test_device_sign_in_for_missing_file_expired_file_and_environment(self):
        for source in ("missing", "expired-file", "expired-environment"):
            with self.subTest(source=source):
                fixture = Fixture(device_login=True)
                target = Path(fixture.config.name) / "infrakube" / "token"
                if source != "missing":
                    target.parent.mkdir(mode=0o700)
                    target.write_text("previous-token\n")
                    target.chmod(0o600)
                terminal = Terminal(fixture, token="expired-environment-token" if source == "expired-environment" else "")
                try:
                    terminal.expect("SIGN IN TO YOUR WORKSPACE")
                    terminal.send("\r")
                    terminal.expect("PUBLIC-LOGIN")
                    self.assertNotIn(fixture.token.encode(), terminal.transcript)
                    self.assertNotIn(b"device_code", terminal.transcript)
                    fixture.authorization.set()
                    terminal.expect("Cache 00")
                    terminal.send(":q\r")
                    terminal.exited()
                    expected = "previous-token" if source == "expired-environment" else fixture.token
                    self.assertEqual(target.read_text().strip(), expected)
                    self.assertEqual(target.stat().st_mode & 0o777, 0o600)
                    self.assertEqual(fixture.decisions, [])
                    self.assertEqual(fixture.failures, [])
                    self.assertNotIn(fixture.token.encode(), terminal.transcript)
                    if source != "expired-environment":
                        terminal.close()
                        terminal = Terminal(fixture, token="")
                        terminal.expect("Cache 00")
                        terminal.send(":q\r")
                        terminal.exited()
                finally:
                    terminal.close()
                    fixture.close()

    def test_expired_running_session_can_sign_in_again(self):
        with session(device_login=True) as (fixture, terminal):
            terminal.expect("Cache 00")
            fixture.revoked = True
            terminal.send("R")
            terminal.expect("Your sign-in expired or was rejected")
            terminal.send("\r")
            terminal.expect("PUBLIC-LOGIN")
            fixture.authorization.set()
            terminal.expect("Cache 00")
            terminal.send(":q\r")
            terminal.exited()
            self.assertEqual(fixture.decisions, [])
            self.assertEqual(fixture.failures, [])

    def test_sign_in_cancellation_and_quit_do_not_save_credentials(self):
        with session(device_login=True, token="") as (fixture, terminal):
            target = Path(fixture.config.name) / "infrakube" / "token"
            terminal.expect("SIGN IN TO YOUR WORKSPACE")
            terminal.send("\r")
            terminal.expect("PUBLIC-LOGIN")
            terminal.send("\x1b")
            terminal.expect("Sign-in canceled")
            self.assertFalse(target.exists())
            terminal.send("\r")
            terminal.expect("PUBLIC-LOGIN")
            terminal.send("\x03")
            terminal.expect("Press Ctrl-C again")
            terminal.send("\x03")
            terminal.exited()
            self.assertFalse(target.exists())
            self.assertEqual(fixture.identity_checks, 0)
            self.assertEqual(fixture.decisions, [])

    def test_missing_issuer_shows_setup_instead_of_fake_browser_login(self):
        with session(token="") as (fixture, terminal):
            terminal.expect("Configure this client")
            terminal.send("\r")
            terminal.expect("No OIDC issuer configured")
            terminal.send(":q\r")
            terminal.exited()
            self.assertEqual(fixture.identity_checks, 0)

    def test_resource_detail_enter_scroll_and_back(self):
        with session() as (fixture, terminal):
            terminal.expect("Cache 00")
            terminal.send("\rC")
            terminal.expect("Plan: 1 to add, 1 to change, 0 to destroy.")
            terminal.expect("RESOURCE DETAIL / PREVIEW")
            terminal.expect("terraform_data.cache")
            terminal.send("\r")
            terminal.expect("RESOURCE DETAIL / ACTIVE")
            terminal.send("\x1b[B" * 60)
            terminal.expect("detail-evidence-44")
            terminal.expect('"small" -> "medium"')
            terminal.send("\x1b[A" * 60)
            terminal.expect('resource "terraform_data" "cache"')
            terminal.send("b")
            terminal.expect("RESOURCE DETAIL / PREVIEW")
            terminal.send("\x1b[B\r")
            terminal.expect("RESOURCE DETAIL / ACTIVE")
            terminal.expect("terraform_data.queue")
            terminal.send("\x1b")
            terminal.expect("RESOURCE DETAIL / PREVIEW")
            terminal.send(":q\r")
            terminal.exited()
            self.assertEqual(fixture.decisions, [])
            self.assertNotIn(fixture.token.encode(), terminal.transcript)

    def test_history_excludes_live_source_and_context(self):
        for tab in ("c", "s"):
            with self.subTest(tab=tab), session() as (fixture, terminal):
                terminal.expect("Cache 00")
                terminal.send("\r")
                terminal.expect("STACK / Cache 00")
                terminal.expect("LIVE | stack")
                if tab == "s":
                    terminal.send("s")
                    terminal.expect("CURRENT DESIRED MANIFEST")
                sources = fixture.source_reads
                history_start = len(terminal.transcript)
                terminal.send("]")
                terminal.expect("HISTORICAL / READ ONLY")
                terminal.expect("[run]")
                terminal.send("cs:source")
                terminal.expect("No matching commands")
                terminal.send("\x1b")
                terminal.expect("HISTORICAL / READ ONLY")
                history = ANSI.sub("", terminal.transcript[history_start:].decode(errors="replace"))
                for text in ("CURRENT SOURCE OWNERSHIP", "CURRENT DESIRED MANIFEST", "[context]", "[source]"):
                    self.assertNotIn(text, history)
                self.assertEqual(fixture.source_reads, sources, "history fetched live source")
                terminal.send("L")
                terminal.expect("LATEST PLAN")
                terminal.expect("plan-0")
                terminal.send("s")
                terminal.expect("CURRENT DESIRED MANIFEST")
                self.assertEqual(fixture.source_reads, sources + 1, "latest did not restore source access")
                terminal.send(":q\r")
                terminal.exited()
                self.assertEqual(fixture.decisions, [])

    def test_workspace_navigation_and_exact_plan_confirmation(self):
        with session() as (fixture, terminal):
            terminal.expect("Cache 00")
            terminal.send("\x1b[C\x1b[D\x1b[B\x1b[C")
            terminal.send("n")
            terminal.expect("Cache 25")
            terminal.send("N")
            terminal.expect("Cache 00")
            terminal.resize(40, 10)
            terminal.expect("Resize to at least")
            terminal.resize(80, 24)
            terminal.expect("STACKS / FLEET")
            terminal.send("\t\x1b[B\r")
            terminal.expect("STACK / Cache 01")
            terminal.send("b")
            terminal.expect("STACKS / FLEET")
            terminal.resize(144, 40)
            terminal.expect("INSPECTOR")
            terminal.send("/")
            terminal.send("team:payments env:test Cache 02")
            terminal.expect("1 authorized matches")
            terminal.send("\r")
            terminal.send("f")
            terminal.expect("55 authorized matches")
            terminal.send("gm")
            terminal.expect("Approved example module")
            terminal.send("\r")
            terminal.expect("Module documentation from the API")
            terminal.send("b")
            terminal.expect("MODULES / APPROVED CATALOG")
            terminal.send("gs")
            terminal.expect("Cache 00")
            terminal.send("\r")
            terminal.expect("STACK / Cache 00")
            terminal.send("C")
            terminal.expect("terraform_data.cache")
            terminal.send("l")
            terminal.expect("Fixture worker evidence")
            terminal.send("r")
            terminal.expect("[run]")
            terminal.send("s")
            terminal.expect("Current desired configuration")
            terminal.send("c")
            terminal.expect("[context]")
            underlined = []
            underline = False
            for segment in re.split(r"(\x1b\[[0-9;]*m)", terminal.transcript.decode(errors="replace")):
                if segment.startswith("\x1b["):
                    codes = segment[2:-1].split(";")
                    if "0" in codes or codes == [""] or "24" in codes:
                        underline = False
                    if "4" in codes:
                        underline = True
                elif underline:
                    underlined.append(segment)
            for key in ("c", "r", "C", "l", "s"):
                self.assertIn(key, underlined, f"tab hotkey {key} was not individually underlined")
            for glyph in ("\u250c", "\u2510", "\u2514", "\u2518", "\u2502", "\u2500"):
                self.assertIn(glyph.encode(), terminal.transcript, "continuous panel border missing")
            terminal.send("]")
            terminal.expect("HISTORICAL / READ ONLY")
            terminal.send("a")
            terminal.expect("Historical runs and stale data are read-only")
            self.assertEqual(fixture.decisions, [])
            terminal.send("L")
            terminal.expect("LATEST PLAN")
            terminal.expect("LIVE | stack")
            terminal.send("a")
            terminal.expect("Optional review comment")
            terminal.send("reviewed\r")
            terminal.expect("Enter CONFIRMS")
            self.assertEqual(fixture.decisions, [])
            terminal.send("\x1b")
            terminal.expect("STACK / Cache 00")
            self.assertEqual(fixture.decisions, [])
            terminal.send("a")
            terminal.expect("Optional review comment")
            terminal.send("reviewed\r")
            terminal.expect("Enter CONFIRMS")
            terminal.send("\r")
            terminal.expect("Recorded approve")
            self.assertEqual(fixture.decisions, [("/api/v1/runs/plan-0/approve", {"planDigest": DIGEST, "reason": "reviewed"})])
            terminal.send(":q")
            terminal.expect("Quit terminal workspace")
            self.assertIsNone(terminal.process.poll(), ":q quit without waiting for Enter")
            terminal.send("\r")
            terminal.exited()
            self.assertNotIn(fixture.token.encode(), terminal.transcript)
            self.assertNotIn(b"Tab focus:", terminal.transcript)

    def test_exit_and_signals_restore_terminal_during_blocked_request(self):
        for action in (":q", "ctrl-c", signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGTSTP):
            with self.subTest(action=action), session(blocked=True) as (fixture, terminal):
                self.assertTrue(fixture.requested.wait(3), "TUI never started its API request")
                terminal.expect("STACKS / FLEET")
                if action == ":q":
                    terminal.send("q")
                    terminal.send(":q")
                    terminal.expect("Quit terminal workspace")
                    self.assertIsNone(terminal.process.poll(), "a bare q or :q exited without Enter")
                    terminal.send("\r")
                elif action == "ctrl-c":
                    terminal.send("\x03")
                    terminal.expect("Press Ctrl-C again")
                    self.assertIsNone(terminal.process.poll(), "a single Ctrl-C exited")
                    terminal.send("\x03")
                else:
                    terminal.process.send_signal(action)
                terminal.exited()
                self.assertEqual(fixture.decisions, [])


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, default=BINARY)
    args = parser.parse_args()
    BINARY = args.binary.resolve()
    if not BINARY.is_file():
        parser.error(f"build the client first: go build -o {BINARY} ./cmd/infractl")
    unittest.main(argv=[__file__], verbosity=2)
