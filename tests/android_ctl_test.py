import http.server
import json
import os
import pathlib
import subprocess
import tempfile
import threading
import unittest
import urllib.parse

ROOT = pathlib.Path(__file__).resolve().parents[1]
SOURCE = ROOT / "tests" / "skills" / "android-control" / "src" / "android-ctl.c"
JPEG = b"\xff\xd8\xff\xe0fake\x00jpeg\xff\xd9"
IMAGE_ENDPOINTS = {"/screenshot", "/batch", "/wait-change"}


class ControlHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def do_GET(self):
        self.respond()

    def do_POST(self):
        self.respond()

    def respond(self):
        server = self.server
        payload = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        server.requests.append((
            self.command, self.path, self.headers.get("X-Mass-Session-Id"),
            json.loads(payload) if payload else None,
        ))
        path = urllib.parse.urlsplit(self.path).path
        status, response = server.error or (200, {"ok": True})
        headers = {"Content-Type": "application/json"}
        if status == 200 and path in IMAGE_ENDPOINTS:
            data = JPEG
            headers.update({
                "Content-Type": "image/jpeg",
                "X-Mass-Width": "720",
                "X-Mass-Height": "1600",
                "X-Mass-Screen-Width": "1440",
                "X-Mass-Screen-Height": "3200",
                "X-Mass-Package": "com.tencent.mm",
                "X-Mass-Ime-Visible": "true",
                "X-Mass-Snapshot-Id": "snap1234",
                "X-Mass-Nodes": "0",
                "X-Mass-Som": "false",
                "X-Mass-Grid": "true",
                "X-Mass-Frame-Id": "frame-1",
                "X-Mass-Elapsed-Ms": "420",
            })
        else:
            data = json.dumps(response).encode()
        self.send_response(status)
        for key, value in headers.items():
            self.send_header(key, value)
        self.send_header("Content-Length", str(len(data)))
        self.send_header("Connection", "close")
        try:
            self.end_headers()
            if server.truncate:
                data = data[:-2]
            for offset in range(0, len(data), 3):
                self.wfile.write(data[offset:offset + 3])
        except (BrokenPipeError, ConnectionResetError):
            pass


class AndroidCtlTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        build = cls.enterClassContext(tempfile.TemporaryDirectory())
        cls.binary = pathlib.Path(build) / "android-ctl"
        subprocess.run(
            [os.environ.get("CC", "cc"), "-std=c11", "-Wall", "-Wextra", "-Werror",
             "-O2", str(SOURCE), "-lm", "-o", str(cls.binary)],
            check=True,
        )
        cls.server = cls.enterClassContext(http.server.ThreadingHTTPServer(("127.0.0.1", 0), ControlHandler))
        thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        thread.start()
        cls.addClassCleanup(thread.join)
        cls.addClassCleanup(cls.server.shutdown)

    def setUp(self):
        self.workspace = pathlib.Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.server.requests = []
        self.server.error = None
        self.server.truncate = False

    def run_ctl(self, *args, code=0):
        env = {
            "MASS_SESSION_ID": "sess_test_123",
            "ANDROID_CTL_URL": f"http://127.0.0.1:{self.server.server_port}",
        }
        proc = subprocess.run(
            [str(self.binary), *args], cwd=self.workspace, env=env,
            capture_output=True, text=True, timeout=5, check=False,
        )
        self.assertEqual(proc.returncode, code, proc.stderr or proc.stdout)
        return json.loads(proc.stdout)

    def test_all_existing_json_commands(self):
        cases = [
            (("status",), "GET", "/status", None),
            (("ui", "--all", "--max-nodes", "42"), "GET", "/ui?interactive_only=false&max_nodes=42", None),
            (("tap", "--ref", "7", "--snapshot", "abc123"), "POST", "/tap", {"ref": 7, "snapshot_id": "abc123"}),
            (("tap", "--norm", "310,600.5"), "POST", "/tap", {"norm_x": 310, "norm_y": 600.5}),
            (("long-press", "--id", "target"), "POST", "/long-press", {"id": "target", "duration_ms": 800}),
            (("swipe", "1,2", "3,4", "--fling", "--hold-ms", "120"), "POST", "/swipe",
             {"x1": 1, "y1": 2, "x2": 3, "y2": 4, "fling": True, "hold_end_ms": 120}),
            (("scroll", "down", "--distance", "0.7", "--ms", "320", "--until-text", "项目", "--max-steps", "6"),
             "POST", "/swipe", {"direction": "down", "distance": .7, "fling": False, "duration_ms": 320,
                                "until_text": "项目", "max_steps": 6}),
            (("input", '你好 "test"\n\\\t', "--norm", "400,950", "--clear", "--enter"), "POST", "/input",
             {"text": '你好 "test"\n\\\t', "clear": True, "enter": True, "norm_x": 400, "norm_y": 950}),
            (("key", "back"), "POST", "/key", {"key": "back"}),
            (("app", "list", "--query", "象棋 +"), "GET",
             "/apps?query=" + urllib.parse.quote("象棋 +", safe=""), None),
            (("app", "open", "天天象棋"), "POST", "/app/open", {"target": "天天象棋"}),
            (("app", "current"), "GET", "/status", None),
            (("app", "return"), "POST", "/app/return", {}),
            (("wait", "--text", "结果", "--pkg", "app", "--idle", "--timeout", "8"), "POST", "/wait",
             {"text": "结果", "package": "app", "idle": True, "timeout_sec": 8}),
            (("notify", "持仓提醒", "总收益 +3.2%", "--tag", "stock"), "POST", "/notify",
             {"title": "持仓提醒", "body": "总收益 +3.2%", "priority": "default", "ongoing": False,
              "auto_cancel": True, "tag": "stock"}),
            (("notify", "send", "--title", "进度", "--body", "50%", "--priority", "high", "--ongoing",
              "--no-auto-cancel", "--id", "2010"), "POST", "/notify",
             {"title": "进度", "body": "50%", "priority": "high", "ongoing": True, "auto_cancel": False, "id": 2010}),
            (("notify", "cancel", "--id", "2010"), "POST", "/notify/cancel", {"id": 2010}),
            (("notify", "--cancel", "--all", "--tag", "stock"), "POST", "/notify/cancel", {"all": True, "tag": "stock"}),
        ]
        for args, method, path, payload in cases:
            with self.subTest(args=args):
                self.assertTrue(self.run_ctl(*args)["ok"])
                self.assertEqual(self.server.requests[-1], (method, path, "sess_test_123", payload))
        self.run_ctl("--session", "override", "status")
        self.assertEqual(self.server.requests[-1][2], "override")

    def test_screenshot_ring_and_metadata(self):
        for i in range(12):
            result = self.run_ctl("screenshot", "--som")
            self.assertEqual(result["path"], f".android-ctl/screen-{i % 10}.jpg")
            for key, value in {
                "image_width": 720, "image_height": 1600, "screen_width": 1440, "screen_height": 3200,
                "snapshot_id": "snap1234", "frame_id": "frame-1", "grid": True, "ime_visible": True,
                "size": len(JPEG),
            }.items():
                self.assertEqual(result[key], value)
            self.assertEqual((self.workspace / result["path"]).read_bytes(), JPEG)
            self.assertEqual(self.server.requests[-1][3], {"som": True, "max_width": 900})
        result = self.run_ctl("screenshot", "--no-grid", "--out", "shots/custom.jpg", "--max-width", "640")
        self.assertEqual(result["path"], "shots/custom.jpg")
        self.assertEqual(self.server.requests[-1][3], {"som": False, "grid": False, "max_width": 640})
        self.assertEqual((self.workspace / result["path"]).read_bytes(), JPEG)
        keys = list(result.keys())
        self.assertLess(keys.index("frame_id"), keys.index("tip"))
        self.assertLess(len(json.dumps(result)), 480)

    def test_batch_and_wait_change_each_use_one_request(self):
        batch = self.run_ctl("batch", "--tap", "300,400", "--delay-ms", "150", "--tap", "310,410",
                             "--delay-ms", "250", "--screenshot", "--max-width", "640")
        self.assertEqual(self.server.requests, [("POST", "/batch", "sess_test_123", {
            "actions": [{"type": "tap", "norm_x": 300, "norm_y": 400}, {"type": "delay", "ms": 150},
                        {"type": "tap", "norm_x": 310, "norm_y": 410}, {"type": "delay", "ms": 250},
                        {"type": "screenshot", "max_width": 640, "som": False}],
        })])
        self.assertEqual(batch["frame_id"], "frame-1")
        self.server.requests.clear()
        changed = self.run_ctl("wait-change", "--since", batch["frame_id"], "--region", "20,265,980,745",
                               "--timeout", "30", "--no-grid", "--out", "next.jpg")
        self.assertEqual(self.server.requests, [("POST", "/wait-change", "sess_test_123", {
            "since": "frame-1", "region": [20, 265, 980, 745], "timeout_sec": 30,
            "max_width": 900, "som": False, "grid": False,
        })])
        self.assertTrue(changed["changed"])
        self.assertEqual(changed["elapsed_ms"], 420)
        self.assertEqual((self.workspace / "next.jpg").read_bytes(), JPEG)

    def test_errors_leave_existing_screenshot_untouched_and_do_not_retry(self):
        screenshot = self.workspace / "previous.jpg"
        screenshot.write_bytes(b"old image")
        self.server.truncate = True
        self.assertEqual(self.run_ctl("screenshot", "--out", screenshot.name, code=1)["error"], "connection_failed")
        self.assertEqual(screenshot.read_bytes(), b"old image")
        self.assertEqual(len(self.server.requests), 1)
        self.server.truncate = False
        self.server.error = 403, {"ok": False, "error": "emergency_stopped", "failed_index": 2, "completed_taps": 1}
        reply = self.run_ctl("batch", "--tap", "300,400", "--delay-ms", "150", "--tap", "310,410",
                             "--screenshot", code=1)
        self.assertEqual(reply, self.server.error[1])
        self.assertEqual(len(self.server.requests), 2)
        self.server.error = 408, {"ok": False, "error": "wait_timeout"}
        self.assertEqual(self.run_ctl("wait-change", "--since", "frame-1", "--region", "0,0,1000,1000",
                                      "--out", screenshot.name, code=1), self.server.error[1])
        self.assertEqual(screenshot.read_bytes(), b"old image")

    def test_invalid_options_do_not_send_request(self):
        self.assertEqual(self.run_ctl("tap", "--norm", " ,2", code=1)["error"], "bad_request")
        self.assertEqual(self.run_ctl("batch", "--tap", "3,4", code=1)["error"], "bad_request")
        self.assertEqual(self.run_ctl("wait-change", "--since", "frame-1", code=1)["error"], "bad_request")
        self.assertEqual(self.server.requests, [])


if __name__ == "__main__":
    unittest.main()
