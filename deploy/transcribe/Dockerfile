# Ratchet speech-to-text service (CohereLabs/cohere-transcribe-2.0).
#
# A Transformers FastAPI container exposing the OpenAI-compatible
# /v1/audio/transcriptions endpoint for Ratchet's `internal/transcribe` client.
# Builds against CUDA 12.6 and bundles CUDA-enabled torch from PyPI.

FROM nvidia/cuda:12.6.3-cudnn-runtime-ubuntu24.04

ENV DEBIAN_FRONTEND=noninteractive \
    PIP_NO_CACHE_DIR=1 \
    HF_HOME=/root/.cache/huggingface

RUN apt-get update && apt-get install -y --no-install-recommends \
        ffmpeg git curl ca-certificates python3 python3-venv \
    && rm -rf /var/lib/apt/lists/*

# uv for fast, deterministic Python environment installs.
COPY --from=ghcr.io/astral-sh/uv:latest /uv /usr/local/bin/uv

RUN uv venv /opt/venv && \
    uv pip install --python /opt/venv/bin/python \
        torch numpy accelerate safetensors soundfile librosa \
        "huggingface_hub[hf_xet]" fastapi "uvicorn[standard]" python-multipart \
        "transformers[audio] @ git+https://github.com/huggingface/transformers"

COPY server.py /app/server.py

WORKDIR /app
EXPOSE 8000

CMD ["/opt/venv/bin/uvicorn", "server:app", "--host", "0.0.0.0", "--port", "8000"]
