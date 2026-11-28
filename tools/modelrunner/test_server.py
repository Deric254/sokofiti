import http.client
import json
import os
import tempfile
import threading
import unittest
import urllib.error
import urllib.request

import numpy as np

import make_test_models
import server


def post(url, body, shape=None, headers=None):
    h = {"Content-Type": "application/octet-stream"}
    if shape is not None:
        h["X-Shape"] = ",".join(map(str, shape))
    h.update(headers or {})
    req = urllib.request.Request(url, data=body, headers=h, method="POST")
    try:
        with urllib.request.urlopen(req) as r:
            return r.status, r.read(), r.headers
    except urllib.error.HTTPError as e:
        return e.code, e.read(), e.headers


class RunnerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.mkdtemp()
        make_test_models.write(cls.dir, ("moire",))  # yolo deliberately absent
        cls.srv = server.serve(cls.dir, host="127.0.0.1", port=0, threads=1)
        cls.base = "http://127.0.0.1:%d" % cls.srv.server_address[1]
        threading.Thread(target=cls.srv.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.srv.shutdown()

    def run_moire(self, value):
        x = np.full((1, 3, 224, 224), value, dtype="<f4")
        return post(self.base + "/v1/run/moire", x.tobytes(), x.shape)

    def test_inference_matches_numpy(self):
        for v in (0.0, 2.0, -3.0):
            status, body, headers = self.run_moire(v)
            self.assertEqual(status, 200)
            self.assertEqual(headers["X-Shape"], "1,1")
            self.assertAlmostEqual(float(np.frombuffer(body, "<f4")[0]), 1 / (1 + np.exp(-v)), places=5)

    def test_missing_model_is_503_model_missing(self):
        status, body, _ = post(self.base + "/v1/run/yolo", b"\0" * 16, (1, 4))
        self.assertEqual((status, json.loads(body)["error"]), (503, "model_missing"))

    def test_rejects_bad_requests(self):
        ok = np.zeros((1, 3, 224, 224), "<f4")
        cases = {
            "unknown model": (self.base + "/v1/run/nope", ok.tobytes(), ok.shape, 404),
            "missing shape": (self.base + "/v1/run/moire", ok.tobytes(), None, 400),
            "shape/body mismatch": (self.base + "/v1/run/moire", ok.tobytes(), (1, 3, 224, 225), 400),
            "wrong model input": (self.base + "/v1/run/moire", np.zeros((1, 3, 100, 100), "<f4").tobytes(), (1, 3, 100, 100), 400),
            "negative dim": (self.base + "/v1/run/moire", b"\0" * 16, (-1, 4), 400),
            "garbage shape": (self.base + "/v1/run/moire", b"\0" * 16, None, 400),
        }
        for name, (url, body, shape, want) in cases.items():
            headers = {"X-Shape": "a,b"} if name == "garbage shape" else None
            self.assertEqual(post(url, body, shape, headers)[0], want, name)

    def test_rejects_oversized_and_empty_bodies(self):
        self.assertEqual(post(self.base + "/v1/run/moire", b"", (1,))[0], 413)
        # Declare a huge body without sending it: the server must refuse from the header alone.
        conn = http.client.HTTPConnection("127.0.0.1", self.srv.server_address[1])
        conn.putrequest("POST", "/v1/run/moire")
        conn.putheader("Content-Length", str(server.MAX_BODY + 1))
        conn.endheaders()
        resp = conn.getresponse()
        self.assertEqual((resp.status, resp.getheader("Connection")), (413, "close"))
        conn.close()

    def test_error_replies_do_not_corrupt_a_reused_connection(self):
        conn = http.client.HTTPConnection("127.0.0.1", self.srv.server_address[1])
        body = np.zeros((1, 3, 224, 224), "<f4").tobytes()
        for path, want in (("/v1/run/nope", 404), ("/v1/run/moire", 200), ("/nowhere", 404), ("/v1/run/moire", 200)):
            conn.request("POST", path, body, {"X-Shape": "1,3,224,224"})
            r = conn.getresponse()
            r.read()
            self.assertEqual(r.status, want, path)
        conn.close()

    def test_healthz_reports_loaded_models(self):
        with urllib.request.urlopen(self.base + "/healthz") as r:
            self.assertEqual(json.load(r), {"models": {"moire": True, "yolo": False}})

    def test_survives_concurrent_requests(self):
        results = []
        def call():
            results.append(self.run_moire(1.0)[0])
        ts = [threading.Thread(target=call) for _ in range(12)]
        [t.start() for t in ts]
        [t.join() for t in ts]
        self.assertEqual(results, [200] * 12)


if __name__ == "__main__":
    unittest.main()
