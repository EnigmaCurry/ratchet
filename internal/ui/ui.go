// Package ui serves the embedded Ratchet Web UI.
//
// The single-page application lives under internal/ui/dist/ (built from the
// web/ source by `node web/build.mjs`) and is embedded into the binary via
// //go:embed, so the control plane ships as one self-contained image with no
// external CDN or asset server dependencies.
package ui

import (
	"bytes"
	"embed"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// distFS holds the compiled Web UI assets. Files are embedded with their
// dist/ prefix, e.g. dist/index.html, dist/app.js, dist/styles.css, and
// dist/vendor/marked.min.js.
//
// The bare `dist` pattern embeds the whole tree recursively (including the
// vendor/ subdirectory) rather than just the top-level files.
//
//go:embed dist
var distFS embed.FS

// Handler returns an http.Handler serving the embedded SPA.
//
// Static assets are served from dist/ with their inferred content types. Any
// non-"/api/" path that does not resolve to a known asset falls back to
// index.html so client-side routing and deep links keep working. Paths under
// /api/ are not served here — they belong to the control-plane REST/SSE
// handlers — so the handler returns 404 for them.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		// fs.Sub only fails if the directory is missing, which would be a build
		// error (the embed pattern guarantees it exists).
		panic(err)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")

		// API routes are owned by the control plane, never the SPA.
		if p == "api" || strings.HasPrefix(p, "api/") {
			http.NotFound(w, r)
			return
		}

		// Serve the SPA shell for the root and for the canonical index path.
		if p == "" || p == "index.html" {
			_ = serveAsset(w, r, sub, "index.html")
			return
		}

		// Serve a real asset if one exists; otherwise fall back to the SPA shell.
		if err := serveAsset(w, r, sub, p); err != nil {
			_ = serveAsset(w, r, sub, "index.html")
		}
	})
}

// serveAsset writes a single embedded file to w with its inferred content
// type. It returns an error when the file does not exist or is a directory.
//
// http.ServeContent is used directly (rather than http.FileServer) because
// FileServer issues a 301 redirect for "/index.html", which would break the
// SPA fallback and the explicit index route.
func serveAsset(w http.ResponseWriter, r *http.Request, sub fs.FS, name string) error {
	f, err := sub.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return fs.ErrNotExist
	}

	// The embedded assets are tiny, so read them fully into memory to obtain
	// an io.ReadSeeker for http.ServeContent (range-request support).
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}

	// Explicit content types for extensions minimal Alpine containers (without
	// /etc/mime.types) can mis-sniff. http.ServeContent only sniffs when the
	// header is unset, so setting it here guarantees the correct type.
	if w.Header().Get("Content-Type") == "" {
		switch strings.ToLower(path.Ext(name)) {
		case ".svg":
			w.Header().Set("Content-Type", "image/svg+xml")
		case ".ico":
			w.Header().Set("Content-Type", "image/x-icon")
		case ".png":
			w.Header().Set("Content-Type", "image/png")
		case ".webmanifest":
			w.Header().Set("Content-Type", "application/manifest+json")
		}
	}

	http.ServeContent(w, r, name, st.ModTime(), bytes.NewReader(data))
	return nil
}

// publicAssetNames lists the brand/PWA assets served without authentication on
// /login and inside the Android TWA.
var publicAssetNames = map[string]bool{
	"favicon.svg":           true,
	"favicon.ico":           true,
	"apple-touch-icon.png":  true,
	"manifest.webmanifest":  true,
	"icon-192.png":          true,
	"icon-512.png":          true,
	"icon-maskable-512.png": true,
}

func distSub() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}

// ServePublicAsset returns a handler serving one whitelisted public asset by
// name (404 for anything else, including path traversal).
func ServePublicAsset(name string) http.Handler {
	sub := distSub()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !publicAssetNames[name] {
			http.NotFound(w, r)
			return
		}
		if err := serveAsset(w, r, sub, name); err != nil {
			http.NotFound(w, r)
		}
	})
}

// PublicAssetHandler serves the whitelisted public brand/PWA assets for /login
// and the TWA.
func PublicAssetHandler() http.Handler {
	sub := distSub()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if !publicAssetNames[name] {
			http.NotFound(w, r)
			return
		}
		if err := serveAsset(w, r, sub, name); err != nil {
			http.NotFound(w, r)
		}
	})
}

// LoginHandler serves the FIDO2 login page (dist/login.html) or a clean built-in
// fallback when the frontend build has not produced it yet.
func LoginHandler() http.Handler {
	sub := distSub()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := serveAsset(w, r, sub, "login.html"); err == nil {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, fallbackLoginHTML)
	})
}

const fallbackLoginHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in — Ratchet</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<style>
:root { color-scheme: dark; }
body { margin: 0; min-height: 100vh; display: grid; place-items: center;
  background: #0b0f14; color: #d7e0e8; font: 16px/1.5 ui-monospace, SFMono-Regular, Menlo, monospace; }
main { max-width: 28rem; padding: 2rem; text-align: center; }
h1 { font-size: 1.4rem; letter-spacing: 0.04em; }
button { margin-top: 1.5rem; padding: 0.8rem 1.6rem; font: inherit; cursor: pointer;
  background: #16c79a; color: #06251f; border: 0; border-radius: 6px; }
p.hint { opacity: 0.7; font-size: 0.85rem; }
</style>
</head>
<body>
<main>
<h1>Ratchet</h1>
<p class="hint">Sign in with your passkey to continue.</p>
<button id="login" type="button">Sign in with passkey</button>
</main>
<script>
document.getElementById('login').addEventListener('click', function () {
  location.reload();
});
</script>
</body>
</html>
`
