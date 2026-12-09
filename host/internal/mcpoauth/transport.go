package mcpoauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"golang.org/x/oauth2"
)

// ErrReconnect means the user must authorize the MCP server again.
var ErrReconnect = errors.New("MCP authorization expired; connect again")

type resourceTransport struct {
	endpoint string
	// A request borrows the token only while checking or refreshing it. Other
	// requests can cancel while waiting; MCP calls run concurrently afterward.
	credentials chan *oauth2.Token
	config      *oauth2.Config
	client      *http.Client
}

func (t *resourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != t.endpoint || (r.Host != "" && r.Host != r.URL.Host) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("OAuth credentials are bound to a different MCP endpoint")
	}
	token, err := t.token(r.Context())
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	req := r.Clone(r.Context())
	token.SetAuthHeader(req)
	return http.DefaultTransport.RoundTrip(req)
}

func (t *resourceTransport) token(ctx context.Context) (*oauth2.Token, error) {
	var token *oauth2.Token
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case token = <-t.credentials:
	}
	defer func() { t.credentials <- token }()
	if token.Valid() {
		return token, nil
	}
	if token.RefreshToken == "" {
		return nil, ErrReconnect
	}
	// OAuth2 Config.TokenSource retains its context and omits resource on a
	// refresh. Use this request's context and carry the original MCP audience.
	fresh, err := t.exchange(ctx, "", oauth2.SetAuthURLParam("grant_type", "refresh_token"), oauth2.SetAuthURLParam("refresh_token", token.RefreshToken))
	if err != nil {
		if errors.Is(err, ErrReconnect) {
			token = &oauth2.Token{} // Concurrent waiters must not retry this revoked grant.
		}
		return nil, err
	}
	if fresh.RefreshToken == "" {
		fresh.RefreshToken = token.RefreshToken
	}
	token = fresh
	return token, nil
}

func (t *resourceTransport) exchange(ctx context.Context, code string, opts ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
	cfg := *t.config
	if code == "" {
		cfg.RedirectURL = ""
	}
	opts = append(opts, oauth2.SetAuthURLParam("resource", t.endpoint))
	token, err := cfg.Exchange(context.WithValue(ctx, oauth2.HTTPClient, t.client), code, opts...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// OAuth providers and intermediaries can echo credentials in response bodies.
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.Response != nil {
			if code == "" && re.ErrorCode == "invalid_grant" {
				return nil, ErrReconnect
			}
			return nil, fmt.Errorf("OAuth token request failed (HTTP %d)", re.Response.StatusCode)
		}
		return nil, errors.New("OAuth token request failed")
	}
	if !strings.EqualFold(token.TokenType, "Bearer") || token.AccessToken == "" {
		return nil, errors.New("OAuth issuer did not return a bearer access token")
	}
	return token, nil
}
