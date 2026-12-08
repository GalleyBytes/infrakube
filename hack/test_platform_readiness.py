import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import signal
import stat
import sys
import tarfile
import tempfile
import unittest
from unittest import mock
import xml.etree.ElementTree as ET
import zipfile


spec = importlib.util.spec_from_file_location(
    "platform_readiness", Path(__file__).with_name("platform-readiness.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)


class PrivateTest(unittest.TestCase):
    def setUp(self):
        # Never use the machine's shared temporary directory.
        root = runner.private_directory(runner.LOCAL)
        self.directory = tempfile.TemporaryDirectory(prefix="unit-", dir=root)
        self.addCleanup(self.directory.cleanup)
        self.root = Path(self.directory.name)


def event(results, action, name=None, **extra):
    value = {"Action": action, "Package": "example/platform", **extra}
    if name:
        value["Test"] = name
    results.feed(json.dumps(value))


def passing_readiness(results):
    for engine in ("terraform", "tofu"):
        name = "TestRealEngineReadiness/" + engine
        event(results, "pass", name + "/lifecycle")
        event(results, "pass", name, Elapsed=1.5 if engine == "terraform" else 2)
    event(results, "pass", "TestRealEngineReadiness", Elapsed=3.5)
    event(results, "pass", Elapsed=4)


class ParsingTests(unittest.TestCase):
    def test_progress_projects_lifecycle_events_not_raw_test_output_and_counts_leaf_cases(self):
        notices = []
        results = runner.GoResults(on_event=notices.append)
        event(results, "run", "TestRealEngineReadiness/terraform/lifecycle")
        event(results, "output", "TestRealEngineReadiness/terraform/lifecycle",
              Output='fixture-private {"raw":"plan"}\n')
        passing_readiness(results)
        event(results, "pass", "TestUnit")
        counts = results.counts()
        self.assertEqual(counts["entries"], 6)
        self.assertEqual(counts["leaf_cases"], 3)
        self.assertEqual(counts["real_engine_leaf_cases"], 2)
        self.assertEqual(counts["pass"], 3)
        self.assertEqual(notices[0]["action"], "run")
        self.assertEqual(notices[-1]["name"], "TestUnit")
        self.assertNotIn("fixture-private", json.dumps(notices))
        self.assertNotIn('"Output"', json.dumps(notices))

    def test_test_names_outcomes_and_durations(self):
        results = runner.GoResults()
        event(results, "run", "TestRealEngineReadiness")
        passing_readiness(results)
        event(results, "skip", "TestOptional", Elapsed=0)
        event(results, "pass", Elapsed=4)
        results.validate()
        self.assertEqual(len(results.tests), 6)
        test = results.tests[("example/platform", "TestRealEngineReadiness/terraform")]
        self.assertEqual(test["duration"], 1.5)
        self.assertEqual(test["outcome"], "pass")

    def test_real_tests_must_exist_complete_and_not_skip_even_subtests(self):
        for scenario in ("absent", "skip", "fail", "incomplete", "subtest-only", "skipped-child"):
            with self.subTest(scenario=scenario):
                results = runner.GoResults()
                if scenario == "subtest-only":
                    event(results, "pass", "TestRealEngineLifecycle/tofu")
                elif scenario != "absent":
                    action = {"incomplete": "run", "skipped-child": "pass"}.get(scenario, scenario)
                    event(results, action, "TestRealEngineLifecycle")
                    if scenario == "skipped-child":
                        event(results, "skip", "TestRealEngineLifecycle/tofu")
                event(results, "pass")
                with self.assertRaises(runner.ReadinessError):
                    results.validate()

    def test_malformed_incomplete_and_package_failures_rejected(self):
        for bad in ("json", "duration", "package", "unfinished"):
            with self.subTest(bad=bad):
                results = runner.GoResults()
                passing_readiness(results)
                if bad == "json":
                    results.feed("{invalid")
                elif bad == "duration":
                    event(results, "pass", "TestOther", Elapsed="unknown")
                elif bad == "package":
                    event(results, "fail")
                else:
                    event(results, "run", "TestOther")
                with self.assertRaises(runner.ReadinessError):
                    results.validate()

    def test_both_engine_subtrees_must_exist_and_pass_in_the_same_package(self):
        for engine in ("terraform", "tofu"):
            for state in ("absent", "skip", "fail", "incomplete", "empty", "skipped-descendant", "other-package"):
                with self.subTest(engine=engine, state=state):
                    results = runner.GoResults()
                    event(results, "pass", "TestRealEngineReadiness")
                    for branch in ("terraform", "tofu"):
                        name = "TestRealEngineReadiness/" + branch
                        if branch != engine:
                            event(results, "pass", name)
                            event(results, "pass", name + "/lifecycle")
                        elif state == "other-package":
                            results.feed(json.dumps({"Action": "pass", "Test": name, "Package": "other"}))
                        elif state != "absent":
                            action = {"incomplete": "run", "empty": "pass", "skipped-descendant": "pass"}.get(state, state)
                            event(results, action, name)
                            if state == "skipped-descendant":
                                event(results, "skip", name + "/recovery")
                    event(results, "pass")
                    with self.assertRaises(runner.ReadinessError):
                        results.validate()

    def test_successful_unrelated_real_engine_test_does_not_replace_readiness_root(self):
        results = runner.GoResults()
        event(results, "pass", "TestRealEngineOther")
        event(results, "pass", "TestRealEngineOther/terraform")
        event(results, "pass", "TestRealEngineOther/tofu")
        event(results, "pass")
        with self.assertRaisesRegex(runner.ReadinessError, "Missing TestRealEngineReadiness"):
            results.validate()

    def test_failed_test_diagnostics_survive_later_passing_output_without_private_payloads(self):
        password = "generated-password"
        dsn = "postgresql://readiness:" + password + "@127.0.0.1/readiness"
        results = runner.GoResults([password, dsn])
        event(results, "output", "TestEarlyFailure",
              Output="    engine_test.go:42: recovery artifact collision: unique constraint\n"
              '    engine_test.go:43: private JSON: {"ciphertext":"private-fixture"}\n'
              '    "value": "private-multiline-fixture"\n'
              "    engine_test.go:44: database " + dsn + " password=" + password + "\n"
              "    engine_test.go:45: ciphertext=" + "Z" * 100 + "\n")
        event(results, "fail", "TestEarlyFailure")
        for _ in range(100):
            event(results, "output", "TestPassing", Output="    passing_test.go:1: passing private log\n" * 100)
        event(results, "pass", "TestPassing")
        tests = results.report_tests()
        text = json.dumps(tests) + results.failure_summary()
        self.assertIn("recovery artifact collision: unique constraint", text)
        self.assertIn("TestEarlyFailure", results.failure_summary())
        self.assertNotIn("diagnostics", next(t for t in tests if t["name"] == "TestPassing"))
        for private in (password, dsn, "private-fixture", "private-multiline-fixture",
                        "Z" * 100, "passing private log", '"Action"'):
            self.assertNotIn(private, text)

    def test_diagnostics_have_per_test_and_total_bounds_preserving_first_error(self):
        results = runner.GoResults()
        for i in range(40):
            name = "TestFailure" + str(i)
            event(results, "output", name, Output="failure_test.go:1: first useful error\n")
            for _ in range(20):
                event(results, "output", name, Output="failure_test.go:2: " + "many words " * 200)
            event(results, "fail", name)
        tests = results.report_tests()
        self.assertTrue(tests[0]["diagnostics"][0].endswith("first useful error"))
        self.assertLessEqual(results._diagnostic_size, runner.TOTAL_DIAGNOSTIC_LIMIT)
        for test in tests:
            self.assertLessEqual(sum(len(line) + 1 for line in test["diagnostics"]),
                                 runner.TEST_DIAGNOSTIC_LIMIT + 1)

    def test_package_compile_diagnostics_are_projected_not_raw_json(self):
        results = runner.GoResults()
        results.feed("pkg/engine.go:13: undefined: missingFunction")
        results.feed('{"not":"a go event", "private":"fixture"}')
        event(results, "output", Output='engine_test.go:12: bad payload {"private":"fixture"}\n')
        event(results, "fail")
        summary = results.failure_summary()
        self.assertIn("undefined: missingFunction", summary)
        self.assertIn("engine_test.go:12: bad payload", summary)
        self.assertNotIn('"private"', summary)
        self.assertNotIn('"Action"', summary)


class IsolationTests(PrivateTest):
    def test_environment_removes_credentials_and_automation_but_keeps_build_inputs(self):
        source = {
            "PATH": "/usr/bin", "GOCACHE": "/build/cache", "CGO_ENABLED": "1",
            "AWS_ACCESS_KEY_ID": "private", "AWS_PROFILE": "production",
            "AZURE_CLIENT_SECRET": "private", "GOOGLE_APPLICATION_CREDENTIALS": "/private",
            "KUBECONFIG": "/private", "PGHOST": "production", "PGPASSWORD": "private",
            "DATABASE_URL": "production", "INFRAKUBE_TEST_DATABASE_URL": "production",
            "INFRAKUBE_TEST_REAL_ENGINES": "0", "TF_TOKEN_app_terraform_io": "private",
            "TF_CLI_CONFIG_FILE": "/private", "TF_CLI_ARGS": "-destroy",
            "TF_VAR_password": "private", "TOFU_CLI_ARGS": "-destroy",
            "NODE_OPTIONS": "--require=/private", "GOFLAGS": "-run=Nothing",
            "GOENV": "/private", "GOWORK": "/private", "GITHUB_TOKEN": "private",
            "SSH_AUTH_SOCK": "/private", "PLAYWRIGHT_MODULE_PATH": "/private/code",
            "PLAYWRIGHT_BROWSERS_PATH": str(self.root / "browser-data"),
        }
        env = runner.clean_environment(self.root, source)
        self.assertEqual(env["GOCACHE"], "/build/cache")
        self.assertEqual(env["CGO_ENABLED"], "1")
        self.assertEqual(env["GOFLAGS"], "")
        self.assertEqual(env["GOENV"], "off")
        self.assertEqual(env["GOWORK"], "off")
        for key in source.keys() - {"PATH", "GOCACHE", "CGO_ENABLED", "GOFLAGS",
                                    "GOENV", "GOWORK", "PLAYWRIGHT_BROWSERS_PATH"}:
            self.assertNotIn(key, env)
        self.assertEqual(Path(env["HOME"]).parent, self.root)

    def test_cluster_uses_scram_loopback_no_unix_socket_and_private_password_file(self):
        secrets_seen = []
        tools = {name: "/tools/" + name for name in ("initdb", "pg_ctl", "psql")}
        cluster = runner.Cluster(self.root, tools, {}, secrets_seen)
        calls = []

        def fake_checked(argv, env, *args):
            calls.append((list(map(str, argv)), env))
            if argv[0].endswith("initdb"):
                password_file = self.root / "pg-password"
                self.assertEqual(password_file.stat().st_mode & 0o777, 0o600)
                self.assertIn(password_file.read_text().strip(), secrets_seen)
                cluster.data.mkdir()
            return ""

        with mock.patch.object(runner, "checked", side_effect=fake_checked):
            cluster.start()
        self.assertFalse((self.root / "pg-password").exists())
        init_args = calls[0][0]
        self.assertIn("--auth-local=scram-sha-256", init_args)
        self.assertIn("--auth-host=scram-sha-256", init_args)
        config = (cluster.data / "postgresql.conf").read_text()
        self.assertIn("listen_addresses = '127.0.0.1'", config)
        self.assertIn("unix_socket_directories = ''", config)
        self.assertNotIn("trust", config)
        self.assertNotIn(cluster.password, " ".join(arg for call, _ in calls for arg in call))
        self.assertNotIn("PGPASSWORD", calls[0][1])
        self.assertIn("PGPASSWORD", calls[-1][1])

    def test_cleanup_rejects_non_owned_paths_and_symlinks(self):
        owned = self.root / "run-owned"
        owned.mkdir()
        other = self.root / "other"
        other.mkdir()
        link = self.root / "run-link"
        link.symlink_to(other, target_is_directory=True)
        for path in (self.root, other, link, Path("/")):
            with self.subTest(path=path), self.assertRaises(runner.ReadinessError):
                runner.remove_workspace(path, self.root)
        runner.remove_workspace(owned, self.root)
        self.assertFalse(owned.exists())
        self.assertTrue(other.exists())

    def test_failed_shutdown_is_not_silently_ignored(self):
        cluster = runner.Cluster(self.root, {"pg_ctl": "/tools/pg_ctl"}, {}, [])
        cluster.attempted_start = True
        cluster.data.mkdir()
        (cluster.data / "postmaster.pid").write_text("12345")
        with mock.patch.object(runner, "command", return_value=(1, "failed")) as command:
            with self.assertRaises(runner.ReadinessError):
                cluster.stop()
        self.assertIn(str(cluster.data), command.call_args.args[0])

    def test_command_bounds_output_and_kills_its_group_on_timeout(self):
        with mock.patch.object(runner.subprocess, "Popen", wraps=runner.subprocess.Popen) as popen:
            code, output = runner.command(
                [sys.executable, "-c", "print('x' * 200000)"], dict(os.environ), 10)
            self.assertIs(popen.call_args.kwargs["start_new_session"], True)
        self.assertEqual(code, 0)
        self.assertEqual(len(output), runner.TAIL_LIMIT)
        original = runner.kill_group
        with mock.patch.object(runner, "kill_group", wraps=original) as kill:
            with self.assertRaisesRegex(runner.ReadinessError, "timed out"):
                runner.command([sys.executable, "-c", "import time; time.sleep(20)"],
                               dict(os.environ), 0.1)
            self.assertEqual(kill.call_count, 1)
            self.assertIsNotNone(kill.call_args.args[0].poll())

    def test_process_group_cleanup_targets_only_the_supplied_command_group(self):
        process = mock.Mock(pid=123456)
        with mock.patch.object(runner.os, "killpg") as killpg:
            runner.kill_group(process)
            killpg.assert_called_once_with(123456, signal.SIGKILL)
        with mock.patch.object(runner.os, "killpg", side_effect=ProcessLookupError):
            runner.kill_group(process)


class DownloadTests(PrivateTest):
    def test_checksums_require_exact_unique_filename(self):
        digest = "a" * 64
        self.assertEqual(runner.checksum(digest + " *engine.zip\n", "engine.zip"), digest)
        for text in (digest + " other.zip", "abc engine.zip",
                     (digest + " engine.zip\n") * 2):
            with self.assertRaises(runner.ReadinessError):
                runner.checksum(text, "engine.zip")

    def test_only_trusted_https_redirects_allowed(self):
        for url in ("http://github.com/x", "https://evil.test/x",
                    "https://github.com.evil.test/x", "https://github.com:444/x",
                    "https://user:password@github.com/x", "file:///private"):
            with self.subTest(url=url), self.assertRaises(runner.ReadinessError):
                runner.check_url(url)
        for host in runner.HOSTS:
            runner.check_url("https://" + host + "/release")
        handler = runner.TrustedRedirects()
        with self.assertRaises(runner.ReadinessError):
            handler.redirect_request(None, None, 302, "", {}, "https://evil.test")

    def test_zip_extracts_only_executable_and_rejects_symlink(self):
        archive = self.root / "engine.zip"
        with zipfile.ZipFile(archive, "w") as out:
            out.writestr("../../escaped", "do not extract")
            out.writestr("terraform", "executable-data")
        target = self.root / "terraform"
        runner.extract_executable(archive, target, "terraform")
        self.assertEqual(target.read_text(), "executable-data")
        self.assertEqual(target.stat().st_mode & 0o777, 0o700)
        self.assertFalse((self.root.parent / "escaped").exists())
        with zipfile.ZipFile(archive, "w") as out:
            link = zipfile.ZipInfo("terraform")
            link.external_attr = (stat.S_IFLNK | 0o777) << 16
            out.writestr(link, "/private")
        with self.assertRaises(runner.ReadinessError):
            runner.extract_executable(archive, self.root / "link", "terraform")

    def test_tar_extracts_only_regular_executable(self):
        archive = self.root / "engine.tar.gz"
        with tarfile.open(archive, "w:gz") as out:
            member = tarfile.TarInfo("tofu")
            member.size = 4
            out.addfile(member, io.BytesIO(b"tofu"))
            bad = tarfile.TarInfo("../not-extracted")
            bad.type = tarfile.SYMTYPE
            bad.linkname = "/private"
            out.addfile(bad)
        target = self.root / "tofu"
        runner.extract_executable(archive, target, "tofu")
        self.assertEqual(target.read_bytes(), b"tofu")
        with tarfile.open(archive, "w:gz") as out:
            bad.name = "tofu"
            out.addfile(bad)
        with self.assertRaises(runner.ReadinessError):
            runner.extract_executable(archive, self.root / "bad", "tofu")

    def test_missing_engine_requires_explicit_download_consent(self):
        with mock.patch.dict(os.environ, {}, clear=True), \
                mock.patch.object(runner.shutil, "which", return_value=None), \
                mock.patch.object(runner, "download") as download:
            with self.assertRaisesRegex(runner.ReadinessError, "--download-engines"):
                runner.obtain_engine("tofu", None, False, {}, self.root, self.root / "tools")
            download.assert_not_called()

    def test_checksum_mismatch_never_extracts_or_executes(self):
        def fake_download(url, path, limit):
            if url.endswith("SHA256SUMS"):
                path.write_text("0" * 64 + "  tofu_1.13.11_linux_amd64.tar.gz\n")
            else:
                path.write_bytes(b"corrupted")

        with mock.patch.dict(os.environ, {}, clear=True), \
                mock.patch.object(runner.shutil, "which", return_value=None), \
                mock.patch.object(runner.platform, "system", return_value="Linux"), \
                mock.patch.object(runner.platform, "machine", return_value="x86_64"), \
                mock.patch.object(runner, "download", side_effect=fake_download), \
                mock.patch.object(runner, "extract_executable") as extract, \
                mock.patch.object(runner, "engine_version") as version:
            with self.assertRaisesRegex(runner.ReadinessError, "checksum mismatch"):
                runner.obtain_engine("tofu", None, True, {}, self.root, self.root / "tools")
            extract.assert_not_called()
            version.assert_not_called()

    def test_downloaded_engine_must_match_runtime_pin(self):
        with mock.patch.object(runner, "checked", return_value='{"terraform_version":"1.12.2"}'):
            self.assertEqual(runner.engine_version("/tools/terraform", "terraform", {}), "1.12.2")
            with self.assertRaises(runner.ReadinessError):
                runner.engine_version("/tools/terraform", "terraform", {}, "1.17.3")


class ReportTests(PrivateTest):
    def test_redaction_applies_to_entire_json_and_junit_and_xml_is_valid(self):
        password = "generated-password"
        dsn = "postgresql://readiness:" + password + "@127.0.0.1:1234/readiness"
        report = {"outcome": "fail", "tools": {}, "phases": [
            {"name": "setup", "outcome": "fail", "duration": 0.1,
             "error": password + " " + dsn + " \x00 <diagnostic>"}],
            "tests": [{"package": "example", "name": "Test/" + password,
                       "outcome": "skip", "duration": 0.0},
                      {"package": "example", "name": "TestFailure",
                       "outcome": "fail", "duration": 0.2,
                       "diagnostics": ["test.go:1: useful failure " + password]}]}
        runner.write_reports(self.root, report, [password, dsn])
        for name in ("report.json", "junit.xml"):
            data = (self.root / name).read_text()
            self.assertNotIn(password, data)
            self.assertNotIn(dsn, data)
            self.assertTrue(data.isascii())
            self.assertEqual((self.root / name).stat().st_mode & 0o777, 0o600)
        self.assertEqual(json.loads((self.root / "report.json").read_text())["outcome"], "fail")
        suite = ET.parse(self.root / "junit.xml").getroot()
        self.assertEqual(suite.get("failures"), "2")
        self.assertEqual(suite.get("skipped"), "1")
        self.assertIn("useful failure", suite.findall("testcase")[-1].find("failure").text)


class ProgressLogTests(PrivateTest):
    def test_private_live_log_flushes_redacts_dynamic_credentials_and_matches_console(self):
        path = self.root / "readiness.log"
        secrets_seen = []
        with contextlib.redirect_stdout(io.StringIO()) as console:
            log = runner.ProgressLog(path, secrets_seen)
            self.addCleanup(log.close)
            log.emit("start", "setup")
            secrets_seen.append("generated-password")
            log.emit("info", "generated-password postgresql://readiness:other@127.0.0.1/db caf\u00e9")
            contents = path.read_text()
            self.assertEqual(contents, console.getvalue())
            self.assertIn("START setup", contents)
            self.assertIn("[REDACTED]", contents)
            self.assertIn("[REDACTED_DATABASE_URL]", contents)
            self.assertNotIn("generated-password", contents)
            self.assertNotIn("postgresql://", contents)
            self.assertTrue(contents.isascii())
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            log.emit("test pass", "file-only case", console=False)
            self.assertIn("file-only case", path.read_text())
            self.assertNotIn("file-only case", console.getvalue())

    def test_log_rejects_symlink_without_overwriting_its_target(self):
        target = self.root / "keep"
        target.write_text("unchanged")
        link = self.root / "readiness.log"
        link.symlink_to(target)
        with self.assertRaises(OSError):
            runner.ProgressLog(link, [])
        self.assertEqual(target.read_text(), "unchanged")


class MainTests(PrivateTest):
    def run_main(self, failure=None, real_action="pass", verbose=False):
        local = self.root / "state"
        output = self.root / "reports"
        fake_cluster = mock.Mock(dsn="postgresql://readiness:generated-password@127.0.0.1/db")

        def cluster_factory(work, pg, env, values):
            values.extend(["generated-password", fake_cluster.dsn])
            if failure == "startup":
                fake_cluster.start.side_effect = runner.ReadinessError("startup generated-password")
            if failure == "signal":
                fake_cluster.start.side_effect = runner.ReadinessError(
                    "Interrupted by signal " + str(signal.SIGTERM))
            if failure == "cleanup":
                fake_cluster.stop.side_effect = runner.ReadinessError("shutdown failed")
            return fake_cluster

        def fake_checked(argv, *args):
            if failure == "vet" and argv[1] == "vet":
                raise runner.ReadinessError("vet failed")
            return "version"

        def fake_command(argv, env, timeout, on_line):
            self.assertEqual(argv[1:], ["test", "-json", "-race", "-count=1", *runner.PACKAGES])
            self.assertEqual(env["INFRAKUBE_TEST_REAL_ENGINES"], "1")
            for name in ("TERRAFORM", "TOFU"):
                self.assertTrue(Path(env["INFRAKUBE_TEST_" + name]).is_absolute())
            if failure != "logging":
                self.assertIn("START go-test", (output / "readiness.log").read_text())
            if real_action:
                names = ["TestRealEngineReadiness", "TestRealEngineReadiness/terraform",
                         "TestRealEngineReadiness/tofu"]
                if real_action == "pass":
                    names.extend(name + "/lifecycle" for name in names[1:3])
                for name in names:
                    on_line(json.dumps({"Action": real_action, "Package": "example/platform",
                                        "Test": name, "Elapsed": 0.5}))
            for action in ("run", "pass"):
                on_line(json.dumps({"Action": action, "Package": "example/platform",
                                    "Test": "TestUnitDetails", "Elapsed": 0.1}))
            if failure == "go":
                on_line(json.dumps({"Action": "output", "Package": "example/platform",
                                    "Test": "TestEarlyFailure",
                                    "Output": "    engine_test.go:99: recovery artifact collision\n"
                                    '    engine_test.go:100: private JSON: {"ciphertext":"fixture-private"}\n'
                                    "    engine_test.go:101: database " + fake_cluster.dsn + "\n"}))
                on_line(json.dumps({"Action": "fail", "Package": "example/platform",
                                    "Test": "TestEarlyFailure", "Elapsed": 0.1}))
                on_line(json.dumps({"Action": "fail", "Package": "example/platform"}))
                return 1, '{"Action":"output","Output":"never-print-raw-private-json"}'
            on_line(json.dumps({"Action": "pass", "Package": "example/platform"}))
            return 0, ""

        def fake_engine(name, *args):
            if failure == "setup":
                raise runner.ReadinessError("missing tool")
            return "/tools/" + name, "1.17.3"

        with contextlib.ExitStack() as stack:
            stack.enter_context(mock.patch.object(runner, "LOCAL", local))
            stack.enter_context(mock.patch.object(runner, "executable", side_effect=lambda x: "/tools/" + str(x)))
            stack.enter_context(mock.patch.object(runner, "obtain_engine", side_effect=fake_engine))
            stack.enter_context(mock.patch.object(runner, "postgres_tools", return_value={"psql": "/tools/psql"}))
            stack.enter_context(mock.patch.object(runner, "checked", side_effect=fake_checked))
            stack.enter_context(mock.patch.object(runner, "command", side_effect=fake_command))
            stack.enter_context(mock.patch.object(runner, "Cluster", side_effect=cluster_factory))
            console = stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            errors = stack.enter_context(contextlib.redirect_stderr(io.StringIO()))
            status = runner.main(["--output-dir", str(output), *(["--verbose"] if verbose else [])])
        self.log_contents = (output / "readiness.log").read_text()
        self.console_text = console.getvalue()
        self.assertEqual((output / "readiness.log").stat().st_mode & 0o777, 0o600)
        self.assertNotIn("generated-password", console.getvalue() + errors.getvalue())
        self.assertNotIn("generated-password", self.log_contents)
        if failure == "go":
            for secret in ("fixture-private", "never-print-raw-private-json", '"Action"'):
                self.assertNotIn(secret, console.getvalue() + errors.getvalue())
                self.assertNotIn(secret, (output / "report.json").read_text())
                self.assertNotIn(secret, (output / "junit.xml").read_text())
                self.assertNotIn(secret, self.log_contents)
            self.assertIn("TestEarlyFailure", errors.getvalue())
            self.assertIn("recovery artifact collision", errors.getvalue())
        self.assertFalse(list(local.glob("run-*")) and failure != "cleanup")
        return status, json.loads((output / "report.json").read_text()), fake_cluster

    def test_success_reports_real_tests_and_cleans_owned_workspace(self):
        status, report, cluster = self.run_main()
        self.assertEqual(status, 0)
        self.assertEqual(report["outcome"], "pass")
        self.assertEqual(report["real_engine_tests"], 1)
        self.assertEqual(report["real_engine_skipped_count"], 0)
        self.assertEqual(report["tests"][0]["duration"], 0.5)
        cluster.stop.assert_called_once()

    def test_default_console_is_concise_but_verbose_and_log_list_individual_tests(self):
        status, _, _ = self.run_main()
        self.assertEqual(status, 0)
        self.assertIn("TEST RUN example/platform :: TestUnitDetails", self.log_contents)
        self.assertIn("TEST PASS example/platform :: TestUnitDetails", self.log_contents)
        self.assertNotIn("TestUnitDetails", self.console_text)
        self.assertIn("START go-test", self.console_text)
        self.assertIn("PASS cleanup", self.console_text)
        self.assertIn("RESULT platform-readiness: pass", self.log_contents)
        self.assertEqual(self.run_main(verbose=True)[0], 0)
        self.assertIn("TEST PASS example/platform :: TestUnitDetails", self.console_text)

    def test_logging_failure_fails_gate_without_skipping_database_cleanup(self):
        original = runner.ProgressLog.emit

        def fail_after_database_created(log, status, message, **kwargs):
            if status == "start" and message.startswith("go-vet:"):
                raise OSError("fixture disk full")
            return original(log, status, message, **kwargs)

        with mock.patch.object(runner.ProgressLog, "emit", fail_after_database_created):
            status, report, cluster = self.run_main(failure="logging")
        self.assertEqual(status, 1)
        self.assertEqual(report["outcome"], "fail")
        self.assertIn("fixture disk full", report["logging_error"])
        self.assertEqual(next(p for p in report["phases"] if p["name"] == "go-test")["outcome"], "pass")
        cluster.stop.assert_called_once()

    def test_setup_startup_signal_vet_and_cleanup_errors_fail_with_reports(self):
        for failure in ("setup", "startup", "signal", "vet", "cleanup"):
            with self.subTest(failure=failure):
                status, report, cluster = self.run_main(failure)
                self.assertEqual(status, 1)
                self.assertEqual(report["outcome"], "fail")
                phase = {"startup": "postgres", "signal": "postgres", "vet": "go-vet"}.get(failure, failure)
                self.assertEqual(next(p for p in report["phases"] if p["name"] == phase)["outcome"], "fail")
                if failure != "setup":
                    cluster.stop.assert_called_once()

    def test_missing_or_skipped_real_tests_fail_even_when_go_returns_zero(self):
        for action in (None, "skip"):
            with self.subTest(action=action):
                status, report, _ = self.run_main(real_action=action)
                self.assertEqual(status, 1)
                self.assertEqual(next(p for p in report["phases"] if p["name"] == "go-test")["outcome"], "fail")
                self.assertEqual(report["skipped_count"], 3 * int(action == "skip"))

    def test_nonzero_go_failure_retains_projected_per_test_diagnostics_not_command_tail(self):
        status, report, cluster = self.run_main(failure="go")
        self.assertEqual(status, 1)
        test = next(t for t in report["tests"] if t["name"] == "TestEarlyFailure")
        self.assertEqual(test["outcome"], "fail")
        self.assertIn("recovery artifact collision", test["diagnostics"][0])
        cluster.stop.assert_called_once()


if __name__ == "__main__":
    unittest.main()
