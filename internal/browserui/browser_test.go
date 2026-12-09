package browserui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalAssets(t *testing.T) {
	handler := Wrap(http.NotFoundHandler())
	for _, tc := range []struct{ path, contentType string }{
		{"/", "text/html"}, {"/ui/chat.css", "text/css"},
		{"/ui/chat.js", "text/javascript"}, {"/ui/agentplane-mark.png", "image/png"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://localhost:8080"+tc.path, nil)
			r.RemoteAddr = "[::1]:3000"
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.Len() == 0 || !strings.HasPrefix(w.Header().Get("Content-Type"), tc.contentType) {
				t.Fatalf("status %d, type %s, bytes %d", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
			}
			if w.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Fatal("expected the page and its assets to prohibit framing")
			}
		})
	}
}

func TestPageAccess(t *testing.T) {
	handler := Wrap(http.NotFoundHandler())
	for _, tc := range []struct {
		name, method, host, peer, origin string
		status                           int
	}{
		{"head", "HEAD", "127.0.0.1:8080", "127.0.0.1:6000", "http://127.0.0.1:8080", 200},
		{"origin", "GET", "localhost:8080", "127.0.0.1:6000", "http://localhost:8765", 403},
		{"opaque origin", "GET", "localhost:8080", "127.0.0.1:6000", "null", 403},
		{"method", "POST", "localhost:8080", "127.0.0.1:6000", "", 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://"+tc.host+"/", nil)
			r.RemoteAddr = tc.peer
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || (tc.method == "HEAD" && w.Body.Len() != 0) {
				t.Fatalf("status %d, bytes %d", w.Code, w.Body.Len())
			}
		})
	}
}

func TestAPIRequestsPassThrough(t *testing.T) {
	for _, path := range []string{"/v1/models", "/v1/chat/completions", "/ui/traces", "/ui/traces/test/finish", "/unknown"} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+path, nil)
		w := httptest.NewRecorder()
		Wrap(http.HandlerFunc(func(w http.ResponseWriter, received *http.Request) {
			if r != received {
				t.Fatalf("%s: request replaced", path)
			}
			w.WriteHeader(http.StatusAccepted)
		})).ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d", path, w.Code)
		}
	}
}
