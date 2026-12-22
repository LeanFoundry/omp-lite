"""Unit checks for conformance.py harness behaviour: python3 -m unittest."""

import os
import stat
import sys
import tempfile
import subprocess
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import conformance  # noqa: E402


def fake_extension(directory, body):
    path = os.path.join(directory, "fake-ext")
    with open(path, "w") as fh:
        fh.write("#!/usr/bin/env python3\n" + body)
    os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR)
    return path


class DriverTests(unittest.TestCase):
    def test_send_to_dead_extension_raises_extension_error(self):
        with tempfile.TemporaryDirectory() as tmp:
            drv = conformance.Driver(fake_extension(tmp, "import sys\nsys.exit(3)\n"), tmp, {})
            drv.proc.wait()
            drv.proc.poll = lambda: None  # the exit lands between the liveness check and the write
            with self.assertRaises(conformance.ExtensionError):
                drv.send({"type": "x"})
            with self.assertRaises(conformance.ExtensionError):
                drv.send_line("this is not a frame")
            drv.close()

    def test_failed_host_answer_still_posts_eof(self):
        body = (
            "import sys, time\n"
            "print('{\"type\":\"host_request\",\"requestId\":\"h\"}', flush=True)\n"
            "time.sleep(0.2)\n"
        )
        with tempfile.TemporaryDirectory() as tmp:
            drv = conformance.Driver(fake_extension(tmp, body), tmp, {})

            def broken(frame):
                raise conformance.ExtensionError("gone")

            drv.send = broken
            with self.assertRaisesRegex(conformance.ExtensionError, "closed stdout"):
                drv.next_frame(timeout=3.0)
            drv.close()


ERRORING_EXTENSION = """import json, sys
def out(frame):
    print(json.dumps(frame), flush=True)
for line in sys.stdin:
    try:
        f = json.loads(line)
    except ValueError:
        continue
    t = f.get("type")
    if t == "initialize":
        out({"type": "ready", "version": 1, "requestId": f["requestId"]})
        out({"type": "register_tools", "version": 1, "tools": [{"name": "echo", "schema": {}}]})
    elif t == "tool_call":
        out({"type": "tool_result", "callId": f["callId"], "content": "boom", "isError": True})
    elif t == "shutdown":
        break
"""


class SuiteTests(unittest.TestCase):
    def test_malformed_and_event_reject_error_replies(self):
        with tempfile.TemporaryDirectory() as tmp:
            exe = fake_extension(tmp, ERRORING_EXTENSION)
            manifest = os.path.join(tmp, "extension.json")
            with open(manifest, "w") as fh:
                fh.write('{"name": "fake", "tools": [{"name": "echo"}]}')
            cases = {"after": {"tool": "echo"}, "cancel": {"tool": "echo"}}
            results, _ = conformance.run_extension_suite(exe, manifest, cases)
            by_name = dict(results)
            self.assertIs(by_name["malformed"], False)
            self.assertIs(by_name["event"], False)


ASYNC_EVENT_EXTENSION = """import json, sys, threading
def out(frame):
    print(json.dumps(frame), flush=True)
for line in sys.stdin:
    try:
        f = json.loads(line)
    except ValueError:
        continue
    t = f.get("type")
    if t == "initialize":
        out({"type": "ready", "version": 1, "requestId": f["requestId"]})
        out({"type": "register_tools", "version": 1, "tools": [{"name": "echo", "schema": {}}]})
    elif t == "event":
        threading.Timer(0.3, out, [{"type": "log", "level": "info", "message": "got turn_start"}]).start()
    elif t == "tool_call":
        out({"type": "tool_result", "callId": f["callId"], "content": "ok"})
    elif t == "shutdown":
        break
"""


class AsyncEventTests(unittest.TestCase):
    def test_event_subscription_waits_for_a_late_log(self):
        with tempfile.TemporaryDirectory() as tmp:
            exe = fake_extension(tmp, ASYNC_EVENT_EXTENSION)
            manifest = os.path.join(tmp, "extension.json")
            with open(manifest, "w") as fh:
                fh.write('{"name": "fake", "events": ["turn_start"], "tools": [{"name": "echo"}]}')
            cases = {"after": {"tool": "echo"}, "cancel": {"tool": "echo"}}
            results, _ = conformance.run_extension_suite(exe, manifest, cases)
            self.assertIs(dict(results)["event_subscription"], True)


class CaseFileTests(unittest.TestCase):
    def test_stored_cases_reads_the_given_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "other.json")
            with open(path, "w") as fh:
                fh.write('{"subjects": {"x": {"cases": {"call": {"tool": "t"}}}}, "known_deltas": {"x": ["log"]}}')
            self.assertEqual(conformance.stored_cases("x", "exe", path), ({"call": {"tool": "t"}}, ["log"]))

    def test_stored_cases_resolves_a_relative_path_against_the_script_dir(self):
        cases, _ = conformance.stored_cases("go-reference", "exe", "cases.json")
        self.assertIn("call", cases)


class HarnessFailureTests(unittest.TestCase):
    def test_invalid_case_file_yields_no_cases(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "bad.json")
            with open(path, "w") as fh:
                fh.write("{not json")
            self.assertEqual(conformance.stored_cases("x", "exe", path), ({}, []))

    def test_client_suite_timeout_is_a_failed_exit_case(self):
        with mock.patch.object(subprocess, "run", side_effect=subprocess.TimeoutExpired("exe", 30)):
            results, failed = conformance.run_client_suite("exe", "dir", "name", [])
        self.assertEqual(results, [("exit", "timed out")])
        self.assertEqual(failed, results)

    def test_typescript_refusal_timeout_is_a_failed_case(self):
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(subprocess, "run", side_effect=subprocess.TimeoutExpired("exe", 30)):
                got = conformance.typescript_refusal(["exe"], tmp)
        self.assertIs(got["ok"], False)
        self.assertEqual(got["detail"], "timed out")


if __name__ == "__main__":
    unittest.main()
