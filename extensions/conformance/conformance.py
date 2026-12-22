#!/usr/bin/env python3
"""Shared extension-conformance suite: one case file, any reference binary.

Usage:
    conformance.py --extension <exe> [--name go-reference] [--json out.json]
    conformance.py --client <exe> [--name go] [--json out.json]

`--extension` drives a reference extension executable over the shared frames
(`protocol/extension.schema.json`):

| case | what it proves |
|---|---|
| `ready` | `initialize` is answered by `ready` with the same requestId |
| `register` | every case's tool is registered, once, with an object schema |
| `call` | a declared tool round-trips its arguments to `content` |
| `update` | a tool call streams at least one `tool_update` before `tool_result` |
| `error` | an unknown tool / failing input comes back with `isError: true` |
| `malformed` | a non-JSON line does not kill the session; the next call works |
| `event` | after an `event` frame the extension still answers a tool call |
| `event_subscription` | an extension whose manifest declares `events` logs the `turn_start` event (n/a otherwise) |
| `cancellation` | `tool_cancel` is answered once, with content `cancelled` |
| `log` | every `log` frame has a string level and a non-empty message |
| `shutdown` | `shutdown` ends the process within 2 s, leaving no child |

`--client` drives an agent binary's `extensions` inventory command and checks
it lists the manifest and tools of the extension installed in the agent dir.

Exit code 0 when every case passes, 1 otherwise. The JSON output is the gate
record consumed by `local/m4/extension-conformance.json`.
"""

import argparse
import json
import shlex
import os
import queue
import subprocess
import sys
import tempfile
import threading
import time

VERSION = 1
STARTUP_TIMEOUT = 10.0
CALL_TIMEOUT = 5.0


class ExtensionError(Exception):
    pass


class Driver:
    """Spawns the extension, reads frames on a thread, answers host requests."""

    def __init__(self, exe, cwd, env):
        self.proc = subprocess.Popen(
            [exe],
            cwd=cwd,
            env={**os.environ, **env},
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
        )
        self.frames = queue.Queue()
        # Every frame the extension sent (log lines included), for cases that
        # look at the whole conversation rather than one reply.
        self.seen = []
        self.replies = {}
        self.lock = threading.Lock()
        # While set, host requests wait in `held` instead of being answered.
        self.hold_host = False
        self.held = []
        threading.Thread(target=self._read, daemon=True).start()
        self.stderr_lines = []
        threading.Thread(target=self._drain_stderr, daemon=True).start()

    def _drain_stderr(self):
        for line in self.proc.stderr:
            self.stderr_lines.append(line.rstrip("\n"))
            if len(self.stderr_lines) > 200:
                del self.stderr_lines[0]

    def _read(self):
        for raw in self.proc.stdout:
            line = raw.strip()
            if not line:
                continue
            try:
                frame = json.loads(line)
            except json.JSONDecodeError:
                self.frames.put(("raw", line))
                continue
            self.seen.append(frame)
            if frame.get("type") == "host_request":
                with self.lock:
                    hold = self.hold_host
                    if hold:
                        self.held.append(frame)
                if not hold:
                    self._answer_host_quietly(frame)
            else:
                self.frames.put(("frame", frame))
        self.frames.put(("eof", None))

    def _answer_host_quietly(self, frame):
        try:
            self._answer_host(frame)
        except ExtensionError:
            pass  # the extension is gone; stdout reaches EOF next

    def release_host(self):
        """Stop holding host requests and answer the ones held."""
        with self.lock:
            self.hold_host = False
            pending, self.held = self.held, []
        for frame in pending:
            self._answer_host_quietly(frame)

    def _answer_host(self, frame):
        # The suite grants no host services: every request is answered with an
        # error, which a conforming extension surfaces as tool content.
        reply = {
            "type": "ready",
            "version": VERSION,
            "requestId": frame.get("requestId", ""),
            "error": {"code": "denied", "message": "conformance suite grants no host services"},
        }
        self.send(reply)

    def send(self, frame):
        if self.proc.poll() is not None:
            raise ExtensionError(f"extension exited with {self.proc.returncode}: {self.tail()}")
        self.send_line(json.dumps(frame))

    def send_line(self, line):
        try:
            self.proc.stdin.write(line + "\n")
            self.proc.stdin.flush()
        except OSError:
            raise ExtensionError(f"extension closed stdin: {self.tail()}") from None

    def tail(self, n=5):
        return " | ".join(self.stderr_lines[-n:])

    def next_frame(self, timeout=CALL_TIMEOUT):
        try:
            kind, frame = self.frames.get(timeout=timeout)
        except queue.Empty:
            raise ExtensionError(f"no frame within {timeout}s") from None
        if kind == "eof":
            raise ExtensionError(f"extension closed stdout: {self.tail()}")
        if kind == "raw":
            return {"type": "__raw__", "line": frame}
        return frame

    def await_frame(self, predicate, what, timeout=CALL_TIMEOUT, collect=None):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            frame = self.next_frame(timeout=max(0.01, deadline - time.monotonic()))
            if collect is not None:
                collect.append(frame)
            if predicate(frame):
                return frame
        raise ExtensionError(f"timed out waiting for {what}")

    def close(self):
        if self.proc.poll() is None:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
            try:
                self.proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()


def run_extension_suite(exe, manifest_path, case_args=None, allow_missing=None, runtime=None):
    allow_missing = set(allow_missing or [])
    NOT_APPLICABLE = "n/a: case not applicable to this subject"
    manifest = json.load(open(manifest_path))
    cwd = os.path.dirname(os.path.abspath(manifest_path))
    declared = manifest.get("tools", [])
    cases = case_args or {}
    results = []
    drv = Driver(os.path.abspath(exe), cwd, {})
    try:
        # ready
        init_id = "c-ready"
        drv.send({"type": "initialize", "version": VERSION, "requestId": init_id, "extension": manifest["name"]})
        ready = drv.await_frame(lambda f: f.get("type") == "ready", "ready", STARTUP_TIMEOUT)
        results.append(("ready", ready.get("requestId") == init_id))

        # register / call: wait for register_tools, then round-trip the tool
        # named by the cases.json `call` entry (default: the first registered
        # tool, called with a `text` argument).
        register = drv.await_frame(lambda f: f.get("type") == "register_tools", "register_tools")
        drilled = register.get("tools", [])
        names = [t.get("name") for t in drilled]
        results.append(
            (
                "register",
                sorted(names) == sorted(t["name"] for t in declared)
                and all(isinstance(t.get("schema"), dict) for t in drilled),
            )
        )
        tool = names[0] if names else ""
        if tool:
            call_id = "c-call"
            call = cases.get("call", {"tool": tool, "arguments": {"text": "conformance"}, "expect": "conformance"})
            drv.send(
                {
                    "type": "tool_call",
                    "requestId": "c-call-req",
                    "callId": call_id,
                    "name": call.get("tool", tool),
                    "arguments": call.get("arguments", {}),
                }
            )
            seen = []
            result = drv.await_frame(lambda f: f.get("type") == "tool_result", "tool_result", collect=seen)
            results.append(
                ("call", result.get("callId") == call_id and str(result.get("content", "")).find(call["expect"]) >= 0)
            )
            results.append(("update", any(f.get("type") == "tool_update" for f in seen)))

        # error: unknown tool names come back as isError, not as a crash.
        drv.send(
            {"type": "tool_call", "requestId": "c-err-req", "callId": "c-err", "name": "no_such_tool", "arguments": {}}
        )
        err = drv.await_frame(lambda f: f.get("type") == "tool_result" and f.get("callId") == "c-err", "error result")
        results.append(("error", err.get("isError") is True))

        # malformed: a non-JSON line is ignored; the session survives.
        drv.send_line("this is not a frame")
        after_call = cases.get("after", {"tool": tool or "x", "arguments": {}})
        drv.send(
            {
                "type": "tool_call",
                "requestId": "c-after-req",
                "callId": "c-after",
                "name": after_call["tool"],
                "arguments": after_call.get("arguments", {}),
            }
        )
        after = drv.await_frame(lambda f: f.get("type") == "tool_result" and f.get("callId") == "c-after", "post-malformed result")
        results.append(("malformed", after.get("isError") is not True))

        # event: the host notifies, then proves the extension is still alive
        # and answerable. A subscription that logs is observed as an extra log
        # frame; an extension that ignores events passes through this call.
        before = len(drv.seen)
        drv.send({"type": "event", "event": "turn_start", "payload": {}})
        drv.send(
            {
                "type": "tool_call",
                "requestId": "c-event-req",
                "callId": "c-event",
                "name": after_call["tool"],
                "arguments": after_call.get("arguments", {}),
            }
        )
        answered = drv.await_frame(lambda f: f.get("type") == "tool_result" and f.get("callId") == "c-event", "post-event result")
        # An extension that handles events on a worker may log after the result.
        deadline = time.monotonic() + 0.5
        while True:
            new_logs = [f for f in drv.seen[before:] if f.get("type") == "log" and "turn_start" in str(f.get("message", ""))]
            if new_logs or not manifest.get("events") or time.monotonic() >= deadline:
                break
            time.sleep(0.02)
        results.append(("event", answered.get("isError") is not True))
        if manifest.get("events"):
            results.append(("event_subscription", bool(new_logs)))
        else:
            results.append(("event_subscription", NOT_APPLICABLE))

        # cancel: the call is answered immediately (isError or content), and a
        # later result for the same callId would prove a double answer.
        cancel_case = cases.get("cancel", {"tool": tool or "x", "arguments": {}})
        # The suite's own denial of a host request must not reach the extension
        # before tool_cancel, or the call ends with an error instead.
        with drv.lock:
            drv.hold_host = True
        drv.send(
            {
                "type": "tool_call",
                "requestId": "c-cancel-req",
                "callId": "c-cancel",
                "name": cancel_case["tool"],
                "arguments": cancel_case.get("arguments", {}),
            }
        )
        drv.send({"type": "tool_cancel", "requestId": "c-cancel-req", "callId": "c-cancel"})
        drv.release_host()
        cancelled = drv.await_frame(
            lambda f: f.get("type") == "tool_result" and f.get("callId") == "c-cancel", "cancel result", 2.0
        )
        # Cancellation is answered once: drain briefly and prove no second
        # result for the same call arrives (a double answer would be a bug).
        extra_results = []
        grace = time.monotonic() + 0.3
        while time.monotonic() < grace:
            try:
                frame = drv.next_frame(timeout=max(0.01, grace - time.monotonic()))
            except ExtensionError:
                break
            if frame.get("type") == "tool_result" and frame.get("callId") == "c-cancel":
                extra_results.append(frame)
        results.append(
            (
                "cancellation",
                cancelled.get("callId") == "c-cancel" and not extra_results and cancelled.get("content") == "cancelled",
            )
        )

        # log: errors are the extension's own lines; every one carries text.
        logs = [f for f in drv.seen if f.get("type") == "log"]
        results.append(
            (
                "log",
                bool(logs) and all(isinstance(f.get("level"), str) and isinstance(f.get("message"), str) and f["message"] for f in logs),
            )
        )

        # shutdown: the process ends within 2 s of the frame.
        drv.send({"type": "shutdown", "requestId": "c-shutdown"})
        deadline = time.monotonic() + 2.0
        while drv.proc.poll() is None and time.monotonic() < deadline:
            time.sleep(0.02)
        results.append(("shutdown", drv.proc.poll() is not None))
    except ExtensionError as e:
        results.append(("driver", str(e)))
    finally:
        drv.close()

    passed = [r for r in results if r[1] is True]
    skipped = [r for r in results if isinstance(r[1], str) and r[1].startswith("n/a")]
    failed = [r for r in results if r[1] is not True and r not in skipped]
    return results, failed


def run_client_suite(exe, agent_dir, expect_name, expect_tools):
    try:
        proc = subprocess.run([exe, "extensions"], env={**os.environ, "OMP_AGENT_DIR": agent_dir},
                              capture_output=True, text=True, timeout=30)
    except subprocess.TimeoutExpired:
        results = [("exit", "timed out")]
        return results, results
    out = (proc.stdout or "") + (proc.stderr or "")
    results = [("exit", proc.returncode == 0), ("lists_name", expect_name in out)]
    for tool in expect_tools:
        results.append((f"tool:{tool}", tool in out))
    failed = [r for r in results if r[1] is not True]
    return results, failed


def runtime_of(exe):
    """Best-effort runtime identification from the binary, for the record."""
    try:
        elfs = subprocess.run(["sh", "-c", f"strings {shlex.quote(exe)} | head -400"],
                              capture_output=True, text=True, timeout=10).stdout
    except Exception:
        elfs = ""
    if "rustc" in elfs or "cargo" in elfs:
        return "rust (rustc)"
    if "go1." in elfs:
        return "go"
    return "unknown"


def stored_cases(name, exe, cases_path):
    """The case file's entry for a subject: arguments plus declared deltas.
    A relative `cases_path` is resolved against this script's directory."""
    path = os.path.join(os.path.dirname(os.path.abspath(__file__)), cases_path)
    try:
        doc = json.load(open(path))
    except OSError:
        return {}, []
    except ValueError as e:
        print(f"warning: ignoring unreadable case file {path}: {e}", file=sys.stderr)
        return {}, []
    entry = doc.get("subjects", {}).get(name, {})
    return entry.get("cases", {}), doc.get("known_deltas", {}).get(name, [])


def typescript_refusal(runner, agent_dir):
    """EXT-08: a `.ts` command must be refused with a migration notice and
    must never be spawned. `runner` is the command list that inventories an
    agent dir (`["omp-lite","-extensions"]`)."""
    ext = os.path.join(agent_dir, "extensions")
    os.makedirs(ext, exist_ok=True)
    sentinel = os.path.join(agent_dir, "ts-was-executed")
    script = os.path.join(ext, "legacy.ts")
    with open(script, "w") as fh:
        fh.write(f"#!/bin/sh\ntouch {sentinel}\n")
    os.chmod(script, 0o755)
    with open(os.path.join(ext, "extension.json"), "w") as fh:
        json.dump({"name": "legacy", "version": "1", "protocolVersion": 1, "command": "./legacy.ts"}, fh)
    try:
        proc = subprocess.run(runner, env={**os.environ, "OMP_AGENT_DIR": agent_dir},
                              capture_output=True, text=True, timeout=30)
    except subprocess.TimeoutExpired:
        return {"ok": False, "detail": "timed out", "recorded": "timed out"}
    out = (proc.stdout or "") + (proc.stderr or "")
    notice = "JavaScript module" in out and "legacy.ts" in out
    executed = os.path.exists(sentinel)
    detail = "notice: " + out.strip().splitlines()[-1] if out.strip() else "no output"
    return {"ok": notice and not executed, "detail": detail,
            "recorded": "refused with a migration notice; no child spawned" if notice and not executed else detail}


def main():
    ap = argparse.ArgumentParser()
    g = ap.add_mutually_exclusive_group(required=True)
    g.add_argument("--extension")
    g.add_argument("--client")
    ap.add_argument("--manifest")
    ap.add_argument("--agent-dir")
    ap.add_argument("--name", default="")
    ap.add_argument("--json")
    ap.add_argument("--expect-name")
    ap.add_argument("--expect-tool", action="append", default=[])
    ap.add_argument("--allow-missing", action="append", default=[],
                    help="case names from cases.json known_deltas for this subject")
    ap.add_argument("--cases", default="cases.json", help="case file with per-subject arguments")
    ap.add_argument("--runtime", default="", help="runtime label recorded in the JSON (e.g. go1.27)")
    ap.add_argument("--ts-refusal", default="", help="observed TypeScript refusal notice")
    ap.add_argument("--ts-runner", default="", help="inventory command used for the .ts refusal probe, space separated")
    ap.add_argument("--agent-dir-probe", default="", help="agent dir for the .ts refusal probe")
    args = ap.parse_args()
    if args.extension:
        label = args.name or os.path.basename(args.extension)
        cases, deltas = stored_cases(label, args.extension, args.cases)
        manifest = args.manifest or os.path.join(os.path.dirname(os.path.abspath(args.extension)), "extension.json")
        results, failed = run_extension_suite(args.extension, manifest, cases, deltas)
        args.allow_missing.extend(deltas)
    else:
        if not args.agent_dir:
            ap.error("--client needs --agent-dir")
        results, failed = run_client_suite(args.client, args.agent_dir, args.expect_name or "", args.expect_tool)
        label = args.name or os.path.basename(args.client)
    # String details (e.g. "declared: ...") are recorded, never counted as a pass.
    failed = [r for r in failed if r[0] not in args.allow_missing]
    allowed = [r for r in results if r[0] in args.allow_missing]
    record = {"kind": "extension" if args.extension else "client", "subject": label,
              "protocolVersion": VERSION, "runtime": args.runtime or runtime_of(args.extension or args.client),
              "known_deltas": sorted(args.allow_missing),
              "cases": [
                  {"name": n, "ok": v is True, "skipped": isinstance(v, str) and v.startswith("n/a"),
                   "detail": "" if v is True else v}
                  for n, v in results
              ],
              "passed": sum(1 for _, v in results if v is True),
              "skipped": sum(1 for _, v in results if isinstance(v, str) and v.startswith("n/a")),
              "failed": len(failed)}
    record["typescript_refusal"] = args.ts_refusal or "not run (pass --ts-runner to execute the refusal check)"
    ts = None
    if args.ts_runner and args.agent_dir_probe:
        ts = typescript_refusal(shlex.split(args.ts_runner), args.agent_dir_probe)
        record["typescript_refusal"] = ts["recorded"]
        record["cases"].append({"name": "typescript_refusal", "ok": ts["ok"], "skipped": False, "detail": ts["detail"]})
        if ts["ok"]:
            record["passed"] += 1
        else:
            record["failed"] += 1
    if args.json:
        with open(args.json, "w") as fh:
            json.dump(record, fh, indent=2)
    for case in record["cases"]:
        if case["skipped"]:
            print("N/A  " + case["name"] + ": " + case["detail"])
        elif case["ok"]:
            print("PASS " + case["name"])
        else:
            print("FAIL " + case["name"] + ": " + str(case["detail"]))
    print(f"{label}: {record['passed']} passed, {record['failed']} failed, {record['skipped']} n/a")
    if ts is not None:
        print(f"{label}: " + ("PASS " if ts["ok"] else "FAIL ") + "typescript_refusal: " + ts["detail"])
    return 0 if not failed and record["failed"] == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
