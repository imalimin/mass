import json
import os
import pathlib
import stat
import subprocess
import tempfile
import unittest


CLI_PATH = pathlib.Path(__file__).resolve().parents[1] / "tests" / "skills" / "android-control" / "scripts" / "android-ctl"

FAKE_CURL_SCRIPT = """#!/usr/bin/env python3
import json, os, sys

args = sys.argv[1:]
method = "GET"
headers = {}
data = ""
out_file = ""
hdr_file = ""
url = ""
i = 0
while i < len(args):
    a = args[i]
    if a == "-X":
        method = args[i + 1]; i += 2
    elif a == "-H":
        k, v = args[i + 1].split(":", 1)
        headers[k.strip().lower()] = v.strip()
        i += 2
    elif a == "--data-binary":
        data = args[i + 1]; i += 2
    elif a == "-o":
        out_file = args[i + 1]; i += 2
    elif a == "-D":
        hdr_file = args[i + 1]; i += 2
    elif a in ("--max-time", "-w"):
        i += 2
    elif a.startswith("-"):
        i += 1
    else:
        url = a; i += 1

log_path = os.environ["FAKE_CURL_LOG"]
with open(log_path, "a", encoding="utf-8") as f:
    f.write(json.dumps({"method": method, "url": url, "headers": headers, "data": data}, ensure_ascii=False) + "\\n")

mode = os.environ.get("FAKE_CURL_MODE", "ok")
if mode.startswith("err:"):
    code_name = mode.split(":", 1)[1]
    body = json.dumps({"ok": False, "error": code_name, "message": "blocked"}).encode("utf-8")
    open(out_file, "wb").write(body)
    if hdr_file:
        open(hdr_file, "w", encoding="utf-8").write("HTTP/1.1 403 Forbidden\\r\\nContent-Type: application/json\\r\\n\\r\\n")
    sys.stdout.write("403")
    sys.exit(0)

if url.endswith("/screenshot"):
    open(out_file, "wb").write(b"\\xff\\xd8\\xff\\xe0fake-jpeg-payload")
    if hdr_file:
        open(hdr_file, "w", encoding="utf-8").write(
            "HTTP/1.1 200 OK\\r\\n"
            "Content-Type: image/jpeg\\r\\n"
            "X-Mass-Width: 720\\r\\n"
            "X-Mass-Height: 1600\\r\\n"
            "X-Mass-Screen-Width: 1440\\r\\n"
            "X-Mass-Screen-Height: 3200\\r\\n"
            "X-Mass-Package: com.tencent.mm\\r\\n"
            "X-Mass-Ime-Visible: true\\r\\n"
            "X-Mass-Snapshot-Id: snap1234\\r\\n"
            "X-Mass-Nodes: 0\\r\\n"
            "X-Mass-Som: false\\r\\n"
            "X-Mass-Grid: true\\r\\n\\r\\n"
        )
    sys.stdout.write("200")
    sys.exit(0)

resp = {"ok": True, "url": url, "method": method}
open(out_file, "wb").write(json.dumps(resp).encode("utf-8"))
sys.stdout.write("200")
"""


class AndroidCtlShellTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.bin_dir = pathlib.Path(self.tmp.name) / "bin"
        self.bin_dir.mkdir()
        self.log_file = pathlib.Path(self.tmp.name) / "curl.log"
        fake_curl = self.bin_dir / "curl"
        fake_curl.write_text(FAKE_CURL_SCRIPT, encoding="utf-8")
        fake_curl.chmod(fake_curl.stat().st_mode | stat.S_IEXEC)

    def _run_ctl(self, args, cwd=None, mode="ok"):
        env = os.environ.copy()
        env["PATH"] = str(self.bin_dir) + os.pathsep + env.get("PATH", "")
        env["MASS_SESSION_ID"] = "sess_test_123"
        env["FAKE_CURL_LOG"] = str(self.log_file)
        env["FAKE_CURL_MODE"] = mode
        proc = subprocess.run(
            [str(CLI_PATH)] + args,
            cwd=cwd or self.tmp.name,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        out = json.loads(proc.stdout.strip())
        reqs = []
        if self.log_file.is_file():
            reqs = [json.loads(line) for line in self.log_file.read_text(encoding="utf-8").splitlines() if line.strip()]
        return proc.returncode, out, reqs

    def test_status_and_app_return_forward_session_header(self):
        code, out, reqs = self._run_ctl(["status"])
        self.assertEqual(code, 0)
        self.assertTrue(out["ok"])
        self.assertEqual(reqs[-1]["url"], "http://10.0.2.2:15338/status")
        self.assertEqual(reqs[-1]["headers"]["x-mass-session-id"], "sess_test_123")

        code, out, reqs = self._run_ctl(["app", "return"])
        self.assertEqual(code, 0)
        self.assertEqual(reqs[-1]["method"], "POST")
        self.assertEqual(reqs[-1]["url"], "http://10.0.2.2:15338/app/return")

    def test_screenshot_ring_buffer_and_grid_metadata(self):
        work = pathlib.Path(self.tmp.name) / "ws"
        work.mkdir()
        paths = []
        for _ in range(12):
            code, out, reqs = self._run_ctl(["screenshot", "--som"], cwd=str(work))
            self.assertEqual(code, 0)
            self.assertTrue(out["grid"])
            self.assertTrue(out["ime_visible"])
            self.assertEqual(out["image_width"], 720)
            self.assertEqual(out["image_height"], 1600)
            self.assertEqual(out["screen_width"], 1440)
            self.assertEqual(out["screen_height"], 3200)
            self.assertEqual(out["snapshot_id"], "snap1234")
            self.assertEqual(json.loads(reqs[-1]["data"]), {"som": True, "max_width": 900})
            self.assertEqual((work / out["path"]).read_bytes(), b"\xff\xd8\xff\xe0fake-jpeg-payload")
            paths.append(out["path"])
        self.assertEqual(paths[0], ".android-ctl/screen-0.jpg")
        self.assertEqual(paths[9], ".android-ctl/screen-9.jpg")
        self.assertEqual(paths[10], ".android-ctl/screen-0.jpg")
        self.assertEqual(paths[11], ".android-ctl/screen-1.jpg")

        code, _, reqs = self._run_ctl(["screenshot", "--no-grid"], cwd=str(work))
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(reqs[-1]["data"]), {"som": False, "grid": False, "max_width": 900})

        code, _, reqs = self._run_ctl(["screenshot", "--grid"], cwd=str(work))
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(reqs[-1]["data"]), {"som": False, "grid": True, "max_width": 900})

    def test_tap_scroll_input_unicode_and_errors(self):
        code, out, reqs = self._run_ctl(["tap", "--ref", "7", "--snapshot", "abc123"])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(reqs[-1]["data"]), {"ref": 7, "snapshot_id": "abc123"})

        code, out, reqs = self._run_ctl(["scroll", "down", "--distance", "0.7"])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(reqs[-1]["data"]), {"direction": "down", "distance": 0.7, "duration_ms": 320})

        code, out, reqs = self._run_ctl(["input", '你好 "test"', "--norm", "400,950", "--clear", "--enter"])
        self.assertEqual(code, 0)
        self.assertEqual(
            json.loads(reqs[-1]["data"]),
            {"text": '你好 "test"', "clear": True, "enter": True, "norm_x": 400, "norm_y": 950},
        )

        code, out, _ = self._run_ctl(["ui"], mode="err:emergency_stopped")
        self.assertEqual(code, 1)
        self.assertEqual(out["error"], "emergency_stopped")

    def test_notify_send_and_cancel(self):
        code, out, reqs = self._run_ctl(
            ["notify", "持仓提醒", "总收益 +3.2%", "--priority", "high", "--tag", "stock"]
        )
        self.assertEqual(code, 0)
        self.assertTrue(out["ok"])
        self.assertEqual(reqs[-1]["method"], "POST")
        self.assertEqual(reqs[-1]["url"], "http://10.0.2.2:15338/notify")
        self.assertEqual(
            json.loads(reqs[-1]["data"]),
            {
                "title": "持仓提醒",
                "body": "总收益 +3.2%",
                "priority": "high",
                "ongoing": False,
                "auto_cancel": True,
                "tag": "stock",
            },
        )

        code, out, reqs = self._run_ctl(
            ["notify", "send", "--title", "进度", "--body", "已完成 50%", "--id", "2010", "--ongoing", "--no-auto-cancel"]
        )
        self.assertEqual(code, 0)
        self.assertEqual(
            json.loads(reqs[-1]["data"]),
            {
                "title": "进度",
                "body": "已完成 50%",
                "priority": "default",
                "ongoing": True,
                "auto_cancel": False,
                "id": 2010,
            },
        )

        code, out, reqs = self._run_ctl(["notify", "cancel", "--tag", "stock"])
        self.assertEqual(code, 0)
        self.assertEqual(reqs[-1]["url"], "http://10.0.2.2:15338/notify/cancel")
        self.assertEqual(json.loads(reqs[-1]["data"]), {"tag": "stock"})

        code, out, reqs = self._run_ctl(["notify", "cancel", "--all"])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(reqs[-1]["data"]), {"all": True})


if __name__ == "__main__":
    unittest.main()
