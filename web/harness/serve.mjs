#!/usr/bin/env node
// Zero-dependency dev server for the avatar test harness.
//
// Serves web/ as-is (no Go binary, no Docker, no build step) so the avatar
// renderers can be exercised straight from source at /harness/. Responses are
// never cached, and the page reloads itself whenever a file under web/ changes.
//
// Usage: node web/harness/serve.mjs   (PORT=8787 by default)

import { createServer } from "node:http";
import { readFile, stat } from "node:fs/promises";
import { watch } from "node:fs";
import { dirname, extname, join, normalize, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const port = Number(process.env.PORT) || 8787;
const host = process.env.HOST || "127.0.0.1";

const TYPES = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json",
  ".webmanifest": "application/manifest+json",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".ico": "image/x-icon",
};

// Live reload: every open page holds an SSE stream and reloads on "change".
const clients = new Set();
let pending = null;
try {
  watch(root, { recursive: true }, (_event, file) => {
    clearTimeout(pending);
    pending = setTimeout(() => {
      for (const res of clients) res.write(`data: ${file || ""}\n\n`);
    }, 80);
  });
} catch (err) {
  console.warn(`live reload disabled (${err.message})`);
}

const server = createServer(async (req, res) => {
  let path;
  try {
    path = decodeURIComponent(new URL(req.url, "http://x").pathname);
  } catch {
    res.writeHead(400).end("bad request");
    return;
  }
  if (path === "/") {
    res.writeHead(302, { Location: "/harness/" }).end();
    return;
  }
  if (path === "/__reload") {
    res.writeHead(200, {
      "Content-Type": "text/event-stream",
      "Cache-Control": "no-store",
      Connection: "keep-alive",
    });
    res.write("retry: 1000\n\n");
    clients.add(res);
    req.on("close", () => clients.delete(res));
    return;
  }
  let file = normalize(join(root, path));
  if (file !== root && !file.startsWith(root + sep)) {
    res.writeHead(403).end("forbidden");
    return;
  }
  try {
    if ((await stat(file)).isDirectory()) {
      if (!path.endsWith("/")) {
        res.writeHead(302, { Location: path + "/" }).end();
        return;
      }
      file = join(file, "index.html");
    }
    const body = await readFile(file);
    res.writeHead(200, {
      "Content-Type": TYPES[extname(file)] || "application/octet-stream",
      "Cache-Control": "no-store",
    });
    res.end(body);
  } catch {
    res.writeHead(404, { "Content-Type": "text/plain" }).end("not found");
  }
});

server.listen(port, host, () => {
  console.log(`avatar harness: http://${host}:${port}/harness/`);
});
