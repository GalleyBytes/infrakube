#!/usr/bin/env python3
"""Hermetic, local platform release gate. Run with --help for tool overrides.

Progress logs and reports survive cleanup; downloaded tools are cached.
Downloads require explicit consent. No existing database, platform lab,
Kubernetes context, or cloud account is used.
"""

import argparse
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import platform
import re
import secrets
import selectors
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
import zipfile


ROOT = Path(__file__).resolve().parents[1]
LOCAL = ROOT / ".local/platform-readiness"
PACKAGES = ["./pkg/platform/...", "./cmd/platform", "./cmd/infractl"]
PINS = {"terraform": "1.17.3", "tofu": "1.13.11"}
HOSTS = {"releases.hashicorp.com", "github.com",
         "release-assets.githubusercontent.com", "objects.githubusercontent.com"}
TAIL_LIMIT = 65536
TEST_DIAGNOSTIC_LIMIT = 8192
TOTAL_DIAGNOSTIC_LIMIT = 256 * 1024
REAL_ENGINE_ROOT = "TestRealEngineReadiness"
PHASES = {
    "setup": "Check Go, Node, PostgreSQL and both engines; downloads require --download-engines",
    "postgres": "Start a private SCRAM-authenticated PostgreSQL fixture, not the existing lab database",
    "go-vet": "go vet ./pkg/platform/... ./cmd/platform ./cmd/infractl",
    "go-test": "go test -json -race -count=1 ./pkg/platform/... ./cmd/platform ./cmd/infractl",
    "node-syntax": "node --check pkg/platform/web/app.js",
    "browser": "node test/e2e/platform-navigation.mjs (Chromium with deterministic API fixtures)",
    "cleanup": "Stop the private PostgreSQL instance and remove this run's temporary workspace",
}


class ReadinessError(Exception):
    pass


def redact(text, secret_values=()):
    text = str(text)
    for value in sorted(filter(None, secret_values), key=len, reverse=True):
        text = text.replace(value, "[REDACTED]")
    text = re.sub(r"postgres(?:ql)?://[^\s\"'<>]+", "[REDACTED_DATABASE_URL]", text)
    return text


def private_directory(path):
    path = Path(path)
    if path.is_symlink():
        raise ReadinessError("Private directory must not be a symlink")
    path.mkdir(parents=True, exist_ok=True, mode=0o700)
    if not path.is_dir():
        raise ReadinessError("Private directory is not a directory")
    path.chmod(0o700)
    return path


class ProgressLog:
    def __init__(self, path, secret_values):
        private_directory(path.parent)
        descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
        self.stream = os.fdopen(descriptor, "w", encoding="ascii")
        os.fchmod(self.stream.fileno(), 0o600)
        self.secret_values = secret_values

    def emit(self, status, message, console=True, error=False):
        message = redact(message, self.secret_values).encode("ascii", "backslashreplace").decode()
        for line in message.splitlines() or [""]:
            line = re.sub(r"[\x00-\x1f\x7f]", "", line)
            timestamp = datetime.now(timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z")
            record = f"[{timestamp}] {status.upper()} {line}"
            self.stream.write(record + "\n")
            self.stream.flush()
            if console:
                print(record, file=sys.stderr if error else sys.stdout, flush=True)

    def close(self):
        self.stream.close()


def executable(value):
    found = shutil.which(str(value))
    if not found:
        raise ReadinessError("Required executable unavailable: " + str(value))
    result = Path(found).resolve()
    if not result.is_file() or not os.access(result, os.X_OK):
        raise ReadinessError("Required tool is not an executable file")
    return str(result)


def clean_environment(work, inherited=None):
    source = os.environ if inherited is None else inherited
    # Deliberately allowlist build inputs, not credential/automation namespaces.
    allowed = ("PATH", "SystemRoot", "SYSTEMROOT", "SDKROOT", "DEVELOPER_DIR",
               "GOROOT", "GOPATH", "GOMODCACHE", "GOCACHE", "CGO_ENABLED",
               "CC", "CXX", "AR", "PKG_CONFIG_PATH", "LANG", "LC_ALL",
               "GOPROXY", "GOSUMDB", "GOPRIVATE", "GONOPROXY", "GONOSUMDB")
    env = {key: source[key] for key in allowed if key in source}
    home = private_directory(work / "home")
    scratch = private_directory(work / "tmp")
    env.update(HOME=str(home), TMPDIR=str(scratch), TMP=str(scratch),
               TEMP=str(scratch), XDG_CONFIG_HOME=str(home / ".config"),
               XDG_CACHE_HOME=str(home / ".cache"), GOENV="off", GOWORK="off",
               GOFLAGS="", GOTOOLCHAIN="auto", CHECKPOINT_DISABLE="1",
               TF_IN_AUTOMATION="1", TF_INPUT="0")
    # Keep build caches repeatable without exposing the original home directory
    # to the engines. These locations contain compiler/module data only.
    env.setdefault("GOPATH", str(Path.home() / "go"))
    env.setdefault("GOMODCACHE", str(Path(env["GOPATH"].split(os.pathsep)[0]) / "pkg/mod"))
    cache = Path.home() / ("Library/Caches" if sys.platform == "darwin" else ".cache")
    env.setdefault("GOCACHE", str(cache / "go-build"))
    # Browsers are data, not inherited Node flags or configuration code.
    browsers = source.get("PLAYWRIGHT_BROWSERS_PATH")
    if not browsers:
        cache = (Path.home() / "Library/Caches" if sys.platform == "darwin"
                 else Path(source.get("XDG_CACHE_HOME", str(Path.home() / ".cache"))))
        browsers = str(cache / "ms-playwright")
    env["PLAYWRIGHT_BROWSERS_PATH"] = str(Path(browsers).expanduser().resolve())
    return env


def kill_group(process):
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass


def command(argv, env, timeout=120, on_line=None):
    """Bound memory and wall time, including inherited pipes and descendants."""
    process = subprocess.Popen([str(x) for x in argv], cwd=ROOT, env=env,
                               stdin=subprocess.DEVNULL,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                               start_new_session=True)
    tail = bytearray()
    pending = bytearray()
    selector = selectors.DefaultSelector()
    selector.register(process.stdout, selectors.EVENT_READ)
    deadline = time.monotonic() + timeout
    try:
        while selector.get_map():
            if time.monotonic() > deadline:
                raise ReadinessError("Command timed out: " + Path(argv[0]).name)
            for key, _ in selector.select(0.2):
                chunk = os.read(key.fileobj.fileno(), 65536)
                if not chunk:
                    selector.unregister(key.fileobj)
                    continue
                tail.extend(chunk)
                del tail[:-TAIL_LIMIT]
                if on_line:
                    pending.extend(chunk)
                    while b"\n" in pending:
                        line, _, rest = pending.partition(b"\n")
                        pending = bytearray(rest)
                        on_line(line.decode("utf-8", "replace"))
                    if len(pending) > 1024 * 1024:
                        raise ReadinessError("Command emitted an oversized JSON line")
        if pending and on_line:
            on_line(pending.decode("utf-8", "replace"))
        remaining = max(0.01, deadline - time.monotonic())
        try:
            code = process.wait(timeout=remaining)
        except subprocess.TimeoutExpired as exc:
            raise ReadinessError("Command timed out: " + Path(argv[0]).name) from exc
        return code, tail.decode("utf-8", "replace")
    finally:
        # start_new_session gives this command its own group. PostgreSQL detaches
        # into a separate session; its lifetime is managed only by pg_ctl -D.
        kill_group(process)
        process.wait(timeout=10)
        selector.close()
        process.stdout.close()


def checked(argv, env, timeout=120):
    code, output = command(argv, env, timeout)
    if code:
        raise ReadinessError(Path(argv[0]).name + " failed:\n" + output)
    return output.strip()


def check_url(url):
    parsed = urllib.parse.urlsplit(url)
    if (parsed.scheme != "https" or parsed.hostname not in HOSTS
            or parsed.username or parsed.password or parsed.port not in (None, 443)):
        raise ReadinessError("Download URL is outside trusted HTTPS release origins")


class TrustedRedirects(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        check_url(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def download(url, destination, limit):
    check_url(url)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), TrustedRedirects())
    try:
        with opener.open(url, timeout=45) as response, destination.open("xb") as target:
            check_url(response.url)
            size = 0
            deadline = time.monotonic() + 180
            while True:
                chunk = response.read(65536)
                if not chunk:
                    break
                size += len(chunk)
                if size > limit or time.monotonic() > deadline:
                    raise ReadinessError("Release download exceeded size/time limit")
                target.write(chunk)
    except ReadinessError:
        raise
    except Exception as exc:
        # Do not echo signed redirect URLs or proxy credentials.
        raise ReadinessError("Official release download failed (" + type(exc).__name__ + ")") from None


def checksum(text, filename):
    matches = []
    for line in text.splitlines():
        match = re.fullmatch(r"([0-9a-fA-F]{64})\s+\*?(\S+)", line.strip())
        if match and match[2] == filename:
            matches.append(match[1].lower())
    if len(matches) != 1:
        raise ReadinessError("Official checksums must contain exactly one matching archive")
    return matches[0]


def file_hash(path):
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def extract_executable(archive, target, name):
    # Never extract paths, symlinks, metadata, or any other archive member.
    if archive.suffix == ".zip":
        with zipfile.ZipFile(archive) as source:
            entries = [item for item in source.infolist() if item.filename == name]
            if len(entries) != 1 or entries[0].is_dir():
                raise ReadinessError("Release archive has no unique executable")
            item = entries[0]
            if stat.S_ISLNK(item.external_attr >> 16) or item.file_size > 250 * 1024 * 1024:
                raise ReadinessError("Unsafe release executable")
            with source.open(item) as data, target.open("xb") as out:
                shutil.copyfileobj(data, out)
    else:
        with tarfile.open(archive, "r:gz") as source:
            entries = [item for item in source.getmembers() if item.name == name]
            if len(entries) != 1 or not entries[0].isfile() or entries[0].size > 250 * 1024 * 1024:
                raise ReadinessError("Release archive has no safe unique executable")
            with source.extractfile(entries[0]) as data, target.open("xb") as out:
                shutil.copyfileobj(data, out)
    target.chmod(0o700)


def engine_version(path, name, env, pinned=None):
    output = checked([path, "version", "-json"], env)
    try:
        value = json.loads(output)["terraform_version"]
        match = re.fullmatch(r"1\.(\d+)\.(\d+)", value)
        minimum = (12, 2) if name == "terraform" else (10, 0)
        if not match or tuple(map(int, match.groups())) < minimum or (pinned and value != pinned):
            raise ValueError()
    except (ValueError, KeyError, TypeError):
        raise ReadinessError("Unsupported " + name + " version (stable 1.x required"
                             + (", pinned " + pinned if pinned else "") + ")") from None
    return value


def obtain_engine(name, override, allow_download, env, work, tools):
    candidate = override or os.environ.get("INFRAKUBE_TEST_" + name.upper())
    if candidate:
        path = executable(candidate)
        return path, engine_version(path, name, env)
    candidate = shutil.which(name)
    if candidate:
        path = executable(candidate)
        return path, engine_version(path, name, env)
    if not allow_download:
        raise ReadinessError("Missing " + name + "; provide --" + name
                             + " or INFRAKUBE_TEST_" + name.upper()
                             + ", install it on PATH, or opt in with --download-engines")
    system = {"Darwin": "darwin", "Linux": "linux"}.get(platform.system())
    arch = {"x86_64": "amd64", "amd64": "amd64",
            "arm64": "arm64", "aarch64": "arm64"}.get(platform.machine().lower())
    if not system or not arch:
        raise ReadinessError("Engine downloads support macOS/Linux amd64/arm64 only")
    version = PINS[name]
    extension = "zip" if name == "terraform" else "tar.gz"
    filename = f"{name}_{version}_{system}_{arch}.{extension}"
    base = (f"https://releases.hashicorp.com/terraform/{version}" if name == "terraform"
            else f"https://github.com/opentofu/opentofu/releases/download/v{version}")
    sums = work / (name + "-SHA256SUMS")
    download(base + f"/{name}_{version}_SHA256SUMS", sums, 1024 * 1024)
    expected = checksum(sums.read_text(), filename)
    cache = private_directory(tools / f"{name}-{version}-{system}-{arch}")
    archive = cache / filename
    if archive.is_symlink():
        raise ReadinessError("Cached release archive must not be a symlink")
    if not archive.exists() or not secrets.compare_digest(expected, file_hash(archive)):
        staged_archive = work / filename
        download(base + "/" + filename, staged_archive, 150 * 1024 * 1024)
        if not secrets.compare_digest(expected, file_hash(staged_archive)):
            raise ReadinessError(name + " official archive checksum mismatch")
        os.replace(staged_archive, archive)
        archive.chmod(0o600)
    destination = cache / name
    staged = work / (name + "-verified")
    extract_executable(archive, staged, name)
    engine_version(str(staged), name, env, version)
    os.replace(staged, destination)
    return str(destination.resolve()), version


def postgres_tools(override, env):
    directory = override
    if not directory and shutil.which("pg_config"):
        candidate = checked([executable("pg_config"), "--bindir"], env)
        if all((Path(candidate) / name).is_file() for name in ("initdb", "pg_ctl", "psql")):
            directory = candidate
    if directory:
        return {name: executable(Path(directory) / name) for name in ("initdb", "pg_ctl", "psql")}
    try:
        return {name: executable(name) for name in ("initdb", "pg_ctl", "psql")}
    except ReadinessError:
        raise ReadinessError("Native PostgreSQL initdb/pg_ctl/psql required; use --postgres-bin") from None


def safe_go_diagnostics(output, secret_values):
    """Project source-located errors, never arbitrary fixture/log payloads."""
    diagnostics = []
    for line in redact(output, secret_values).splitlines():
        line = re.sub(r"\x1b\[[0-9;]*[A-Za-z]", "", line).strip()
        if not re.match(r"(?:[^\s:]+\.go:\d+(?::\d+)?:|panic:|fatal error:|WARNING: DATA RACE)", line):
            continue
        # Structured values can contain private plans, ciphertext, or fixture
        # secrets unknown to this runner. Do not attempt field-level redaction.
        structured = re.search(r"\{|\[(?!REDACTED(?:_DATABASE_URL)?\])", line)
        if structured:
            line = line[:structured.start()].rstrip() + " [STRUCTURED PAYLOAD OMITTED]"
        line = re.sub(r'(?i)\b(password|secret|token|ciphertext|private(?: JSON)?|json)'
                      r'(\s*[:=]\s*).*', r'\1\2[PAYLOAD OMITTED]', line)
        line = re.sub(r'(?<![A-Za-z0-9])[A-Za-z0-9_+/=-]{40,}(?![A-Za-z0-9])',
                      "[ENCODED VALUE OMITTED]", line)
        # Keep identifiers/constraints useful, but never render quoted JSON
        # scalar fixtures when the assertion describes private/JSON data.
        if re.search(r"(?i)\b(private|json|encrypted|ciphertext|secret)\b", line):
            line = re.sub(r'"[^"]*"|\'[^\']*\'', "[QUOTED VALUE OMITTED]", line)
        line = re.sub(r"[\x00-\x1f\x7f]", "", line)
        diagnostics.append(line[:1024])
    return diagnostics


class GoResults:
    def __init__(self, secret_values=None, on_event=None):
        self.tests = {}
        self.packages = {}
        self.malformed = False
        self.secret_values = secret_values if secret_values is not None else ()
        self._diagnostics = {}
        self._diagnostic_size = 0
        self.on_event = on_event

    def counts(self):
        parents = {(package, "/".join(name.split("/")[:depth]))
                   for package, name in self.tests for depth in range(1, len(name.split("/")))}
        leaves = [test for key, test in self.tests.items() if key not in parents]
        return {
            "entries": len(self.tests), "leaf_cases": len(leaves),
            **{outcome: sum(test["outcome"] == outcome for test in leaves)
               for outcome in ("pass", "fail", "skip", "incomplete")},
            "real_engine_leaf_cases": sum(test["name"].startswith(REAL_ENGINE_ROOT + "/")
                                          for test in leaves),
        }

    def retain_output(self, key, output):
        if not isinstance(output, str):
            raise ValueError()
        lines = safe_go_diagnostics(output, self.secret_values)
        if not lines:
            return
        prior = self._diagnostics.get(key, "")
        remaining = min(TEST_DIAGNOSTIC_LIMIT - len(prior),
                        TOTAL_DIAGNOSTIC_LIMIT - self._diagnostic_size)
        if remaining <= 0:
            return
        addition = ("\n".join(lines) + "\n")[:remaining]
        self._diagnostics[key] = prior + addition
        self._diagnostic_size += len(addition)

    def discard_output(self, key):
        self._diagnostic_size -= len(self._diagnostics.pop(key, ""))

    def report_tests(self):
        tests = []
        for key, value in sorted(self.tests.items()):
            test = dict(value)
            if test["outcome"] not in ("pass", "skip"):
                test["diagnostics"] = self._diagnostics.get(key, "").splitlines()
            tests.append(test)
        return tests

    def package_failures(self):
        failures = []
        for key, output in self._diagnostics.items():
            package, name = key
            if name is None and self.packages.get(package) != "pass":
                failures.append({"package": package or "go",
                                 "diagnostics": output.splitlines()})
        for package, outcome in self.packages.items():
            if outcome == "fail" and not any(p["package"] == package for p in failures):
                failures.append({"package": package, "diagnostics": []})
        return failures

    def failure_summary(self):
        failures = [t for t in self.report_tests() if t["outcome"] not in ("pass", "skip")
                    or (t["name"].startswith("TestRealEngine") and t["outcome"] == "skip")]
        lines = [f"Go tests: {len(failures)} failed/incomplete/required-skipped tests"]
        for test in failures[:8]:
            lines.append(test["package"] + ": " + test["name"] + " (" + test["outcome"] + ")")
            lines.extend("  " + line[:500] for line in test.get("diagnostics", [])[:3])
        if len(failures) > 8:
            lines.append("Additional failed tests are listed in report.json and junit.xml")
        for package in self.package_failures()[:3]:
            lines.append("Package failed: " + package["package"])
            lines.extend("  " + line[:500] for line in package["diagnostics"][:3])
        return redact("\n".join(lines), self.secret_values)[:TEST_DIAGNOSTIC_LIMIT]

    def feed(self, line):
        if not line.startswith("{"):
            self.retain_output((None, None), line)
            return
        notice = None
        try:
            event = json.loads(line)
            action, package = event.get("Action"), event.get("Package")
            if not package:
                return
            name = event.get("Test")
            if name:
                test = self.tests.setdefault((package, name), {
                    "package": package, "name": name, "outcome": "incomplete", "duration": 0.0})
                if action == "output":
                    self.retain_output((package, name), event.get("Output", ""))
                if action in ("pass", "fail", "skip"):
                    duration = event.get("Elapsed", 0.0)
                    if not isinstance(duration, (int, float)) or not math.isfinite(duration) or duration < 0:
                        raise ValueError()
                    test.update(outcome=action, duration=duration)
                    if action != "fail":
                        self.discard_output((package, name))
                if action in ("run", "pass", "fail", "skip"):
                    notice = {"action": action, "package": package, "name": name,
                              "duration": test["duration"],
                              "diagnostics": self._diagnostics.get((package, name), "").splitlines()
                              if action == "fail" else []}
            elif action == "output":
                self.retain_output((package, None), event.get("Output", ""))
            elif action in ("pass", "fail", "skip"):
                self.packages[package] = action
                notice = {"action": action, "package": package, "name": None,
                          "diagnostics": []}
                if action != "fail":
                    self.discard_output((package, None))
        except (ValueError, TypeError, AttributeError):
            self.malformed = True
            return
        if notice and self.on_event:
            self.on_event(notice)

    def validate(self):
        real = [test for test in self.tests.values()
                if test["name"].startswith("TestRealEngine") and "/" not in test["name"]]
        skipped_real = [test for test in self.tests.values()
                        if test["name"].startswith("TestRealEngine") and test["outcome"] == "skip"]
        if not real:
            raise ReadinessError("No top-level TestRealEngine tests were executed")
        if skipped_real or any(test["outcome"] != "pass" for test in real):
            raise ReadinessError("Real engine tests failed, skipped, or did not complete")
        readiness = [test for test in real if test["name"] == REAL_ENGINE_ROOT]
        if not readiness:
            raise ReadinessError("Missing " + REAL_ENGINE_ROOT + " terraform/tofu coverage")
        for root in readiness:
            for engine in ("terraform", "tofu"):
                name = REAL_ENGINE_ROOT + "/" + engine
                branch = self.tests.get((root["package"], name))
                descendants = [test for (package, test_name), test in self.tests.items()
                               if package == root["package"] and test_name.startswith(name + "/")]
                if not branch or not descendants or branch["outcome"] != "pass" or any(
                        test["outcome"] != "pass" for test in descendants):
                    raise ReadinessError("Required real engine subtree did not pass: " + name)
        if (self.malformed or not self.packages or "fail" in self.packages.values()
                or any(t["outcome"] not in ("pass", "skip") for t in self.tests.values())):
            raise ReadinessError("Go test results contain failure or incomplete/malformed events")


class Cluster:
    def __init__(self, work, tools, env, secret_values):
        self.work, self.tools, self.env = work, tools, env
        self.data = work / "postgres"
        self.attempted_start = False
        password = secrets.token_urlsafe(32)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        self.port = port
        self.dsn = f"postgresql://readiness:{password}@127.0.0.1:{port}/readiness?sslmode=disable"
        secret_values.extend([password, self.dsn])
        self.password = password

    def start(self):
        password_file = self.work / "pg-password"
        password_file.write_text(self.password + "\n")
        password_file.chmod(0o600)
        try:
            checked([self.tools["initdb"], "-D", self.data, "-U", "readiness",
                     "--encoding=UTF8", "--locale=C", "--auth-local=scram-sha-256",
                     "--auth-host=scram-sha-256", "--pwfile", password_file], self.env)
        finally:
            password_file.unlink(missing_ok=True)
        # TCP only avoids macOS's small Unix socket pathname limit entirely.
        with (self.data / "postgresql.conf").open("a") as config:
            config.write(f"\nlisten_addresses = '127.0.0.1'\nport = {self.port}\n"
                         "unix_socket_directories = ''\npassword_encryption = 'scram-sha-256'\n")
        self.attempted_start = True
        checked([self.tools["pg_ctl"], "-D", self.data, "-l", self.work / "postgres.log",
                 "-w", "-t", "30", "start"], self.env, 45)
        pg_env = dict(self.env, PGPASSWORD=self.password)
        checked([self.tools["psql"], "-X", "-w", "-h", "127.0.0.1", "-p", str(self.port),
                 "-U", "readiness", "-d", "postgres", "-v", "ON_ERROR_STOP=1",
                 "-c", "CREATE DATABASE readiness"], pg_env)
        checked([self.tools["psql"], "-X", "-w", "-h", "127.0.0.1", "-p", str(self.port),
                 "-U", "readiness", "-d", "readiness", "-v", "ON_ERROR_STOP=1",
                 "-c", "SELECT 1"], pg_env)

    def stop(self):
        if self.attempted_start:
            code, output = command([self.tools["pg_ctl"], "-D", str(self.data), "-w",
                                    "-t", "15", "-m", "immediate", "stop"], self.env, 25)
            if code and (code != 3 or (self.data / "postmaster.pid").exists()):
                raise ReadinessError("Private PostgreSQL shutdown failed:\n" + output)


def remove_workspace(work, parent):
    work, parent = Path(work), Path(parent).resolve()
    if work.is_symlink() or work.parent.resolve() != parent or not work.name.startswith("run-"):
        raise ReadinessError("Refusing to delete an unowned workspace")
    shutil.rmtree(work)


def write_reports(output, report, secret_values):
    # Redact the complete serialized object, including exceptions and test names.
    safe = json.loads(redact(json.dumps(report, ensure_ascii=True), secret_values))
    output = private_directory(output)
    suite = ET.Element("testsuite", name="platform-readiness")
    cases = []
    for phase in safe["phases"]:
        case = ET.SubElement(suite, "testcase", classname="readiness.phase",
                             name=phase["name"], time=str(phase["duration"]))
        cases.append(phase["outcome"])
        if phase["outcome"] == "fail":
            ET.SubElement(case, "failure").text = phase.get("error", "Phase failed")
        elif phase["outcome"] == "skip":
            ET.SubElement(case, "skipped")
    for test in safe["tests"]:
        case = ET.SubElement(suite, "testcase", classname=test["package"],
                             name=test["name"], time=str(test["duration"]))
        cases.append(test["outcome"])
        if test["outcome"] == "skip":
            ET.SubElement(case, "skipped")
        elif test["outcome"] != "pass":
            ET.SubElement(case, "failure").text = "\n".join(
                ["Go test " + test["outcome"], *test.get("diagnostics", [])])
    suite.set("tests", str(len(cases)))
    suite.set("failures", str(sum(c not in ("pass", "skip") for c in cases)))
    suite.set("skipped", str(cases.count("skip")))
    # XML 1.0 disallows control bytes sometimes present in tool diagnostics.
    xml = ET.tostring(suite, encoding="unicode")
    xml = re.sub(r"[\x00-\x08\x0b\x0c\x0e-\x1f]", "", xml)
    contents = {
        "report.json": json.dumps(safe, indent=2, ensure_ascii=True) + "\n",
        "junit.xml": xml.encode("ascii", "xmlcharrefreplace").decode("ascii") + "\n",
    }
    for name, content in contents.items():
        staged = output / (name + "." + secrets.token_hex(8))
        try:
            with staged.open("x", encoding="ascii") as target:
                staged.chmod(0o600)
                target.write(content)
            os.replace(staged, output / name)
        finally:
            staged.unlink(missing_ok=True)


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--postgres-bin", help="Directory containing initdb, pg_ctl, psql")
    parser.add_argument("--terraform", help="Terraform executable (or INFRAKUBE_TEST_TERRAFORM)")
    parser.add_argument("--tofu", help="OpenTofu executable (or INFRAKUBE_TEST_TOFU)")
    parser.add_argument("--download-engines", action="store_true",
                        help="Download missing engines from pinned official, checksum-verified releases")
    parser.add_argument("--output-dir", type=Path, default=LOCAL,
                        help="Persistent readiness.log, JSON and JUnit directory (default .local/platform-readiness)")
    parser.add_argument("--verbose", action="store_true",
                        help="Also print every Go test start/result; all test names are always saved to readiness.log")
    parser.add_argument("--test-timeout", type=int, default=1200,
                        help="Go suite wall-clock timeout in seconds (default 1200)")
    return parser.parse_args(argv)


def main(argv=None):
    args = parse_args(argv)
    if args.test_timeout <= 0:
        raise ReadinessError("--test-timeout must be positive")
    report = {"schema_version": 1, "outcome": "fail",
              "started_at": datetime.now(timezone.utc).isoformat(),
              "log_file": "readiness.log", "tools": {}, "phases": [],
              "tests": [], "skipped_count": 0, "real_engine_tests": 0}
    secret_values, work, cluster, progress = [], None, None, None
    logging_failed = False
    results = GoResults(secret_values)
    phase_names = list(PHASES)
    for name in phase_names:
        report["phases"].append({"name": name, "outcome": "skip", "duration": 0.0})

    def log(status, message, console=True, error=False):
        nonlocal logging_failed
        if progress and not logging_failed:
            try:
                progress.emit(status, message, console=console, error=error)
            except OSError as exc:
                logging_failed = True
                report["logging_error"] = redact("Progress logging failed: " + str(exc), secret_values)
                print(report["logging_error"].encode("ascii", "backslashreplace").decode(),
                      file=sys.stderr, flush=True)

    def test_progress(event):
        action, name, package = event["action"], event["name"], event["package"]
        package = package.removeprefix("github.com/galleybytes/infrakube/")
        visible = (args.verbose or name is None or action in ("fail", "skip")
                   or (name.startswith(REAL_ENGINE_ROOT) and name.count("/") <= 2))
        target = package + (" :: " + name if name else "")
        duration = f" ({event['duration']:.3f}s)" if name and action != "run" else ""
        log(("test " if name else "package ") + action, target + duration,
            console=visible, error=action == "fail")
        for diagnostic in event["diagnostics"]:
            log("detail", diagnostic, error=True)

    results.on_event = test_progress

    def phase(name, action):
        item = next(p for p in report["phases"] if p["name"] == name)
        start = time.monotonic()
        try:
            log("start", name + ": " + PHASES[name])
            result = action()
            item["outcome"] = "pass"
            return result
        except BaseException as exc:
            item.update(outcome="fail", error=redact(str(exc), secret_values)[-TAIL_LIMIT:])
            raise
        finally:
            item["duration"] = round(time.monotonic() - start, 6)
            log(item["outcome"], f"{name} ({item['duration']:.3f}s)",
                error=item["outcome"] == "fail")

    def interrupted(signum, _frame):
        raise ReadinessError("Interrupted by signal " + str(signum))

    handlers = {sig: signal.signal(sig, interrupted) for sig in (signal.SIGINT, signal.SIGTERM)}
    try:
        progress = ProgressLog(args.output_dir / "readiness.log", secret_values)
        log("info", "Infrakube readiness: isolated API/database/native-engine tests; no lab or cloud resources")
        log("info", "Default console: phases, real-engine scenarios and package results; --verbose prints every test")
        log("info", "Full test progress: " + str(args.output_dir / "readiness.log"))
        log("info", "Framework guide: docs/platform-testing.md")
        def setup():
            nonlocal work
            private_directory(LOCAL)
            work = Path(tempfile.mkdtemp(prefix="run-", dir=LOCAL))
            env = clean_environment(work)
            tools = private_directory(LOCAL / "tools")
            binaries = {"go": executable("go"), "node": executable("node")}
            for name in ("terraform", "tofu"):
                path, version = obtain_engine(name, getattr(args, name),
                                              args.download_engines, env, work, tools)
                binaries[name] = path
                report["tools"][name] = {"path": path, "version": version}
                log("tool", name + " " + version)
            pg = postgres_tools(args.postgres_bin, env)
            for name, path in {**pg, "go": binaries["go"], "node": binaries["node"]}.items():
                report["tools"][name] = {"path": path, "version": checked([path, "--version"]
                    if name != "go" else [path, "version"], env)}
                log("tool", report["tools"][name]["version"])
            return env, binaries, pg

        env, binaries, pg = phase("setup", setup)
        def start_postgres():
            nonlocal cluster
            cluster = Cluster(work, pg, env, secret_values)
            cluster.start()

        phase("postgres", start_postgres)
        phase("go-vet", lambda: checked([binaries["go"], "vet", *PACKAGES], env, args.test_timeout))
        test_env = dict(env, INFRAKUBE_TEST_DATABASE_URL=cluster.dsn,
                        INFRAKUBE_TEST_REAL_ENGINES="1",
                        INFRAKUBE_TEST_TERRAFORM=binaries["terraform"],
                        INFRAKUBE_TEST_TOFU=binaries["tofu"])

        def go_tests():
            try:
                code, _ = command([binaries["go"], "test", "-json", "-race", "-count=1",
                                   *PACKAGES], test_env, args.test_timeout, results.feed)
                if code:
                    raise ReadinessError("Go test exited with status " + str(code))
                results.validate()
                counts = results.counts()
                log("summary", f"Go leaf cases: {counts['pass']} passed, {counts['fail']} failed, "
                    f"{counts['skip']} skipped; {counts['real_engine_leaf_cases']} real-engine cases "
                    f"({counts['entries']} entries including parent groups)")
            except ReadinessError as exc:
                raise ReadinessError(str(exc) + "\n" + results.failure_summary()) from None

        phase("go-test", go_tests)
        phase("node-syntax", lambda: checked([binaries["node"], "--check",
                                             "pkg/platform/web/app.js"], env))
        phase("browser", lambda: checked([binaries["node"], "test/e2e/platform-navigation.mjs"],
                                         env, 300))
    except BaseException as exc:
        report["error"] = redact(str(exc), secret_values)[-TAIL_LIMIT:]
    finally:
        # A second signal must not bypass shutdown of our exact cluster.
        for sig in handlers:
            signal.signal(sig, signal.SIG_IGN)

        def cleanup():
            if cluster:
                cluster.stop()
            if work:
                remove_workspace(work, LOCAL)

        try:
            phase("cleanup", cleanup)
        except BaseException as exc:
            report["cleanup_error"] = redact(str(exc), secret_values)[-TAIL_LIMIT:]
        report["tests"] = results.report_tests()
        report["test_counts"] = results.counts()
        report["go_package_failures"] = (results.package_failures() if next(
            p for p in report["phases"] if p["name"] == "go-test")["outcome"] == "fail" else [])
        report["skipped_count"] = sum(t["outcome"] == "skip" for t in report["tests"])
        report["real_engine_tests"] = sum(t["name"].startswith("TestRealEngine")
                                         and "/" not in t["name"] for t in report["tests"])
        report["real_engine_skipped_count"] = sum(t["name"].startswith("TestRealEngine")
                                                  and t["outcome"] == "skip"
                                                  for t in report["tests"])
        report["outcome"] = ("pass" if all(p["outcome"] == "pass" for p in report["phases"])
                             and not any(key in report for key in ("error", "logging_error")) else "fail")
        if report.get("error"):
            log("error", report["error"], error=True)
        if report.get("cleanup_error"):
            log("error", report["cleanup_error"], error=True)
        log("info", "Reports: " + str(args.output_dir / "report.json") + " and " + str(args.output_dir / "junit.xml"))
        if report.get("logging_error"):
            report["outcome"] = "fail"
        published = False
        try:
            write_reports(args.output_dir, report, secret_values)
            published = True
        except Exception as exc:
            report["outcome"] = "fail"
            message = redact("Report publication failed: " + str(exc), secret_values)
            log("error", message, error=True)
            print(message
                  .encode("ascii", "backslashreplace").decode(), file=sys.stderr)
        finally:
            log("result", "platform-readiness: " + report["outcome"], error=report["outcome"] != "pass")
            if progress:
                try:
                    progress.close()
                except OSError as exc:
                    report["logging_error"] = redact("Progress log close failed: " + str(exc), secret_values)
            for sig, handler in handlers.items():
                signal.signal(sig, handler)
        if report.get("logging_error"):
            report["outcome"] = "fail"
            if published:
                try:
                    write_reports(args.output_dir, report, secret_values)
                except OSError as exc:
                    print(redact("Failed to record logging failure: " + str(exc), secret_values)
                          .encode("ascii", "backslashreplace").decode(), file=sys.stderr)
    if report.get("error") and not progress:
        print(redact(report["error"], secret_values).encode("ascii", "backslashreplace").decode(),
              file=sys.stderr)
    if report.get("logging_error") and not logging_failed:
        print(redact(report["logging_error"], secret_values)
              .encode("ascii", "backslashreplace").decode(), file=sys.stderr)
    if report["outcome"] != "pass":
        print("platform-readiness: fail", file=sys.stderr)
    return 0 if report["outcome"] == "pass" else 1


if __name__ == "__main__":
    sys.exit(main())
