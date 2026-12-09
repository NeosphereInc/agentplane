package sandboxdriver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type e2bLoopback func(*http.Request) (*http.Response, error)

func (f e2bLoopback) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Preserve the original host for assertions and send all traffic to the fixture.
func e2bServer(t *testing.T, h http.HandlerFunc) *http.Client {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(s.Close)
	return &http.Client{Transport: e2bLoopback(func(req *http.Request) (*http.Response, error) {
		r := req.Clone(req.Context())
		r.Host = req.URL.Host
		r.URL.Host = s.Listener.Addr().String()
		return s.Client().Transport.RoundTrip(r)
	})}
}

const e2bAttached = `{"sandboxID":"box-a","domain":"e2b.app","envdAccessToken":"guest-secret"}`

func TestE2BRejectsUnsafeAttach(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"insecure", 200, `{"sandboxID":"box-a"}`},
		{"other sandbox", 200, strings.ReplaceAll(e2bAttached, "box-a", "box-b")},
		{"untrusted host", 200, strings.ReplaceAll(e2bAttached, "e2b.app", "evil.e2b.app")},
		{"account key as token", 200, strings.ReplaceAll(e2bAttached, "guest-secret", "account-secret")},
		{"redirect", 307, ""},
		{"gone", 404, "private details"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := e2bServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Host != "api.e2b.app" {
					t.Error("credentials followed a redirect")
				}
				w.Header().Set("Location", "https://foreign.invalid/collect")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			files, err := openE2B(t.Context(), c, "box-a", "account-secret")
			if err == nil || files != nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private") {
				t.Error("expected sanitized attach failure")
			}
		})
	}
	c := &http.Client{Transport: e2bLoopback(func(*http.Request) (*http.Response, error) {
		t.Error("invalid ID reached network")
		return nil, errors.New("unexpected")
	})}
	if _, err := openE2B(t.Context(), c, "../other", "account-secret"); err == nil {
		t.Error("invalid ID accepted")
	}
}

func TestE2BNativeReadWrite(t *testing.T) {
	const name = "workspace/a +#? 世界.txt"
	const content = "draft\n☀\n"
	var calls atomic.Int32
	c := e2bServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Host + r.URL.Path {
		case "api.e2b.app/v2/sandboxes/box-a/connect":
			if r.Method != http.MethodPost || r.Header.Get("X-API-Key") != "account-secret" || r.Header.Get("X-Access-Token") != "" {
				t.Error("invalid management request")
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, e2bAttached)
		case "sandbox.e2b.app/files":
			if r.Header.Get("X-Access-Token") != "guest-secret" || r.Header.Get("X-API-Key") != "" ||
				r.Header.Get("Authorization") != "" || r.Header.Get("E2b-Sandbox-Id") != "box-a" ||
				r.Header.Get("E2b-Sandbox-Port") != "49983" || r.URL.Query().Get("path") != "/"+name || len(r.URL.Query()) != 1 {
				t.Error("invalid file credentials, route or path")
			}
			switch r.Method {
			case http.MethodGet:
				io.WriteString(w, content)
			case http.MethodPost:
				reader, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					return
				}
				part, err := reader.NextPart()
				if err != nil || part.FormName() != "file" || part.FileName() == "" {
					t.Error("missing file part")
					return
				}
				data, err := io.ReadAll(part)
				if err != nil || string(data) != content {
					t.Error("incorrect upload body")
				}
				if _, err := reader.NextPart(); !errors.Is(err, io.EOF) {
					t.Error("unexpected extra upload part")
				}
				json.NewEncoder(w).Encode([]map[string]string{{"path": "/" + name, "name": "a +#? 世界.txt", "type": "file"}})
			default:
				t.Errorf("unexpected file method %s", r.Method)
			}
		default:
			t.Errorf("unexpected destination %s%s", r.Host, r.URL.Path)
		}
	})
	files, err := openE2B(t.Context(), c, "box-a", "account-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := files.WriteFile(t.Context(), name, content); err != nil {
		t.Fatal(err)
	}
	if got, err := files.ReadFile(t.Context(), name); got != content || err != nil {
		t.Errorf("read = %q, %v", got, err)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("HTTP calls = %d, want 3", got)
	}
}

func TestE2BFileFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		write  bool
		status int
		body   string
		length string
	}{
		{"file not found", false, 404, "private", ""},
		{"truncated read", false, 200, "private", "400"},
		{"invalid text", false, 200, "\xff", ""},
		{"redirect write", true, 307, "private", ""},
		{"malformed receipt", true, 200, "private", ""},
		{"wrong entry", true, 200, `[{"path":"/another","type":"file"}]`, ""},
		{"additional entry", true, 200, `[{"path":"/draft.txt","type":"file"},{"path":"/b","type":"file"}]`, ""},
		{"truncated receipt", true, 200, `[{"path":"/draft.txt","type":"file"}]`, "400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := e2bServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Host {
				case "api.e2b.app":
					io.WriteString(w, e2bAttached)
				case "sandbox.e2b.app":
					w.Header().Set("Location", "https://foreign.invalid/")
					if tc.length != "" {
						w.Header().Set("Content-Length", tc.length)
					}
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				default:
					t.Error("guest credentials followed a redirect")
				}
			})
			files, err := openE2B(t.Context(), c, "box-a", "account-secret")
			if err != nil {
				t.Fatal(err)
			}
			if tc.write {
				err = files.WriteFile(t.Context(), "draft.txt", "private")
			} else {
				var got string
				got, err = files.ReadFile(t.Context(), "draft.txt")
				if got != "" {
					t.Error("received partial data")
				}
			}
			if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
				t.Error("expected sanitized failure")
			}
		})
	}
}

func TestE2BCancelRead(t *testing.T) {
	received := make(chan struct{})
	c := e2bServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "api.e2b.app" {
			io.WriteString(w, e2bAttached)
			return
		}
		close(received)
		<-r.Context().Done()
	})
	files, err := openE2B(t.Context(), c, "box-a", "account-secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := files.ReadFile(ctx, "draft.txt"); done <- err }()
	select {
	case <-received:
		cancel()
	case <-ctx.Done():
		t.Fatal("read did not start")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled read = %v", err)
	}
}
