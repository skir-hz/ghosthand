"""Exercise the standalone job protocol in a private Linux home, across fresh shell or OpenSSH sessions."""

import json
import os
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from uuid import uuid4


def exercise(home: Path, source: str) -> None:
    project = home / "workspace with spaces"
    project.mkdir()
    job_id = uuid4().hex
    helper = "umask 027 && python3 -I -c " + shlex.quote(source)

    launcher = ["/bin/sh", "-c"]
    if sshd := shutil.which("sshd"):
        for key in ("client", "host"):
            subprocess.run(
                ["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(home / key)],
                check=True,
            )
        config = home / "sshd_config"
        config.write_text(
            f"HostKey {home}/host\nAuthorizedKeysFile {home}/client.pub\nPasswordAuthentication no\nStrictModes no\nSetEnv HOME={home}\n"
        )
        hosts = home / "known_hosts"
        hosts.write_text("localhost " + (home / "host.pub").read_text())
        # inetd mode connects only to the client pipes, without a listening port.
        launcher = [
            "ssh",
            "-F",
            "/dev/null",
            "-o",
            "BatchMode=yes",
            "-o",
            "IdentitiesOnly=yes",
            "-o",
            "IdentityAgent=none",
            "-o",
            "StrictHostKeyChecking=yes",
            "-o",
            f"UserKnownHostsFile={hosts}",
            "-i",
            str(home / "client"),
            "-o",
            "ProxyCommand=" + shlex.join([sshd, "-i", "-f", str(config)]),
            "localhost",
        ]
        helper = 'test "$HOME" = ' + shlex.quote(str(home)) + " && " + helper

    def call(action: str, **fields):
        request = {
            "action": action,
            "job_id": job_id,
            "root": str(project),
            "cwd": str(project),
        }
        request.update(fields)
        process = subprocess.run(
            [*launcher, helper],
            input=json.dumps(request),
            text=True,
            capture_output=True,
            env={**os.environ, "HOME": str(home)},
            timeout=7,
            check=False,
        )
        assert process.returncode == 0, process.stderr
        return json.loads(process.stdout)

    def wait_for(state: str):
        until = time.monotonic() + 5
        while time.monotonic() < until:
            result = call("status")
            if result["state"] == state:
                return result
            time.sleep(0.05)
        raise AssertionError(f"Job did not reach {state}")

    assert call("status") == {"error": "JOB_NOT_FOUND"}
    # Listing / pruning on a non-existent store returns empty without creating ~/.ghosthand-jobs.
    assert call("list") == {"jobs": [], "truncated": False, "total_jobs": 0}
    assert call("prune") == {
        "pruned_job_ids": [],
        "pruned_count": 0,
        "kept_count": 0,
        "running_count": 0,
        "freed_bytes": 0,
    }
    assert not (home / ".ghosthand-jobs").exists()
    first = call(
        "start",
        command="cat; umask; pwd; grep -qa GHOSTHAND_COMMAND /proc/$$/cmdline && ! grep -qa 'seq 120' /proc/$$/cmdline"
        ' && [ "${GHOSTHAND_COMMAND-unset}" = unset ] && echo started;'
        " for i in $(seq 120); do [ -f done ] && break; sleep .05; done; exit 17",
    )
    assert first["state"] == "running"
    log = Path(call("status")["log_path"])
    # The job gets the umask of the login, while its files stay private.
    assert log.read_text() == f"0027\n{project}\nstarted\n"
    for item in [
        log,
        log.parent / "state",
        log.parent,
        log.parent.parent,
        log.parent.parent.parent,
    ]:
        assert stat.S_IMODE(item.stat().st_mode) == (0o700 if item.is_dir() else 0o600)
    assert call("status", root=str(home)) == {"error": "JOB_NOT_FOUND"}
    (project / "done").touch()
    result = wait_for("exited")
    assert result["exit_code"] == 17 and result["duration_ms"] >= 0
    assert call("kill")["state"] == "exited"

    job_id = uuid4().hex
    call("start", command="trap '' TERM; echo ready; exec sleep 20")
    directory = Path(call("status")["log_path"]).parent
    state = directory / "state"
    original = state.read_text()
    wrong = json.loads(original)
    wrong["leader"][0] = os.getpid()
    state.write_text(json.dumps(wrong))
    assert call("kill")["state"] == "lost" and not (directory / "stop").exists()
    state.write_text(original)
    result = call("kill")
    assert result["state"] == "killed" and result["exit_code"] == -9
    assert result["duration_ms"] >= 1000
    assert call("status")["state"] == "killed"

    # Change the identity only after witnessing TERM. Escalation must refuse KILL.
    job_id = uuid4().hex
    call(
        "start",
        command="trap 'touch term' TERM; for i in $(seq 80); do [ -f finish ] && break; sleep .1; done; touch survived",
    )
    state = Path(call("status")["log_path"]).parent / "state"
    with ThreadPoolExecutor(max_workers=1) as pool:
        stopping = pool.submit(call, "kill")
        until = time.monotonic() + 2
        while not (project / "term").exists():
            assert time.monotonic() < until
            time.sleep(0.02)
        wrong = json.loads(state.read_text())
        wrong["leader"][-1] += 1
        temporary = state.with_suffix(".test")
        temporary.write_text(json.dumps(wrong))
        temporary.replace(state)
        assert stopping.result()["state"] == "lost"
        time.sleep(1.1)
        (project / "finish").touch()
        until = time.monotonic() + 2
        while not (project / "survived").exists():
            assert time.monotonic() < until
            time.sleep(0.02)

    job_id = uuid4().hex
    call("start", command="(trap '' TERM; sleep 20) & exit 3")
    assert call("status")["state"] == "running"
    result = call("kill")
    assert result["state"] == "killed" and result["exit_code"] == 3

    job_id = uuid4().hex
    call("start", command="head -c 500000 /dev/zero")
    result = wait_for("exited")
    assert result["log_size"] == Path(result["log_path"]).stat().st_size == 256 * 1024 + 1

    # Verify list metadata, legacy compatibility, symlink/junk skipping, sorting, and prune rules.
    store_project = Path(result["log_path"]).parent.parent
    # Add a legacy job directory missing created_at/finished_at/cwd/command.
    legacy_id = "0" * 32
    legacy_dir = store_project / legacy_id
    legacy_dir.mkdir(mode=0o700)
    (legacy_dir / "state").write_text(
        json.dumps({"state": "exited", "exit_code": 0, "started": 1.0, "duration_ms": 5})
    )
    os.utime(legacy_dir / "state", (1000.0, 1000.0))
    # Add junk and symlink entries that must be ignored without crashing list/prune.
    (store_project / "not-a-job").mkdir()
    (store_project / ("f" * 32)).symlink_to(legacy_dir)

    # Start a live running job to confirm running-first sort and never-pruned guarantee.
    running_id = uuid4().hex
    job_id = running_id
    call("start", command="sleep 30")
    try:
        listed = call("list", state="all", max_results=50)
        assert listed["truncated"] is False
        assert listed["jobs"][0]["job_id"] == running_id
        assert listed["jobs"][0]["state"] == "running"
        assert listed["jobs"][0]["cwd"] == str(project)
        assert listed["jobs"][0]["command"] == "sleep 30"
        assert isinstance(listed["jobs"][0]["created_at"], float)
        assert listed["jobs"][0]["finished_at"] is None
        legacy_items = [j for j in listed["jobs"] if j["job_id"] == legacy_id]
        assert len(legacy_items) == 1
        assert legacy_items[0]["created_at"] == 1000.0
        assert legacy_items[0]["cwd"] is None and legacy_items[0]["command"] is None
        assert legacy_items[0]["log_size"] == 0

        running_only = call("list", state="running")
        assert [j["job_id"] for j in running_only["jobs"]] == [running_id]
        finished_only = call("list", state="finished", max_results=2)
        assert finished_only["truncated"] is True
        assert len(finished_only["jobs"]) == 2
        assert all(j["state"] != "running" for j in finished_only["jobs"])

        # Prune older_than_days removes the 1970-era legacy job while keeping recent finished & running.
        pruned_old = call("prune", older_than_days=30)
        assert pruned_old["pruned_job_ids"] == [legacy_id]
        assert pruned_old["running_count"] == 1
        assert pruned_old["freed_bytes"] > 0
        assert not legacy_dir.exists()

        # Prune --keep 1 keeps only the newest finished job plus the running job.
        pruned_keep = call("prune", keep=1)
        assert pruned_keep["kept_count"] == 1
        assert pruned_keep["running_count"] == 1
        assert pruned_keep["pruned_count"] >= 1
        assert (store_project / running_id).is_dir()

        # Prune --all removes remaining finished jobs, still never deleting the running job.
        pruned_all = call("prune", prune_all=True)
        assert pruned_all["kept_count"] == 0
        assert pruned_all["running_count"] == 1
        assert pruned_all["pruned_count"] == 1
        assert (store_project / running_id).is_dir()
    finally:
        job_id = running_id
        call("kill")

    # Verify unrestricted absolute cwd outside root keeps job store hashed by root.
    outside = home / "outside_dir"
    outside.mkdir()
    job_id = uuid4().hex
    started_out = call(
        "start",
        cwd=str(outside),
        restrict_to_root=False,
        command="pwd",
    )
    assert started_out["state"] in ("running", "exited")
    done_out = wait_for("exited")
    assert Path(done_out["log_path"]).read_text() == f"{outside}\n"
    assert Path(done_out["log_path"]).parent.parent == store_project


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        exercise(Path(directory), sys.stdin.read())
