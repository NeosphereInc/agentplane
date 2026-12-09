package sandboxdriver

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
)

const vercelOpened = `{"sandbox":{"name":"drafts","currentSessionId":"sbx_1","persistent":true},"session":{"id":"sbx_1","status":"running"}}`

type vercelTransport func(*http.Request) (*http.Response, error)

func (f vercelTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func vercelResponse(status int, mediaType, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestVercelNativeFiles(t *testing.T) {
	const name = "workspace/drafts/my draft.txt"
	const content = "draft one\n修正\n"
	var requests int
	c := &http.Client{Transport: vercelTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Scheme != "https" || r.URL.Host != "api.vercel.com" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatal("expected an authenticated request to the Vercel API origin")
		}
		switch r.URL.RequestURI() {
		case "/v2/sandboxes/drafts?projectId=project&resume=true&teamId=team":
			if r.Method != "GET" || r.Body != nil {
				t.Fatal("attach must be a GET without a request body")
			}
			return vercelResponse(200, "application/json", vercelOpened), nil
		case "/v2/sandboxes/sessions/sbx_1/fs/write?teamId=team":
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/gzip" || r.Header.Get("X-Cwd") != "/" {
				t.Fatal("write must POST a gzip archive at guest root")
			}
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer z.Close()
			tr := tar.NewReader(z)
			hdr, err := tr.Next()
			if err != nil || hdr.Name != name || hdr.Typeflag != tar.TypeReg || hdr.Size != int64(len(content)) {
				t.Fatalf("write archive header = %+v, %v, want one regular draft file", hdr, err)
			}
			data, err := io.ReadAll(tr)
			if err != nil || string(data) != content {
				t.Errorf("archived content = %q, %v, want %q", data, err, content)
			}
			if _, err := tr.Next(); err != io.EOF {
				t.Errorf("additional archive entry returned %v, want EOF", err)
			}
			return vercelResponse(200, "application/json", "{}"), nil
		case "/v2/sandboxes/sessions/sbx_1/fs/read?teamId=team":
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
				t.Fatal("read must POST a JSON body")
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["path"] != "/"+name {
				t.Fatalf("read request = %#v, %v, want absolute draft path", body, err)
			}
			return vercelResponse(200, "application/octet-stream", content), nil
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			return nil, nil
		}
	})}
	files, err := openVercel(t.Context(), c, "drafts", "test-token", "team", "project")
	if err != nil {
		t.Fatal(err)
	}
	if err := files.WriteFile(t.Context(), name, content); err != nil {
		t.Fatal(err)
	}
	if got, err := files.ReadFile(t.Context(), name); got != content || err != nil {
		t.Errorf("read returned %q, %v, want %q", got, err, content)
	}
	if requests != 3 {
		t.Errorf("provider requests = %d, want 3", requests)
	}
}

func TestVercelAttachFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"missing", 404, "private diagnostic"},
		{"redirect", 307, ""},
		{"wrong session", 200, strings.Replace(vercelOpened, "sbx_1", "sbx_2", 1)},
		{"different name", 200, strings.Replace(vercelOpened, "drafts", "other", 1)},
		{"stopped", 200, strings.Replace(vercelOpened, "running", "stopped", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			c := &http.Client{Transport: vercelTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests > 1 || r.URL.RequestURI() != "/v2/sandboxes/drafts?resume=true" {
					t.Fatal("OIDC attach must use only its project-scoped lookup")
				}
				res := vercelResponse(tc.status, "application/json", tc.body)
				res.Header.Set("Location", "https://other.vercel.com/")
				return res, nil
			})}
			files, err := openVercel(t.Context(), c, "drafts", "test-token", "", "")
			if files != nil || err == nil || strings.Contains(err.Error(), "private") {
				t.Errorf("attach failure returned a handle or unexpected error %v", err)
			}
		})
	}
}

func TestVercelFileErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		media  string
		body   io.Reader
	}{
		{"missing read", 404, "application/json", strings.NewReader("private diagnostic")},
		{"wrong type", 200, "application/json", strings.NewReader("private diagnostic")},
		{"partial status", 206, "application/octet-stream", strings.NewReader("private draft")},
		{"truncated read", 200, "application/octet-stream", io.MultiReader(strings.NewReader("private draft"), iotest.ErrReader(io.ErrUnexpectedEOF))},
		{"canceled read", 200, "application/octet-stream", iotest.ErrReader(context.Canceled)},
		{"truncated write", 200, "application/json", strings.NewReader("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &http.Client{Transport: vercelTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					return vercelResponse(200, "application/json", vercelOpened), nil
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.media}}, Body: io.NopCloser(tc.body)}, nil
			})}
			files, err := openVercel(t.Context(), c, "drafts", "test-token", "", "")
			if err != nil {
				t.Fatal(err)
			}
			var got string
			if tc.name == "truncated write" {
				err = files.WriteFile(t.Context(), "workspace/draft", "draft")
			} else {
				got, err = files.ReadFile(t.Context(), "workspace/draft")
			}
			if got != "" || err == nil || strings.Contains(err.Error(), "private") {
				t.Errorf("file operation returned %q, %v, want empty output and redacted error", got, err)
			}
			if tc.name == "canceled read" && !errors.Is(err, context.Canceled) {
				t.Errorf("canceled read returned %v, want context.Canceled", err)
			}
		})
	}
}
