"""Generic ONNX model runner. Executes models on float32 tensors; knows nothing about what they do.

POST /v1/run/<model>   body: raw little-endian float32 tensor, header X-Shape: 1,3,640,640
                       200: raw float32 of the model's first output, header X-Shape
                       503 {"error":"model_missing"} if no weights are deployed for <model>
GET  /healthz          {"models": {"moire": true, "yolo": false}}

Internal service: expose it only on the private network. Weights live in $MODELS_DIR/<model>.onnx.
"""
import json
import logging
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import onnxruntime as ort

MODELS = ("moire", "yolo")
MAX_BODY = 8 << 20  # a 3x640x640 float32 tensor is 4.9 MB
log = logging.getLogger("modelrunner")


def load_models(models_dir, threads=2):
    opts = ort.SessionOptions()
    opts.intra_op_num_threads = threads
    opts.inter_op_num_threads = 1
    sessions = {}
    for name in MODELS:
        path = os.path.join(models_dir, name + ".onnx")
        if os.path.isfile(path):
            sessions[name] = ort.InferenceSession(path, opts, providers=["CPUExecutionProvider"])
            log.info("loaded %s from %s", name, path)
        else:
            log.warning("no weights for %s at %s (checks using it will be skipped)", name, path)
    return sessions


def make_handler(sessions):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):  # route access logs through logging, never print bodies
            log.info("%s %s", self.command, self.path)

        def _json(self, status, obj, close=False):
            body = json.dumps(obj).encode()
            self.send_response(status)
            if close:  # unread request bytes remain on the socket: this connection cannot be reused
                self.close_connection = True
                self.send_header("Connection", "close")
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == "/healthz":
                return self._json(200, {"models": {m: m in sessions for m in MODELS}})
            self._json(404, {"error": "not_found"})

        def do_POST(self):
            # Always consume a bounded request body before answering, so an error reply never
            # leaves unread bytes behind on a keep-alive connection.
            length = int(self.headers.get("Content-Length") or 0)
            if length <= 0 or length > MAX_BODY:
                return self._json(413, {"error": "bad_body_size"}, close=True)
            body = self.rfile.read(length)
            parts = self.path.strip("/").split("/")
            if len(parts) != 3 or parts[:2] != ["v1", "run"]:
                return self._json(404, {"error": "not_found"})
            name = parts[2]
            if name not in MODELS:
                return self._json(404, {"error": "unknown_model"})
            session = sessions.get(name)
            if session is None:
                return self._json(503, {"error": "model_missing"})
            try:
                shape = [int(x) for x in self.headers.get("X-Shape", "").split(",")]
                if not shape or any(d <= 0 for d in shape) or int(np.prod(shape)) * 4 != len(body):
                    raise ValueError("shape does not match body")
                expected = session.get_inputs()[0].shape
                if len(expected) != len(shape) or any(isinstance(e, int) and e != s for e, s in zip(expected, shape)):
                    raise ValueError("shape does not match the model input %s" % (expected,))
                x = np.frombuffer(body, dtype="<f4").reshape(shape)
            except (ValueError, TypeError) as e:
                return self._json(400, {"error": "bad_request", "detail": str(e)})
            try:
                out = session.run(None, {session.get_inputs()[0].name: x})[0]
            except Exception:  # never leak internals to the caller
                log.exception("inference failed for %s", name)
                return self._json(500, {"error": "inference_failed"})
            data = np.ascontiguousarray(out, dtype="<f4").tobytes()
            self.send_response(200)
            self.send_header("Content-Type", "application/octet-stream")
            self.send_header("X-Shape", ",".join(str(d) for d in out.shape))
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    return Handler


def serve(models_dir, host="0.0.0.0", port=8090, threads=2):
    server = ThreadingHTTPServer((host, port), make_handler(load_models(models_dir, threads)))
    server.daemon_threads = True
    return server


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO, format='{"level":"%(levelname)s","service":"modelrunner","msg":"%(message)s"}')
    srv = serve(os.environ.get("MODELS_DIR", "/models"), port=int(os.environ.get("PORT", "8090")),
                threads=int(os.environ.get("ORT_THREADS", "2")))
    log.info("listening on %s", srv.server_address)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        sys.exit(0)
