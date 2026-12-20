#!/usr/bin/env python3
"""Ratchet's live Shader view server.

Written into the Pod by Ratchet's shader_view tool (and replaced each time it
runs), and run as the Pod service the tool declares. It listens on loopback
only; Ratchet's preview proxy brings it to the Pod owner's Webview tile.

It serves the viewer page (index.html, live.js, shader-guard.js, config.js
from its own folder) and one thing more: GET /src?path=/workspace/... answers
with that file's text, for the page to draw and to reload when it changes
(ETag / If-None-Match). It lists nothing, and reads only regular files inside
/workspace (symlinks resolved), never /workspace/.ratchet, of at most 64 KiB.

A running service keeps its Pod awake, so it exits by itself (status 0, which
its restart policy leaves alone) once nothing has asked it for anything for
--idle-exit seconds: the page asks every second while it is shown, and a
Webview tile that finds it stopped offers to start it again.
"""

import argparse
import os
import stat
import sys
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = "/workspace"  # where /workspace is; --workspace changes it (for tests)
LAST_REQUEST = time.monotonic()
MAX_SOURCE_BYTES = 64 << 10
MAX_PATH = 1024

PAGES = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/index.html": ("index.html", "text/html; charset=utf-8"),
    "/live.js": ("live.js", "text/javascript; charset=utf-8"),
    "/shader-guard.js": ("shader-guard.js", "text/javascript; charset=utf-8"),
    "/config.js": ("config.js", "text/javascript; charset=utf-8"),
}

CSP = (
    "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; "
    "connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'"
)


def resolve(raw):
    """The real path of a shader file the page may read, or (None, why).

    raw is the path as the page names it (/workspace/...); with --workspace
    the same names are looked up under that folder instead."""
    if not raw or len(raw) > MAX_PATH or "\0" in raw:
        return None, "path is missing or too long"
    if not raw.startswith("/workspace/"):
        return None, "path must be inside /workspace"
    real = os.path.realpath(ROOT + raw[len("/workspace"):])
    if not real.startswith(ROOT + "/"):
        return None, "path must be inside /workspace"
    reserved = ROOT + "/.ratchet"
    if real == reserved or real.startswith(reserved + "/"):
        return None, "/workspace/.ratchet is Ratchet's own"
    try:
        st = os.stat(real)
    except FileNotFoundError:
        return None, "file not found"
    except OSError as e:
        return None, "cannot read it (%s)" % e.strerror
    if not stat.S_ISREG(st.st_mode):
        return None, "not a regular file"
    return (real, st), ""


class Handler(BaseHTTPRequestHandler):
    server_version = "ratchet-shader-view"
    sys_version = ""

    def do_GET(self):
        self.answer(True)

    def do_HEAD(self):
        self.answer(False)

    def send(self, code, body, ctype="text/plain; charset=utf-8", extra=None, with_body=True):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header("Referrer-Policy", "no-referrer")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        if with_body and body:
            self.wfile.write(body)

    def answer(self, with_body):
        global LAST_REQUEST
        LAST_REQUEST = time.monotonic()
        u = urllib.parse.urlsplit(self.path)
        if u.path in PAGES:
            name, ctype = PAGES[u.path]
            try:
                with open(os.path.join(HERE, name), "rb") as f:
                    body = f.read()
            except OSError:
                return self.send(404, b"missing: run the shader_view tool again\n", with_body=with_body)
            extra = {"Content-Security-Policy": CSP} if name == "index.html" else None
            return self.send(200, body, ctype, extra, with_body)
        if u.path == "/src":
            raw = urllib.parse.parse_qs(u.query).get("path", [""])[0]
            found, why = resolve(raw)
            if not found:
                return self.send(404, (why + "\n").encode(), with_body=with_body)
            real, st = found
            if st.st_size > MAX_SOURCE_BYTES:
                return self.send(413, b"shader file is larger than 64 KiB\n", with_body=with_body)
            etag = '"%x-%x"' % (st.st_mtime_ns, st.st_size)
            if self.headers.get("If-None-Match") == etag:
                self.send_response(304)
                self.send_header("ETag", etag)
                self.send_header("Cache-Control", "no-store")
                self.end_headers()
                return
            try:
                with open(real, "rb") as f:
                    body = f.read(MAX_SOURCE_BYTES + 1)
            except OSError as e:
                return self.send(404, ("cannot read it (%s)\n" % e.strerror).encode(), with_body=with_body)
            if len(body) > MAX_SOURCE_BYTES:
                return self.send(413, b"shader file is larger than 64 KiB\n", with_body=with_body)
            return self.send(200, body, extra={"ETag": etag}, with_body=with_body)
        return self.send(404, b"not found\n", with_body=with_body)

    def log_request(self, code="-", size="-"):
        # The page asks for the file every second: log only what went wrong.
        try:
            if int(code) < 400:
                return
        except (TypeError, ValueError):
            pass
        super().log_request(code, size)


def main(argv):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--idle-exit", type=float, default=600, help="exit after this many seconds with no request (0: never)")
    ap.add_argument("--workspace", default="/workspace", help=argparse.SUPPRESS)
    args = ap.parse_args(argv)
    global ROOT
    ROOT = os.path.realpath(args.workspace)
    srv = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    srv.daemon_threads = True
    print("ratchet shader view on 127.0.0.1:%d" % srv.server_address[1], flush=True)
    if args.idle_exit > 0:
        def watch():
            while time.monotonic() - LAST_REQUEST < args.idle_exit:
                time.sleep(min(5.0, args.idle_exit / 4))
            srv.shutdown()
        threading.Thread(target=watch, daemon=True).start()
    srv.serve_forever()
    print("nothing asked for %g s: exiting (the Pod may sleep; start the service again to show the view)" % args.idle_exit, flush=True)


if __name__ == "__main__":
    main(sys.argv[1:])
