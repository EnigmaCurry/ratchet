"""FastAPI server for CohereLabs/cohere-transcribe-2.0 speech-to-text.

Exposes an OpenAI-compatible subset (GET /v1/models, POST /v1/audio/transcriptions)
so Ratchet's `internal/transcribe` client can reach it directly, plus a few
Cohere-specific extras (transcript_mode, /v1/unload, idle VRAM unloading).

Audio is accepted in any browser format (webm/opus, ogg/opus, mp4, wav, mp3,
flac) and resampled to 16 kHz mono float32 with ffmpeg before inference.
"""

import asyncio
import gc
import io
import os
import subprocess
import threading
import time

import numpy as np
import soundfile as sf
import torch
from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse, PlainTextResponse
from transformers import AutoModelForSpeechSeq2Seq, AutoProcessor

MODEL_ID = os.environ.get("COHERE_ASR_MODEL", "CohereLabs/cohere-transcribe-2.0")
DEFAULT_TRANSCRIPT_MODE = os.environ.get("COHERE_ASR_TRANSCRIPT_MODE", "clean")
DEFAULT_LANGUAGE = os.environ.get("COHERE_ASR_DEFAULT_LANGUAGE", "")
DTYPE_ENV = os.environ.get("COHERE_ASR_DTYPE", "auto")
PRELOAD = os.environ.get("COHERE_ASR_PRELOAD", "1") == "1"
IDLE_UNLOAD_SECONDS = int(os.environ.get("COHERE_ASR_IDLE_UNLOAD_SECONDS", "0") or "0")
API_KEY = os.environ.get("COHERE_ASR_API_KEY", "")

_model_lock = threading.Lock()
model = None
processor = None
last_used = 0.0


def resolve_dtype():
    d = DTYPE_ENV.strip().lower()
    if d == "float32":
        return torch.float32
    if d == "float16":
        return torch.float16
    if d == "bfloat16":
        return torch.bfloat16
    if torch.cuda.is_available():
        return torch.bfloat16 if torch.cuda.is_bf16_supported() else torch.float16
    return torch.float32


def load_model_locked():
    """Load the model + processor. Caller must hold _model_lock."""
    global model, processor
    dtype = resolve_dtype()
    model = AutoModelForSpeechSeq2Seq.from_pretrained(MODEL_ID, dtype=dtype)
    model.eval()
    if torch.cuda.is_available():
        model = model.to("cuda")
    processor = AutoProcessor.from_pretrained(MODEL_ID)


def ensure_model():
    global model
    if model is not None:
        return
    with _model_lock:
        if model is None:
            load_model_locked()


def unload_model():
    """Drop the model and free VRAM, reloading lazily on the next request."""
    global model, processor
    with _model_lock:
        if model is not None:
            del model
            model = None
            processor = None
            gc.collect()
            if torch.cuda.is_available():
                torch.cuda.empty_cache()


def decode_audio(raw: bytes) -> np.ndarray:
    """Decode arbitrary audio bytes into 16 kHz mono float32 samples.

    16 kHz mono 16-bit WAV windows (the live streaming fast path) are decoded
    in-memory with soundfile and never spawn an ffmpeg subprocess.
    """
    if len(raw) > 44 and raw[:4] == b"RIFF" and raw[8:12] == b"WAVE":
        try:
            audio, sr = sf.read(io.BytesIO(raw), dtype="float32", always_2d=False)
            if audio.ndim == 2:
                audio = audio.mean(axis=1)
            if sr == 16000:
                return np.ascontiguousarray(audio, dtype=np.float32)
        except Exception:
            pass

    proc = subprocess.run(
        ["ffmpeg", "-nostdin", "-v", "error", "-i", "pipe:0",
         "-ac", "1", "-ar", "16000", "-f", "f32le", "pipe:1"],
        input=raw,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if proc.returncode != 0:
        raise HTTPException(status_code=400, detail="ffmpeg decode failed")
    return np.frombuffer(proc.stdout, dtype=np.float32).copy()


def _respond(text: str, lang: str, response_format: str):
    if response_format == "text":
        return PlainTextResponse(text)
    return {"text": text, "language": lang or "auto", "model": MODEL_ID}


async def idle_unload_loop():
    while True:
        await asyncio.sleep(max(1, IDLE_UNLOAD_SECONDS))
        with _model_lock:
            idle = model is not None and time.monotonic() - last_used >= IDLE_UNLOAD_SECONDS
        if idle:
            unload_model()


async def lifespan(_app: FastAPI):
    idle_task = None
    if PRELOAD:
        threading.Thread(target=ensure_model, daemon=True).start()
    if IDLE_UNLOAD_SECONDS > 0:
        idle_task = asyncio.create_task(idle_unload_loop())
    yield
    if idle_task is not None:
        idle_task.cancel()
    unload_model()


app = FastAPI(title="Ratchet Cohere Transcribe", lifespan=lifespan)


@app.middleware("http")
async def auth_middleware(request: Request, call_next):
    if API_KEY and request.url.path.startswith("/v1/"):
        auth = request.headers.get("Authorization", "")
        if auth != "Bearer " + API_KEY:
            return JSONResponse(status_code=401, content={"error": "unauthorized"})
    return await call_next(request)


@app.get("/healthz")
async def healthz():
    return {"ok": True, "model": MODEL_ID, "loaded": model is not None}


@app.get("/v1/models")
async def list_models():
    return {"object": "list", "data": [{"id": MODEL_ID, "object": "model", "owned_by": "ratchet"}]}


@app.post("/v1/unload")
async def unload():
    unload_model()
    return {"unloaded": True}


def _run_transcription(raw: bytes, lang: str, mode: str, want_words: bool):
    global last_used
    audio_16k = decode_audio(raw)
    if audio_16k.size < 800:
        return "", []

    with _model_lock:
        if model is None:
            load_model_locked()
        inputs = processor.apply_transcription_request(
            audio_16k,
            language=lang or None,
            transcript_mode=mode,
        ).to(model.device, dtype=model.dtype)
        with torch.inference_mode():
            if want_words:
                outputs = model.generate(**inputs, return_alignment_logits=True)
                seqs = outputs.sequences
            else:
                outputs = model.generate(**inputs)
                seqs = outputs
        decode_kwargs = {"skip_special_tokens": True}
        chunk_idx = inputs.get("audio_chunk_index")
        if chunk_idx is not None:
            decode_kwargs["audio_chunk_index"] = chunk_idx
        transcripts = processor.decode(seqs, **decode_kwargs)
        text = (transcripts[0] if transcripts else "").strip()
        words = []
        if want_words and text:
            try:
                align_kwargs = {}
                if lang:
                    align_kwargs["language"] = lang
                if chunk_idx is not None:
                    align_kwargs["audio_chunk_index"] = chunk_idx
                aligned = processor.align_word_timestamps(
                    transcripts,
                    outputs.alignment_logits,
                    inputs["attention_mask"],
                    **align_kwargs,
                )
                words = aligned[0].get("chunks", []) if aligned else []
            except Exception:
                words = []
        last_used = time.monotonic()
    return text, words


@app.post("/v1/audio/transcriptions")
async def transcribe(request: Request):
    form = await request.form()
    file = form.get("file") or form.get("audio")
    if file is None:
        raise HTTPException(status_code=400, detail="missing audio file")
    raw = await file.read()

    language = str(form.get("language") or "").strip()
    transcript_mode = str(form.get("transcript_mode") or "").strip()
    response_format = str(form.get("response_format") or "json").strip()

    lang = language or DEFAULT_LANGUAGE
    mode = transcript_mode or DEFAULT_TRANSCRIPT_MODE
    if mode not in ("clean", "verbatim"):
        mode = "clean"

    want_words = response_format == "verbose_json"
    text, words = await asyncio.to_thread(_run_transcription, raw, lang, mode, want_words)
    if not text and not want_words:
        return _respond("", lang or "auto", response_format)

    if response_format == "text":
        return PlainTextResponse(text)

    result = {"text": text, "language": lang or "auto", "model": MODEL_ID}
    if want_words:
        result["words"] = words
    return result
