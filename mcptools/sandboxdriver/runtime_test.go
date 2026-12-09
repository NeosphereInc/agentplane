package sandboxdriver_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/NeosphereInc/agentplane/mcptools/sandboxdriver"
)

type runtimeFixture func(*http.Request) (*http.Response, error)

func (f runtimeFixture) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRuntimeAttach(t *testing.T) {
	instance := func(id, state string) string {
		return fmt.Sprintf(`{"id":%q,"object":"workspace","state":%q,"labels":{},"createdAt":"2026-12-05T00:00:00Z"}`, id, state)
	}
	const id = "ws_fixture"
	const missing = `{"error":{"code":"not_found","message":"No such workspace","requestId":"req_fixture"}}`
	running, paused := instance(id, "running"), instance(id, "paused")
	for _, tc := range []struct {
		name        string
		status      int
		getReply    string
		resumeReply string
		wantOpen    bool
	}{
		{"running", 200, running, "", true},
		{"paused", 200, paused, running, true},
		{"wrong ID on get", 200, instance("other", "paused"), "", false},
		{"wrong ID on resume", 200, paused, instance("other", "running"), false},
		{"missing", 404, missing, "", false},
		{"deleted", 200, instance(id, "deleted"), "", false},
		{"redirect", 307, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RUNTIME_API_KEY", "fixture-token")
			// Install a transport on the public Open path to exercise its actual
			// redirect policy. All responses are local to this sequential subtest.
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			calls := 0
			http.DefaultTransport = runtimeFixture(func(req *http.Request) (*http.Response, error) {
				calls++
				method, path, body := http.MethodGet, "/v2/workspaces/"+id, tc.getReply
				if calls == 2 && tc.resumeReply != "" {
					method, path, body = http.MethodPost, path+":resume", tc.resumeReply
				} else if calls != 1 {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				}
				if req.Method != method || req.URL.String() != "https://api.withruntime.com"+path || req.Body != nil {
					t.Fatalf("unexpected attach request %s %s", req.Method, req.URL)
				}
				if req.Header.Get("Authorization") != "Bearer fixture-token" {
					t.Fatal("attach omitted fixture credential")
				}
				header := http.Header{"Content-Type": {"application/json"}}
				if tc.status == http.StatusTemporaryRedirect {
					header.Set("Location", "https://api.withruntime.com/elsewhere")
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body)), Header: header}, nil
			})
			w, err := sandboxdriver.Open(t.Context(), "RUNTIME_API_KEY", id, "/")
			if (err == nil) != tc.wantOpen || (w != nil) != tc.wantOpen {
				t.Fatalf("opened = %v, error = %v", w != nil, err)
			}
			if w != nil {
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			}
			wantCalls := 1
			if tc.resumeReply != "" {
				wantCalls++
			}
			if calls != wantCalls {
				t.Fatalf("made %d requests, want %d", calls, wantCalls)
			}
		})
	}
}

func TestRuntimeNativeFilesReopen(t *testing.T) {
	const id = "ws_fixture"
	const name = "notes/first + #1.txt"
	const draft = "draft 🌿\r\n"
	const prefix = "/v2/workspaces/" + id
	t.Setenv("RUNTIME_API_KEY", "fixture-token")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var stored string
	var requests []string
	http.DefaultTransport = runtimeFixture(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.URL.Host != "api.withruntime.com" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Fatal("incorrect provider or credential")
		}
		response := ""
		switch {
		case r.Method == "GET" && r.URL.Path == prefix:
			response = `{"id":"ws_fixture","object":"workspace","state":"running"}`
		case r.URL.Path == prefix+"/files" && r.URL.Query().Get("path") == "/"+name:
			switch r.Method {
			case "PUT":
				if r.Header.Get("Content-Type") != "application/octet-stream" || r.ContentLength != int64(len(draft)) {
					t.Fatal("request omitted binary content type or length")
				}
				buf, err := io.ReadAll(r.Body)
				if err != nil || string(buf) != draft {
					t.Fatal("incomplete request body", err)
				}
				stored = string(buf)
				response = fmt.Sprintf(`{"path":%q,"size":%d}`, "/"+name, len(stored))
			case "GET":
				response = stored
			default:
				t.Fatalf("unexpected file operation %s", r.Method)
			}
		default:
			t.Fatalf("unexpected provider operation %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	writer, err := sandboxdriver.Open(t.Context(), "RUNTIME_API_KEY", id, "/")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteFile(t.Context(), name, draft); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reviewer, err := sandboxdriver.Open(t.Context(), "RUNTIME_API_KEY", id, "/")
	if err != nil {
		t.Fatal(err)
	}
	defer reviewer.Close()
	got, err := reviewer.ReadFile(t.Context(), name)
	if err != nil || got != draft {
		t.Fatalf("reopened read = %q, %v", got, err)
	}
	if len(requests) != 4 {
		t.Fatalf("unexpected provider requests %v", requests)
	}
}

func TestCloudDirectoryGrantRejectedBeforeNetwork(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = runtimeFixture(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("inner-directory grant reached %s", r.URL.Host)
		return nil, nil
	})
	for _, ref := range []string{"RUNTIME_API_KEY", "VERCEL_OIDC_TOKEN", "E2B_API_KEY"} {
		t.Setenv(ref, "fixture-token")
		for _, root := range []string{"", "/workspace", "/workspace/.."} {
			if _, err := sandboxdriver.Open(t.Context(), ref, "fixture", root); err == nil {
				t.Fatalf("accepted %s with root %q", ref, root)
			}
		}
	}
}
