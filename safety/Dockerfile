# BricksMela photo safety service (MEDIA-07): nudity model on ONNX Runtime
# and Tesseract OCR. Internal network only; receives decoded pixels, keeps
# nothing. Build: docker build -t bricksmela-safety:<version> backend/safety
FROM python:3.13-slim-trixie

# Pinned packages (all on the SRS licence allow-list): onnxruntime (MIT),
# numpy (BSD-3), tesserocr (MIT; bundles Tesseract, Apache-2.0, and
# Leptonica, BSD-2). No image-parsing library is installed.
COPY requirements.txt /tmp/requirements.txt
RUN pip install --no-cache-dir --require-hashes -r /tmp/requirements.txt || \
    pip install --no-cache-dir -r /tmp/requirements.txt

# The model (AdamCodd/vit-base-nsfw-detector, Apache-2.0, int8 ONNX) and the
# English OCR data (tesseract-ocr/tessdata_fast, Apache-2.0), checked by hash.
ADD --checksum=sha256:d25aa73fe1eec78459e35ff911e2af98f652ee919b48d9c54316c86d5ff435fa \
    https://huggingface.co/AdamCodd/vit-base-nsfw-detector/resolve/main/onnx/model_int8.onnx /models/nsfw_vit_int8.onnx
ADD --checksum=sha256:7d4322bd2a7749724879683fc3912cb542f19906c83bcc1a52132556427170b2 \
    https://github.com/tesseract-ocr/tessdata_fast/raw/main/eng.traineddata /models/eng.traineddata

COPY server.py /app/server.py
RUN chmod 0444 /models/* /app/server.py && useradd --system --uid 10001 safety
USER 10001
ENV SAFETY_MODEL=/models/nsfw_vit_int8.onnx SAFETY_TESSDATA=/models SAFETY_ADDR=0.0.0.0:8090 \
    SAFETY_THREADS=2 PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=5s CMD python -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8090/healthz', timeout=4)"
ENTRYPOINT ["python", "/app/server.py"]
