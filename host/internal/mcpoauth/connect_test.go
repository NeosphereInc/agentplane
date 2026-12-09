package mcpoauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const labels = "https://www.googleapis.com/auth/gmail.labels.readonly"

// A Gmail-shaped protected resource publishes its own metadata. The issuer's
// discovery URL carries a trailing slash and its metadata issuer does not.
func TestConnectGmailScopesAndRefresh(t *testing.T) {
	mux := http.NewServeMux()
	s := httptest.NewServer(mux)
	defer s.Close()
	resource := s.URL + "/mcp/v1self"
	challenges := make(chan string, 1)
	var refreshes atomic.Int32
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/v1self", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.ProtectedResourceMetadata{
			Resource: resource, AuthorizationServers: []string{s.URL + "/"}, ScopesSupported: []string{labels, "mail.write"},
		})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.AuthServerMeta{Issuer: s.URL, AuthorizationEndpoint: s.URL + "/login", TokenEndpoint: s.URL + "/token",
			CodeChallengeMethodsSupported: []string{"S256"}, TokenEndpointAuthMethodsSupported: []string{"client_secret_post"}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("resource") != resource || r.PostFormValue("client_secret") != "test-secret" || r.PostFormValue("client_id") != "desktop" {
			t.Error("token request lost its resource or client credentials")
		}
		switch r.PostFormValue("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
			if r.PostFormValue("code") != "ok" || base64.RawURLEncoding.EncodeToString(sum[:]) != <-challenges {
				t.Error("authorization code or PKCE verifier mismatch")
			}
			writeJSON(w, map[string]any{"access_token": "expired", "expires_in": 1, "token_type": "Bearer", "refresh_token": "first-refresh"})
		case "refresh_token":
			if r.PostFormValue("refresh_token") != "first-refresh" {
				t.Error("missing refresh token")
			}
			refreshes.Add(1)
			writeJSON(w, map[string]any{"access_token": "fresh", "expires_in": 3600, "token_type": "Bearer"})
		default:
			t.Error("unrecognized grant")
		}
	})
	mux.HandleFunc("/mcp/v1self", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			t.Error("MCP request did not use refreshed token")
		}
		w.WriteHeader(http.StatusNoContent)
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, err := Connect(ctx, resource, nil, Config{Issuer: s.URL, ClientID: "desktop", ClientSecret: "test-secret", Scopes: []string{labels}},
		func(ctx context.Context, raw string) error {
			u, err := url.Parse(raw)
			if err != nil {
				return err
			}
			q := u.Query()
			if q.Get("scope") != labels || q.Get("resource") != resource || q.Get("code_challenge_method") != "S256" ||
				q.Get("client_id") != "desktop" || q.Get("state") == "" || q.Has("client_secret") {
				t.Error("incorrect authorization request")
			}
			challenges <- q.Get("code_challenge")
			for _, step := range []struct {
				state  string
				status int
			}{{"stale", 400}, {q.Get("state"), 200}} {
				callback := q.Get("redirect_uri") + "?" + url.Values{"state": {step.state}, "code": {"ok"}, "iss": {s.URL}}.Encode()
				resp, err := http.Get(callback)
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != step.status {
					t.Errorf("callback status %d, want %d", resp.StatusCode, step.status)
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	cancel() // The token belongs to the connection, not the completed login request.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			resp, err := client.Get(resource)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
		})
	}
	wg.Wait()
	if n := refreshes.Load(); n != 1 {
		t.Errorf("sent %d concurrent refresh requests, want 1", n)
	}
	if _, err := client.Get(s.URL + "/mcp/another-account"); err == nil {
		t.Fatal("sibling endpoint accepted")
	}
}

func TestConnectDynamicRegistrationAndChallenge(t *testing.T) {
	mux := http.NewServeMux()
	s := httptest.NewServer(mux)
	defer s.Close()
	resource := s.URL + "/mcp"
	mux.HandleFunc("/custom-resource-metadata", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.ProtectedResourceMetadata{Resource: resource, AuthorizationServers: []string{s.URL}, ScopesSupported: []string{"all"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.AuthServerMeta{Issuer: s.URL, TokenEndpoint: s.URL + "/token", AuthorizationEndpoint: s.URL + "/login", RegistrationEndpoint: s.URL + "/register", CodeChallengeMethodsSupported: []string{"S256"}})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var reg oauthex.ClientRegistrationMetadata
		if err := json.NewDecoder(r.Body).Decode(&reg); err != nil {
			t.Error(err)
		}
		if reg.Scope != "read" || reg.TokenEndpointAuthMethod != "none" || reg.ApplicationType != "native" || len(reg.RedirectURIs) != 1 ||
			!strings.HasPrefix(reg.RedirectURIs[0], "http://127.0.0.1:") {
			t.Errorf("unexpected native registration: %+v", reg)
		}
		writeJSON(w, map[string]string{"client_id": "registered", "token_endpoint_auth_method": "none"})
	})
	header := http.Header{}
	header.Add("WWW-Authenticate", fmt.Sprintf("Basic realm=\"old\", Bearer scope=\"read\", resource_metadata=%q", s.URL+"/custom-resource-metadata"))
	if !BearerChallenge(header) {
		t.Fatal("Bearer challenge missing")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var redirect string
	_, err := Connect(ctx, resource, header, Config{}, func(_ context.Context, raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		if u.Query().Get("scope") != "read" || u.Query().Get("client_id") != "registered" {
			t.Error("wrong challenge scope or registered client")
		}
		redirect = u.Query().Get("redirect_uri")
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Connect error %v, want canceled", err)
	}
	if resp, err := http.Get(redirect); err == nil {
		resp.Body.Close()
		t.Fatal("callback listener remained open")
	}
}

func TestCallbackRejectsWrongIssuerAndDenial(t *testing.T) {
	for _, q := range []string{"state=s&code=ok&iss=https%3A%2F%2Fother.example", "state=s&error=access_denied", "state=s&code=ok&code=duplicate"} {
		t.Run(q, func(t *testing.T) {
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_, err = receiveCode(t.Context(), l, "s", &oauthex.AuthServerMeta{Issuer: "https://authority.example"}, func(context.Context) error {
				resp, err := http.Get("http://" + l.Addr().String() + "/callback?" + q)
				if err != nil {
					return err
				}
				defer resp.Body.Close()
				if resp.StatusCode != 400 {
					t.Errorf("callback status %d, want 400", resp.StatusCode)
				}
				return nil
			})
			if err == nil {
				t.Fatal("invalid callback accepted")
			}
		})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func TestConfineOAuthEndpoints(t *testing.T) {
	for _, raw := range []string{"http://remote.example", "file:///etc/hosts", "https://login@example.org", "https://example.org/#fragment", "https://127.0.0.1:4321", "https://localhost.", "https://10.0.0.1", "https://100.64.0.1", "http://[::1]", "https://[::ffff:127.0.0.1]"} {
		u, err := url.Parse(raw)
		if err == nil && validEndpoint(u, false) {
			t.Errorf("accepted remote-discovered endpoint %s", raw)
		}
	}
	for _, pair := range [][2]string{{"https://a.example/tenant", "https://a.example/tenant/"}, {"https://a.example", "https://b.example"}} {
		if sameIssuer(pair[0], pair[1]) {
			t.Error("distinct OAuth issuers matched", pair)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("public flow reached loopback") }))
	defer s.Close()
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := discoveryTransport.DialContext(t.Context(), "tcp", net.JoinHostPort("localhost", port))
	if err == nil {
		conn.Close()
		t.Fatal("remote issuer permitted dial resolving to loopback")
	}
}

func TestTokenFailureRedactionAndReconnect(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	s := httptest.NewServer(mux)
	defer s.Close()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		requests.Add(1)
		io.WriteString(w, `{"error":"invalid_grant","error_description":"sensitive-provider-body"}`)
	})
	for _, code := range []string{"authorization-code", ""} {
		tr := &resourceTransport{endpoint: s.URL + "/mcp", client: s.Client(), config: &oauth2.Config{ClientID: "test", Endpoint: oauth2.Endpoint{TokenURL: s.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}}}
		_, err := tr.exchange(t.Context(), code)
		if err == nil || strings.Contains(err.Error(), "sensitive-provider-body") {
			t.Fatalf("unredacted token request failure: %v", err)
		}
		if errors.Is(err, ErrReconnect) != (code == "") {
			t.Errorf("wrong reconnect classification for code present %t", code != "")
		}
	}
	tr := &resourceTransport{endpoint: s.URL + "/mcp", client: s.Client(), config: &oauth2.Config{ClientID: "test", Endpoint: oauth2.Endpoint{TokenURL: s.URL + "/token", AuthStyle: oauth2.AuthStyleInParams}}, credentials: make(chan *oauth2.Token, 1)}
	tr.credentials <- &oauth2.Token{RefreshToken: "revoked"}
	before := requests.Load()
	for range 2 {
		if _, err := tr.token(t.Context()); !errors.Is(err, ErrReconnect) {
			t.Errorf("expired grant: %v", err)
		}
	}
	if n := requests.Load() - before; n != 1 {
		t.Errorf("retried revoked grant %d times", n)
	}
}

func TestDiscoveryRejectsUnadvertisedIssuerAndWeakPKCE(t *testing.T) {
	mux := http.NewServeMux()
	s := httptest.NewServer(mux)
	defer s.Close()
	resource := s.URL + "/mcp"
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.ProtectedResourceMetadata{Resource: resource, AuthorizationServers: []string{s.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, oauthex.AuthServerMeta{Issuer: s.URL, AuthorizationEndpoint: s.URL + "/login", TokenEndpoint: s.URL + "/token", CodeChallengeMethodsSupported: []string{"plain"}})
	})
	for _, test := range []struct{ issuer, want string }{{s.URL + "/other", "does not advertise the configured issuer"}, {s.URL, "S256 PKCE"}} {
		_, err := Connect(t.Context(), resource, nil, Config{ClientID: "desktop", Issuer: test.issuer}, func(context.Context, string) error {
			t.Error("opened browser before verifying issuer and PKCE")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("got %v, expected %q", err, test.want)
		}
	}
}

func TestBrowserOpenerLifetime(t *testing.T) {
	t.Run("launch failed", func(t *testing.T) {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		launchErr := errors.New("no desktop browser")
		_, err = receiveCode(t.Context(), l, "state", &oauthex.AuthServerMeta{}, func(context.Context) error { return launchErr })
		if !errors.Is(err, launchErr) {
			t.Fatalf("lost launcher error: %v", err)
		}
	})
	t.Run("launcher attached after callback", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan struct{})
		code, err := receiveCode(ctx, l, "state", &oauthex.AuthServerMeta{}, func(openCtx context.Context) error {
			defer close(released)
			resp, err := http.Get("http://" + l.Addr().String() + "/callback?state=state&code=ok")
			if err != nil {
				return err
			}
			resp.Body.Close()
			<-openCtx.Done()
			return openCtx.Err()
		})
		if err != nil || code != "ok" {
			t.Fatalf("callback while browser was running: code %q, err %v", code, err)
		}
		select {
		case <-released:
		case <-ctx.Done():
			t.Fatal("opener context outlived callback")
		}
	})
}
