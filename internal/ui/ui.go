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
