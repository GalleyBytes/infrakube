#!/usr/bin/env python3
"""Verify an owned local lab backup without changing the live database or state."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import uuid

ROOT = Path(__file__).resolve().parents[2]
LOCAL = ROOT / ".local/platform"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backup", type=Path, help="Complete backup directory under .local/platform")
    args = parser.parse_args()
    backup = args.backup.resolve()
    if not backup.is_relative_to(LOCAL.resolve()):
        raise RuntimeError("Only a private backup within this lab is eligible.")
    if not json.loads((LOCAL / "lab-mode.json").read_text()).get("hostDatabase"):
        raise RuntimeError("This disposable-database verification harness requires native host database mode.")
    manifest = json.loads((backup / "complete.json").read_text())
    if manifest["metadata"] != "metadata.sql" or manifest["metadata"] not in manifest["files"]:
        raise RuntimeError("Missing complete metadata checkpoint.")
    for name, expected in manifest["files"].items():
        if Path(name).name != name or hashlib.sha256((backup / name).read_bytes()).hexdigest() != expected:
            raise RuntimeError("Backup file hash verification failed.")
    archives = [backup / name for name in manifest["files"] if name.endswith(".ikstate")]
    if not archives or len(archives) != manifest["stacks"]:
        raise RuntimeError("Native state archive count differs from the checkpoint.")
    creds = json.loads((LOCAL / "credentials.json").read_text())
    env = dict(os.environ, INFRAKUBE_ARTIFACT_KEY=creds["artifactKey"])
    restored = []
    with tempfile.TemporaryDirectory(prefix="restore-check-", dir=LOCAL) as temporary:
        for archive in archives:
            destination = Path(temporary) / archive.stem
            with archive.open("rb") as stream:
                subprocess.run([ROOT / "bin/infrakube-platform", "restore-state", "--directory", destination],
                               stdin=stream, env=env, check=True, timeout=30)
            state = json.loads((destination / "terraform.tfstate").read_text())
            expected_types = {"kubernetes_config_map_v1", "kubernetes_deployment_v1", "kubernetes_service_v1"}
            if len(state["resources"]) != 3 or {item["type"] for item in state["resources"]} != expected_types:
                raise RuntimeError("Restored local Redis resources differ from the expected catalog.")
            if any(path.stat().st_mode & 0o077 for path in destination.iterdir() if path.is_file()):
                raise RuntimeError("Restored state file permissions are unsafe.")
            restored.append({"archive": archive.name, "resources": len(state["resources"]), "serial": state["serial"]})
    database = "ik_restore_" + uuid.uuid4().hex[:12]
    admin = ["psql", "-h", "127.0.0.1", "-p", "15432", "-U", "infrakube_admin",
             "-d", "postgres", "-wX", "-v", "ON_ERROR_STOP=1"]
    admin_env = dict(os.environ, PGPASSWORD=creds["databaseAdmin"], PGCONNECT_TIMEOUT="5")
    subprocess.run(admin + ["-c", f"CREATE DATABASE {database} OWNER infrakube ALLOW_CONNECTIONS false"],
                   env=admin_env, check=True, stdout=subprocess.DEVNULL, timeout=15)
    try:
        subprocess.run(admin + ["-c", f"REVOKE CONNECT ON DATABASE {database} FROM PUBLIC",
                                "-c", f"ALTER DATABASE {database} ALLOW_CONNECTIONS true"],
                       env=admin_env, check=True, stdout=subprocess.DEVNULL, timeout=15)
        owner_env = dict(env, PGPASSWORD=creds["database"], PGCONNECT_TIMEOUT="5",
                         INFRAKUBE_DATABASE_URL=f"postgres://infrakube:{creds['database']}@127.0.0.1:15432/{database}?sslmode=disable")
        client = ["psql", "-h", "127.0.0.1", "-p", "15432", "-U", "infrakube",
                  "-d", database, "-wX", "-v", "ON_ERROR_STOP=1"]
        with (backup / manifest["metadata"]).open("rb") as stream:
            subprocess.run(client, env=owner_env, stdin=stream, check=True,
                           stdout=subprocess.DEVNULL, timeout=60)
        subprocess.run(["go", "run", "./test/e2e/platform-restore", f"--stacks={manifest['stacks']}"],
                       cwd=ROOT, env=owner_env, check=True, timeout=120)
        denied = subprocess.run(client + ["-c", "BEGIN; DELETE FROM platform_audit; ROLLBACK;"],
                                env=owner_env, capture_output=True, text=True, timeout=15)
        if denied.returncode == 0 or "append" not in denied.stderr.lower():
            raise RuntimeError("Restored audit immutability was not enforced.")
    finally:
        subprocess.run(admin + ["-c", f"DROP DATABASE {database}"],
                       env=admin_env, check=True, stdout=subprocess.DEVNULL, timeout=15)
    report = LOCAL / ("restore-verification-" + uuid.uuid4().hex[:12] + ".json")
    descriptor = os.open(report, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
    with os.fdopen(descriptor, "w") as stream:
        json.dump({"backup": str(backup.relative_to(ROOT)), "fileHashesVerified": True,
                   "nativeStateRestores": restored, "savedPlanAuthenticationAndDigestsVerified": True,
                   "restoredAuditImmutable": True, "temporaryDatabaseDropped": True,
                   "temporaryPlaintextStateRemoved": True}, stream, indent=2)
    print("Backup/restore verification:", report.relative_to(ROOT))


if __name__ == "__main__":
    main()
