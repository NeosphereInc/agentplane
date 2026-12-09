package mcpoauth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Wrong-state requests are ignored so an unrelated local request cannot consume
// the only callback for a login in progress.
func receiveCode(ctx context.Context, listener net.Listener, state string, issuer *oauthex.AuthServerMeta, open func(context.Context) error) (string, error) {
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	serveErr := make(chan error, 1)
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if r.Host != listener.Addr().String() || r.URL.Path != "/callback" || r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			q, err := url.ParseQuery(r.URL.RawQuery)
			if err != nil || len(q["state"]) != 1 || q.Get("state") != state {
				http.Error(w, "Invalid authorization state.", http.StatusBadRequest)
				return
			}
			var res result
			switch {
			case len(q["iss"]) > 1 || (q.Has("iss") || issuer.AuthorizationResponseIssParameterSupported) && q.Get("iss") != issuer.Issuer:
				res.err = errors.New("OAuth callback issuer mismatch")
			case q.Has("error"):
				res.err = errors.New("authorization was declined or failed")
			case len(q["code"]) != 1 || q.Get("code") == "":
				res.err = errors.New("OAuth callback missing authorization code")
			default:
				res.code = q.Get("code")
			}
			if res.err != nil {
				http.Error(w, "Authorization failed. Return to the application.", http.StatusBadRequest)
			} else {
				io.WriteString(w, "Authorization received. You may close this tab.")
			}
			// Deliver the browser's response before Connect closes its listener.
			http.NewResponseController(w).Flush()
			select {
			case done <- res:
			default:
			}
		}),
	}
	go func() { serveErr <- server.Serve(listener) }()
	defer server.Close()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Desktop launchers may exit immediately, fail to find a browser, or
	// stay attached for the browser's lifetime. The redirect completes login.
	openCtx, cancelOpen := context.WithCancel(ctx)
	defer cancelOpen()
	opened := make(chan error, 1)
	go func() { opened <- open(openCtx) }()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case err := <-serveErr:
			return "", err
		case res := <-done:
			return res.code, res.err
		case err := <-opened:
			if err != nil {
				select {
				case res := <-done:
					return res.code, res.err
				default:
					return "", err
				}
			}
			// Successful dispatch leaves the single-result channel idle.
		}
	}
}
