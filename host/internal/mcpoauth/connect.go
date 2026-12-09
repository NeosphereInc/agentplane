// Package mcpoauth authorizes a single configured MCP resource on explicit request.
package mcpoauth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

// ErrClientRegistrationRequired means the operator must configure a client
// registered with this issuer.
var ErrClientRegistrationRequired = errors.New("authorization server requires a pre-registered client ID")

// Config holds resolved credentials for this connection only.
type Config struct {
	Issuer, ClientID, ClientSecret string
	Scopes                         []string
}

// BearerChallenge reports whether a resource advertised Bearer authentication.
func BearerChallenge(header http.Header) bool {
	challenges, err := oauthex.ParseWWWAuthenticate(header.Values("WWW-Authenticate"))
	return err == nil && slices.ContainsFunc(challenges, func(c oauthex.Challenge) bool { return c.Scheme == "bearer" })
}

// Connect discovers the selected resource's OAuth endpoints, obtains user consent,
// and returns an HTTP client that can authenticate only that exact MCP endpoint.
func Connect(ctx context.Context, serverURL string, challenge http.Header, cfg Config, openURL func(context.Context, string) error) (*http.Client, error) {
	if openURL == nil {
		return nil, errors.New("connecting an OAuth server requires an authorization URL callback")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	resource, err := url.Parse(serverURL)
	if err != nil || !validEndpoint(resource, true) {
		return nil, errors.New("OAuth resource must use HTTPS or loopback HTTP")
	}
	transport := discoveryTransport
	if loopback(resource.Hostname()) {
		transport = localDiscoveryTransport
	}
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: noRedirect}
	asm, scopes, err := discover(ctx, resource, challenge, cfg, client)
	if err != nil {
		return nil, err
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("open OAuth callback listener: %w", err)
	}
	defer listener.Close()
	redirect := "http://" + listener.Addr().String() + "/callback"
	config := oauth2.Config{
		ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, Scopes: scopes, RedirectURL: redirect,
		Endpoint: oauth2.Endpoint{AuthURL: asm.AuthorizationEndpoint, TokenURL: asm.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
	}
	if cfg.ClientID == "" {
		if cfg.ClientSecret != "" {
			return nil, errors.New("OAuth client secret requires a registered client ID")
		}
		if asm.RegistrationEndpoint == "" {
			return nil, ErrClientRegistrationRequired
		}
		reg, err := oauthex.RegisterClient(ctx, asm.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
			ClientName: "AgentPlane", ApplicationType: "native", RedirectURIs: []string{redirect},
			TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"},
			ResponseTypes: []string{"code"}, Scope: strings.Join(scopes, " "),
		}, client)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, errors.New("OAuth client registration failed")
		}
		config.ClientID = reg.ClientID
		if reg.TokenEndpointAuthMethod != "" && reg.TokenEndpointAuthMethod != "none" {
			return nil, errors.New("authorization server did not register a public client")
		}
	} else if cfg.ClientSecret != "" && !slices.Contains(asm.TokenEndpointAuthMethodsSupported, "client_secret_post") {
		if len(asm.TokenEndpointAuthMethodsSupported) != 0 && !slices.Contains(asm.TokenEndpointAuthMethodsSupported, "client_secret_basic") {
			return nil, errors.New("unsupported OAuth client authentication method")
		}
		config.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	}

	verifier, state := oauth2.GenerateVerifier(), rand.Text()
	resourceParam := oauth2.SetAuthURLParam("resource", serverURL)
	loginURL := config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), resourceParam)
	code, err := receiveCode(ctx, listener, state, asm, func(ctx context.Context) error {
		if err := validateBrowserHost(ctx, loginURL, loopback(resource.Hostname())); err != nil {
			return err
		}
		return openURL(ctx, loginURL)
	})
	if err != nil {
		return nil, err
	}
	tokens := &resourceTransport{endpoint: serverURL, credentials: make(chan *oauth2.Token, 1), client: client, config: &config}
	tok, err := tokens.exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, err
	}
	tokens.credentials <- tok
	return &http.Client{Transport: tokens, CheckRedirect: noRedirect}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// discover uses the resource-specific well-known path even when tools/list was
// anonymous. A 401 challenge may instead supply a metadata URL and tool scopes.
func discover(ctx context.Context, resource *url.URL, header http.Header, cfg Config, client *http.Client) (*oauthex.AuthServerMeta, []string, error) {
	challenges, err := oauthex.ParseWWWAuthenticate(header.Values("WWW-Authenticate"))
	if err != nil {
		return nil, nil, errors.New("invalid OAuth challenge")
	}
	allowLocal := loopback(resource.Hostname())
	origin := resource.Scheme + "://" + resource.Host
	path := origin + "/.well-known/oauth-protected-resource"
	type location struct{ metadata, resource string }
	var locations []location
	var scopes []string
	for _, c := range challenges {
		if c.Scheme == "bearer" {
			if metadata := c.Params["resource_metadata"]; metadata != "" {
				locations = append(locations, location{metadata, resource.String()})
			}
			scopes = strings.Fields(c.Params["scope"])
			break
		}
	}
	locations = append(locations, location{path + resource.EscapedPath(), resource.String()}, location{path, origin})
	var prm *oauthex.ProtectedResourceMetadata
	for _, loc := range locations {
		u, err := url.Parse(loc.metadata)
		if err != nil || !validEndpoint(u, allowLocal) {
			return nil, nil, errors.New("invalid OAuth resource metadata endpoint")
		}
		prm, err = oauthex.GetProtectedResourceMetadata(ctx, loc.metadata, loc.resource, client)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err == nil {
			break
		}
	}
	if prm == nil || len(prm.AuthorizationServers) == 0 {
		return nil, nil, errors.New("could not discover an OAuth issuer for the configured resource")
	}
	if cfg.ClientID != "" && cfg.Issuer == "" {
		return nil, nil, errors.New("pre-registered OAuth client requires its issuer")
	}
	issuer := prm.AuthorizationServers[0]
	if cfg.Issuer != "" {
		if !slices.ContainsFunc(prm.AuthorizationServers, func(s string) bool { return sameIssuer(s, cfg.Issuer) }) {
			return nil, nil, errors.New("OAuth resource does not advertise the configured issuer")
		}
		issuer = cfg.Issuer
	}
	iu, err := url.Parse(issuer)
	if err != nil || !validEndpoint(iu, allowLocal) || iu.RawQuery != "" {
		return nil, nil, errors.New("invalid OAuth issuer URL")
	}
	asm, err := auth.GetAuthServerMetadata(ctx, issuer, client)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil || asm == nil || !sameIssuer(asm.Issuer, issuer) {
		return nil, nil, errors.New("could not verify OAuth issuer metadata")
	}
	endpoints := []string{asm.AuthorizationEndpoint, asm.TokenEndpoint}
	if asm.RegistrationEndpoint != "" && cfg.ClientID == "" {
		endpoints = append(endpoints, asm.RegistrationEndpoint)
	}
	for _, s := range endpoints {
		u, err := url.Parse(s)
		if err != nil || !validEndpoint(u, allowLocal) {
			return nil, nil, errors.New("invalid OAuth issuer endpoint")
		}
	}
	if !slices.Contains(asm.CodeChallengeMethodsSupported, "S256") {
		return nil, nil, errors.New("OAuth issuer does not advertise S256 PKCE")
	}
	if len(cfg.Scopes) > 0 {
		scopes = cfg.Scopes
	} else if len(scopes) == 0 {
		scopes = prm.ScopesSupported
	}
	return asm, scopes, nil
}

// Google advertises https://accounts.google.com/ and identifies itself as
// https://accounts.google.com. Paths on multi-tenant issuers remain significant.
func sameIssuer(a, b string) bool {
	if a == b {
		return true
	}
	u, err := url.Parse(a)
	return err == nil && (u.Path == "" || u.Path == "/") && strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}
