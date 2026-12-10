#!/usr/bin/env node
// Zero-dependency Web UI build.
//
// Copies the Web UI source (index.html, app.js, styles.css) from web/ into
// internal/ui/dist/ so the Go control plane can embed them via
// `//go:embed dist/*`. No bundler, no CDN, no network access — the result is
// 100% self-contained and offline-capable.
//
// Usage: node web/build.mjs

import { mkdirSync, copyFileSync, statSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const srcDir = join(root, "web");
const outDir = join(root, "internal", "ui", "dist");

const assets = ["index.html", "app.js", "styles.css"];

mkdirSync(outDir, { recursive: true });

let totalBytes = 0;
for (const name of assets) {
  const from = join(srcDir, name);
  const to = join(outDir, name);
  copyFileSync(from, to);
  totalBytes += statSync(to).size;
  console.log(`  ${name} -> internal/ui/dist/${name}`);
}

console.log(`built ${assets.length} assets (${totalBytes} bytes)`);
