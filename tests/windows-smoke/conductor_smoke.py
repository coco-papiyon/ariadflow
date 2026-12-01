"""Exercise the local Conductor contract and Win32 recovery without GitHub or AI."""

import argparse
from contextlib import closing
import json
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
from uuid import uuid4

import win32api
import win32con
import win32event
import win32job
import win32process


SCRIPT = Path(__file__).resolve()
WORKFLOW = SCRIPT.with_name("conductor.yaml")
MESSAGE = "日本語の結果"
OUTCOMES = {"completed", "waiting", "blocked", "noop", "tool_error"}


def require(condition, description):
    if not condition:
        raise AssertionError(description)


def write_json(path, value):
    staging = path.with_suffix(".tmp")
    staging.write_text(json.dumps(value, ensure_ascii=False), encoding="utf-8")
    staging.replace(path)


def read_json(path):
    return json.loads(path.read_text(encoding="utf-8"))


def insert_lock(connection, owner):
    with connection:
        return connection.execute(
            "INSERT INTO locks VALUES ('repo', 'issue', ?) ON CONFLICT DO NOTHING",
            (owner,),
        ).rowcount


def delete_lock(connection, owner):
    with connection:
        return connection.execute(
            "DELETE FROM locks WHERE repo = 'repo' AND target = 'issue' AND owner = ?",
            (owner,),
        ).rowcount


def probe(step, context_path):
    context = read_json(context_path)
    mode = context["mode"]
    if mode == "tree":
        with closing(sqlite3.connect(context_path.parent / "locks.sqlite")) as connection:
            require(insert_lock(connection, "original") == 1, "workflow lock acquisition")
        grandchild = subprocess.Popen(
            [sys.executable, str(SCRIPT), "grandchild", str(context_path)]
        )
        write_json(context_path.parent / "worker.json", {"pid": os.getpid(), "child": grandchild.pid})
        try:
            return grandchild.wait(timeout=25)
        finally:
            if grandchild.poll() is None:
                grandchild.kill()
                grandchild.wait()
    if step == "failure":
        print(json.dumps({"version": 1, "outcome": "tool_error", "code": "script_failed",
                          "message": context["message"]}))
        return 0

    counter = context_path.with_name("attempts")
    attempt = int(counter.read_text()) + 1 if counter.exists() else 1
    counter.write_text(str(attempt))
    result = {"version": 1, "outcome": "completed", "code": "ok", "message": context["message"]}
    print("script diagnostic", file=sys.stderr)
    print(json.dumps(result))
    if mode == "handled":
        return 7
    if mode == "limit" or (mode == "retry" and attempt < 3):
        return 11
    return 0


def invocation(conductor, workflow, context):
    return [
        conductor, "--silent", "run", str(workflow), "--no-interactive",
        "--input", f"context_path={context}",
        "--input", f"python_path={sys.executable}",
        "--input", f"script_path={SCRIPT}",
    ]


def classify(exit_code, stdout):
    if exit_code != 0:
        return "cli_failed", None
    if not stdout.strip():
        return "missing", None
    try:
        result = json.loads(stdout.decode("utf-8"))
    except (ValueError, UnicodeError):
        return "invalid", None
    if (
        not isinstance(result, dict)
        or type(result.get("version")) is not int
        or result["version"] != 1
        or not isinstance(result.get("outcome"), str)
        or result["outcome"] not in OUTCOMES
        or not isinstance(result.get("code"), str)
        or not result["code"]
        or not isinstance(result.get("message"), str)
    ):
        return "invalid", None
    return result["outcome"], result


def check_contract(conductor, root):
    workflow = root / "ワークフロー contract.yaml"
    shutil.copyfile(WORKFLOW, workflow)
    validation = subprocess.run([conductor, "validate", str(workflow)], cwd=root, timeout=25,
                                capture_output=True)
    require(validation.returncode == 0, f"validate: {validation.stdout!r} {validation.stderr!r}")
    print("PASS validate")

    for mode, expected, code, attempts in [
        ("ok", "completed", "ok", 1),
        ("handled", "tool_error", "script_failed", 1),
        ("retry", "completed", "ok", 3),
        ("limit", "cli_failed", None, None),
    ]:
        case = root / mode
        case.mkdir()
        context = case / "入力 context.json"
        write_json(context, {"mode": mode, "message": MESSAGE})
        process = subprocess.run(invocation(conductor, workflow, context), cwd=root,
                                 timeout=55, capture_output=True)
        state, result = classify(process.returncode, process.stdout)
        require(state == expected, f"{mode}: exit={process.returncode}, state={state}, "
                                   f"stdout={process.stdout!r}, stderr={process.stderr!r}")
        count = int((case / "attempts").read_text())
        if attempts is not None:
            require(count == attempts, f"{mode}: attempted {count} times")
            require(result["code"] == code and result["message"] == MESSAGE, f"{mode}: {result!r}")
        else:
            require(1 <= count <= 6, f"{mode}: iteration limit, count={count}")
        print(f"PASS {mode}: exit={process.returncode}, result={state}, attempts={count}")

    fixtures = [
        (0, b"", "missing"),
        (0, b"progress\n{}", "invalid"),
        (0, b'{"version":1,"outcome":"completed"}', "invalid"),
        (0, b'{"version":1,"outcome":[],"code":"ok","message":""}', "invalid"),
        (7, b'{"version":1,"outcome":"completed","code":"ok","message":""}', "cli_failed"),
    ]
    for exit_code, stdout, expected in fixtures:
        require(classify(exit_code, stdout)[0] == expected, f"malformed result fixture: {stdout!r}")
    print("PASS missing/invalid JSON and nonzero exit with good JSON fixtures")

    yaml = workflow.read_text(encoding="utf-8")
    for mode, content, expected in [
        ("no-output", yaml.split("\noutput:\n", 1)[0], {"missing", "invalid"}),
        ("wrong-version", yaml.replace("version: '{{ probe.output.version }}'", "version: '{{ 2 }}'"),
         {"invalid"}),
    ]:
        case = root / mode
        case.mkdir()
        context = case / "入力 context.json"
        write_json(context, {"mode": "ok", "message": MESSAGE})
        variant = case / "ワークフロー contract.yaml"
        variant.write_text(content, encoding="utf-8")
        process = subprocess.run(invocation(conductor, variant, context), cwd=root,
                                 timeout=25, capture_output=True)
        state, _ = classify(process.returncode, process.stdout)
        require(state in expected, f"{mode}: exit={process.returncode}, stdout={process.stdout!r}, "
                                   f"stderr={process.stderr!r}")
        print(f"PASS {mode}: exit={process.returncode}, result={state}, stdout={process.stdout!r}")


def run_job_owner(conductor, workflow, context, mode):
    job = win32job.CreateJobObject(None, "Local\\ariadflow-smoke-" + uuid4().hex)
    limits = win32job.QueryInformationJobObject(job, win32job.JobObjectExtendedLimitInformation)
    limits["BasicLimitInformation"]["LimitFlags"] = win32job.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    win32job.SetInformationJobObject(job, win32job.JobObjectExtendedLimitInformation, limits)
    process, thread, pid, _ = win32process.CreateProcess(
        conductor, subprocess.list2cmdline(invocation(conductor, workflow, context)),
        None, None, False, win32con.CREATE_SUSPENDED | win32con.CREATE_NO_WINDOW,
        None, str(context.parent), win32process.STARTUPINFO(),
    )
    try:
        try:
            win32job.AssignProcessToJobObject(job, process)
        except Exception:
            win32api.TerminateProcess(process, 1)
            raise
        win32process.ResumeThread(thread)
        write_json(context.parent / "job.json", {"pid": pid})
        if mode == "timeout":
            wait_for_file(context.parent / "ready")
            require(win32event.WaitForSingleObject(process, 1000) == win32event.WAIT_TIMEOUT,
                    "job root exited before deadline")
            win32job.TerminateJobObject(job, 124)
        if mode == "stop":
            wait_for_file(context.parent / "stop")
            win32job.TerminateJobObject(job, 125)
        win32event.WaitForSingleObject(process, 25_000)
    finally:
        job.Close()
        thread.Close()
        process.Close()


def wait_for_file(path, owner=None):
    deadline = time.monotonic() + 16
    while time.monotonic() < deadline:
        if path.is_file() and path.stat().st_size:
            return
        if owner is not None and owner.poll() is not None:
            raise RuntimeError(f"job owner exited with {owner.returncode} before {path.name}")
        time.sleep(0.05)
    raise TimeoutError(str(path))


def check_recovery(conductor, root, mode):
    case = root / mode
    case.mkdir()
    db_path = case / "locks.sqlite"
    with closing(sqlite3.connect(db_path)) as connection:
        connection.execute(
            "CREATE TABLE locks (repo TEXT, target TEXT, owner TEXT, PRIMARY KEY(repo, target))"
        )
    context = case / "入力 context.json"
    write_json(context, {"mode": "tree"})
    owner = subprocess.Popen(
        [sys.executable, str(SCRIPT), "job-owner", conductor, str(WORKFLOW), str(context), mode],
        cwd=case,
    )
    process_handles = []
    try:
        wait_for_file(case / "job.json", owner)
        wait_for_file(case / "worker.json", owner)
        wait_for_file(case / "artifact", owner)
        worker = read_json(case / "worker.json")
        for pid in (read_json(case / "job.json")["pid"], worker["pid"], worker["child"]):
            handle = win32api.OpenProcess(win32con.SYNCHRONIZE, False, pid)
            process_handles.append(handle)
            require(win32event.WaitForSingleObject(handle, 0) == win32event.WAIT_TIMEOUT,
                    f"{mode}: process {pid} already exited")
        with closing(sqlite3.connect(db_path)) as contender:
            require(insert_lock(contender, "contender") == 0, "concurrent lock acquisition")
            require(delete_lock(contender, "contender") == 0, "wrong-owner release")
        if mode == "crash":
            owner.kill()
        elif mode == "timeout":
            (case / "ready").write_text("ready")
        else:
            (case / "stop").write_text("stop")
        owner_code = owner.wait(timeout=10)
        require((owner_code != 0) if mode == "crash" else (owner_code == 0), "job-owner exit code")
        require(all(win32event.WaitForSingleObject(handle, 3000) == win32event.WAIT_OBJECT_0
                    for handle in process_handles), f"{mode}: a descendant survived")

        with closing(sqlite3.connect(db_path)) as recovery:
            require(recovery.execute("SELECT owner FROM locks").fetchall() == [("original",)],
                    "durable lock vanished")
            require((case / "artifact").read_text() == "partial local artifact",
                    "fixture artifact reconciliation")
            require(delete_lock(recovery, "original") == 1, "confirmed owner release")
            require(insert_lock(recovery, "replacement") == 1, "reacquisition after recovery")
        print(f"PASS {mode}: root/worker/grandchild stopped, lock retained and recovered")
    finally:
        if owner.poll() is None:
            owner.kill()
            owner.wait()
        for handle in process_handles:
            handle.Close()


def main():
    if len(sys.argv) > 1 and sys.argv[1] in {"probe", "failure"}:
        return probe(sys.argv[1], Path(sys.argv[2]))
    if len(sys.argv) > 1 and sys.argv[1] == "grandchild":
        Path(sys.argv[2]).with_name("artifact").write_text("partial local artifact")
        time.sleep(40)
        return 0
    if len(sys.argv) > 1 and sys.argv[1] == "job-owner":
        run_job_owner(sys.argv[2], Path(sys.argv[3]), Path(sys.argv[4]), sys.argv[5])
        return 0
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--conductor", default="conductor")
    parser.add_argument("--only", choices=("contract", "recovery"))
    args = parser.parse_args()
    conductor = shutil.which(args.conductor)
    require(conductor, "conductor executable was not found")
    with tempfile.TemporaryDirectory(prefix="ariadflow 日本語 ") as directory:
        root = Path(directory)
        os.environ["CONDUCTOR_HOME"] = str(root / "conductor-home")
        os.environ["CONDUCTOR_NO_UPDATE_CHECK"] = "1"
        os.environ["PYTHONUTF8"] = "1"
        if args.only != "recovery":
            check_contract(conductor, root)
        if args.only != "contract":
            for mode in ("stop", "timeout", "crash"):
                check_recovery(conductor, root, mode)
    return 0


if __name__ == "__main__":
    sys.exit(main())
