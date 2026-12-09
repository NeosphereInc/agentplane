package host

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/NeosphereInc/agentplane"
)

func TestRuntimeReleasesClosedRunners(t *testing.T) {
	rt, err := Open(t.Context(), Config{Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	client := engine.NewLocalClient()
	for range 3 {
		r, err := rt.AddTo(client)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.AddTo(client); err == nil {
			t.Fatal("duplicate registration succeeded")
		}
		r.Close()
		if len(rt.runners) != 0 {
			t.Fatal("closed runner retained")
		}
	}
	r, err := rt.AddTo(client)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Deliver(t.Context(), engine.Delivery{Kind: engine.Chat, To: string(r.AgentID())}); err == nil {
		t.Fatal("runtime shutdown left its runner registered")
	}
}

func TestRuntimeRequiresLoopbackPeerForEveryRoute(t *testing.T) {
	rt, err := Open(t.Context(), Config{Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	for _, endpoint := range []struct{ host, peer string }{
		{"localhost", "192.0.2.1:1000"},
		{"example.org", "127.0.0.1:1000"},
	} {
		for _, path := range []string{"/", "/v1/models", "/v1/chat/completions", "/ui/traces", "/admin/profiling"} {
			req := httptest.NewRequest(http.MethodGet, "http://"+endpoint.host+path, nil)
			req.RemoteAddr = endpoint.peer
			req.Header.Set("X-Forwarded-For", "127.0.0.1")
			w := httptest.NewRecorder()
			rt.Handler().ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s: HTTP %d", path, w.Code)
			}
		}
	}
}
