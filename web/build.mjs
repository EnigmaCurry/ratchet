#!/usr/bin/env node
// Zero-dependency Web UI build.
//
// Copies the Web UI source (index.html, app.js, styles.css and any helper ES
// modules) from web/ into internal/ui/dist/ so the Go control plane can embed
// them via `//go:embed dist`. The vendored Markdown/Mermaid UMD bundles live
// under web/vendor/ and are copied into internal/ui/dist/vendor/ so the SPA is
// 100% self-contained and offline-capable (no bundler, no CDN, no network).
//
// Usage: node web/build.mjs

import { mkdirSync, copyFileSync, readdirSync, rmSync, statSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const srcDir = join(root, "web");
const outDir = join(root, "internal", "ui", "dist");
const vendorDir = join(outDir, "vendor");

// Top-level Web UI assets. Helper ES modules may be added here; anything
// written as web/<name>.js and listed is copied verbatim (no bundling).
const assets = [
  "index.html",
  "login.html",
  "app.js",
  "avatar.js",
  "ratchet-font.js",
  "ratchet-custom.js",
  "goldeneye.js",
  "goldeneye.html",
  "styles.css",
  "favicon.svg",
  "favicon.ico",
  "apple-touch-icon.png",
  "manifest.webmanifest",
  "icon-192.png",
  "icon-512.png",
  "icon-maskable-512.png",
  "sw.js",
  "demo.js",
  "demo-scenes.js",
];

// Vendored UMD libraries served from /vendor/*.
const vendorAssets = [
  "marked.min.js",
  "mermaid.min.js",
  "xterm.min.js",
  "xterm.css",
  "xterm-addon-fit.min.js",
  "highlight.min.js",
  "highlight-dockerfile.min.js",
  "highlight-nix.min.js",
];

// Start from a clean slate so stale assets never linger in the embed.
rmSync(outDir, { recursive: true, force: true });
mkdirSync(vendorDir, { recursive: true });

let totalBytes = 0;
const copy = (from, to, label) => {
  copyFileSync(from, to);
  totalBytes += statSync(to).size;
  console.log(`  ${label}`);
};

for (const name of assets) {
  const from = join(srcDir, name);
  const to = join(outDir, name);
  copy(from, to, `${name} -> internal/ui/dist/${name}`);
}

for (const name of vendorAssets) {
  const from = join(srcDir, "vendor", name);
  const to = join(vendorDir, name);
  copy(from, to, `vendor/${name} -> internal/ui/dist/vendor/${name}`);
}

// Optional: any additional top-level ES modules authored in web/ that are not
// already in `assets` are copied too, so splitting app.js into helpers is free.
const extras = readdirSync(srcDir)
  .filter((f) => /\.(js|css|html)$/.test(f) && !assets.includes(f) && f !== "build.mjs")
  .sort();
for (const name of extras) {
  const from = join(srcDir, name);
  const to = join(outDir, name);
  copy(from, to, `${name} -> internal/ui/dist/${name}`);
}

// The live Shader view a Pod serves (internal/shader/live/, embedded by the Go
// shader package) runs the same hang guard as the avatar's shader head: it
// gets its own copy of web/shader-guard.js, which a Go test keeps identical.
copyFileSync(join(srcDir, "shader-guard.js"), join(root, "internal", "shader", "live", "shader-guard.js"));
console.log("  shader-guard.js -> internal/shader/live/shader-guard.js");

console.log(`built ${assets.length + vendorAssets.length + extras.length} assets (${totalBytes} bytes)`);
