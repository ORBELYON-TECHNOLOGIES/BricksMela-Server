"""BricksMela photo safety service (SRS MEDIA-07).

An internal HTTP service run by the worker's stack: an open-source nudity
model (AdamCodd/vit-base-nsfw-detector, Apache-2.0, int8 ONNX) on ONNX Runtime
(MIT) and Tesseract OCR (Apache-2.0, through tesserocr, MIT).

The worker sends decoded pixels only - never an uploaded file - so this
service parses no untrusted image format:

    POST /check?w=W&h=H
    body: 384*384*3 bytes (model input, packed RGB)
          followed by W*H*3 bytes (the photo at its own size, packed RGB)
    200:  {"nsfw": 0.0-1.0, "text": "..."}

    GET /healthz -> 200 "ok"

The worker decides what is flagged (thresholds are Super Admin settings). The
service keeps nothing and logs no image content. It must only be reachable
on the internal network.
"""

import json
import logging
import os
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlparse

import numpy as np
import onnxruntime as ort
import tesserocr

MODEL_SIDE = 384
MAX_SIDE = int(os.environ.get("SAFETY_MAX_SIDE", "2048"))
MODEL_PATH = os.environ.get("SAFETY_MODEL", "/models/nsfw_vit_int8.onnx")
TESSDATA = os.environ.get("SAFETY_TESSDATA", "/models")
NSFW_INDEX = int(os.environ.get("SAFETY_NSFW_INDEX", "1"))  # id2label: 0 sfw, 1 nsfw
THREADS = int(os.environ.get("SAFETY_THREADS", "2"))
ADDR = os.environ.get("SAFETY_ADDR", "0.0.0.0:8090")

log = logging.getLogger("safety")


def load_model(path):
    opts = ort.SessionOptions()
    opts.intra_op_num_threads = THREADS
    opts.inter_op_num_threads = 1
    session = ort.InferenceSession(path, sess_options=opts, providers=["CPUExecutionProvider"])
    inp = session.get_inputs()[0]
    out = session.get_outputs()[0]
    if len(inp.shape) != 4 or out.shape[-1] != 2:
        raise SystemExit(f"unexpected model: input {inp.shape}, output {out.shape}")
    return session, inp.name


class Checker:
    """One model session shared by all threads (ONNX Runtime sessions are
    thread-safe for inference) and one Tesseract engine per thread."""

    def __init__(self, model_path, tessdata):
        self.session, self.input = load_model(model_path)
        self.tessdata = tessdata
        self.local = threading.local()

    def _ocr_api(self):
        api = getattr(self.local, "api", None)
        if api is None:
            api = tesserocr.PyTessBaseAPI(path=self.tessdata, lang="eng", psm=tesserocr.PSM.SPARSE_TEXT)
            # Phone photos carry no reliable DPI; a fixed one keeps Tesseract
            # from guessing a tiny resolution for large text.
            api.SetVariable("user_defined_dpi", "300")
            self.local.api = api
        return api

    def nsfw(self, rgb):
        """rgb: uint8 array (384, 384, 3). Returns P(nsfw)."""
        x = rgb.astype(np.float32) / 255.0
        x = (x - 0.5) / 0.5  # the model's mean and std are 0.5
        x = np.ascontiguousarray(x.transpose(2, 0, 1)[np.newaxis])  # NCHW
        logits = self.session.run(None, {self.input: x})[0][0].astype(np.float64)
        e = np.exp(logits - logits.max())
        return float(e[NSFW_INDEX] / e.sum())

    def text(self, rgb):
        """rgb: uint8 array (h, w, 3). Returns OCR text."""
        h, w, _ = rgb.shape
        api = self._ocr_api()
        api.SetImageBytes(rgb.tobytes(), w, h, 3, w * 3)
        return api.GetUTF8Text().strip()

    def check(self, body, w, h):
        model = MODEL_SIDE * MODEL_SIDE * 3
        if len(body) != model + w * h * 3:
            raise ValueError("body size does not match w and h")
        small = np.frombuffer(body, dtype=np.uint8, count=model).reshape(MODEL_SIDE, MODEL_SIDE, 3)
        full = np.frombuffer(body, dtype=np.uint8, offset=model).reshape(h, w, 3)
        return {"nsfw": round(self.nsfw(small), 6), "text": self.text(full)}


def handler(checker):
    class Handler(BaseHTTPRequestHandler):
        server_version = "bm-safety"
        sys_version = ""
        timeout = 30

        def _send(self, status, payload, content_type="application/json"):
            data = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            if self.path == "/healthz":
                return self._send(200, b"ok", "text/plain")
            self._send(404, {"error": "not found"})

        def do_POST(self):
            url = urlparse(self.path)
            if url.path != "/check":
                return self._send(404, {"error": "not found"})
            try:
                q = parse_qs(url.query)
                w, h = int(q["w"][0]), int(q["h"][0])
                length = int(self.headers.get("Content-Length", "-1"))
            except (KeyError, ValueError):
                return self._send(400, {"error": "w, h and Content-Length are required"})
            expected = MODEL_SIDE * MODEL_SIDE * 3 + w * h * 3
            if not (0 < w <= MAX_SIDE and 0 < h <= MAX_SIDE) or length != expected:
                return self._send(400, {"error": "bad size"})
            body = self.rfile.read(length)
            started = time.monotonic()
            try:
                result = checker.check(body, w, h)
            except ValueError as e:
                return self._send(400, {"error": str(e)})
            except Exception:  # never leak internals; the worker retries
                log.exception("check failed")
                return self._send(500, {"error": "check failed"})
            log.info("checked %dx%d in %.0f ms", w, h, (time.monotonic() - started) * 1000)
            self._send(200, result)

        def log_message(self, fmt, *args):  # access log without query or content
            log.debug("%s %s", self.command, urlparse(self.path).path)

    return Handler


def main():
    logging.basicConfig(level=logging.INFO, format='{"level":"%(levelname)s","msg":"%(message)s"}')
    checker = Checker(MODEL_PATH, TESSDATA)
    host, port = ADDR.rsplit(":", 1)
    server = ThreadingHTTPServer((host, int(port)), handler(checker))
    server.daemon_threads = True
    log.info("photo safety service on %s", ADDR)
    server.serve_forever()


if __name__ == "__main__":
    main()
