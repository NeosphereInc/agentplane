// Package browserui serves the embedded loopback chat page.
package browserui

import (
	"embed"
	"net/http"
)

//go:embed browser/*
var browserAssets embed.FS

// Wrap serves the chat page and its assets behind the host’s loopback boundary.
func Wrap(next http.Handler) http.Handler {
	static := map[string]struct{ file, contentType string }{
		"/":                       {"browser/index.html", "text/html; charset=utf-8"},
		"/ui/chat.css":            {"browser/chat.css", "text/css; charset=utf-8"},
		"/ui/chat.js":             {"browser/chat.js", "text/javascript; charset=utf-8"},
		"/ui/agentplane-mark.png": {"browser/mark.png", "image/png"},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asset, ok := static[r.URL.Path]
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		origins := r.Header.Values("Origin")
		if len(origins) > 0 && (len(origins) != 1 || origins[0] != "http://"+r.Host) {
			http.Error(w, "Use the local chat origin.", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Unsupported method.", http.StatusMethodNotAllowed)
			return
		}
		body, err := browserAssets.ReadFile(asset.file)
		if err != nil {
			http.Error(w, "Chat assets unavailable.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", asset.contentType)
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	})
}
