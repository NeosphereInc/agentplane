package sandboxdriver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
)

var vercelSegment = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type vercelFiles struct {
	client  *http.Client
	token   string
	team    string
	session string
}

// A name must be unique for the lifetime of its workspace. Once attached,
// operations use only the session returned by this project-scoped lookup.
func openVercel(ctx context.Context, c *http.Client, name, token, team, project string) (remoteFiles, error) {
	if len(name) > 128 || !vercelSegment.MatchString(name) || token == "" || (team == "") != (project == "") {
		return nil, errors.New("invalid Vercel sandbox configuration")
	}
	v := &vercelFiles{client: &http.Client{Transport: c.Transport, Timeout: c.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, team: team, token: token}
	query := url.Values{"resume": {"true"}}
	if project != "" {
		query.Set("projectId", project)
	}
	res, err := v.request(ctx, http.MethodGet, name, query, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var opened struct {
		Sandbox struct {
			Name             string
			CurrentSessionID string
			Persistent       bool
		}
		Session struct {
			ID     string
			Status string
		}
	}
	if err := vercelJSON(res.Body, &opened); err != nil {
		return nil, err
	}
	session := opened.Session
	if opened.Sandbox.Name != name || !opened.Sandbox.Persistent || session.Status != "running" ||
		session.ID != opened.Sandbox.CurrentSessionID || !vercelSegment.MatchString(session.ID) {
		return nil, errors.New("Vercel did not return a running session for the requested persistent sandbox")
	}
	v.session = session.ID
	return v, nil
}

func (v *vercelFiles) ReadFile(ctx context.Context, name string) (string, error) {
	data, err := json.Marshal(struct {
		Path string `json:"path"`
	}{"/" + name})
	if err != nil {
		return "", err
	}
	header := http.Header{"Content-Type": {"application/json"}}
	res, err := v.request(ctx, http.MethodPost, "sessions/"+v.session+"/fs/read", url.Values{}, header, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt != "application/octet-stream" {
		return "", errors.New("unexpected Vercel file response type")
	}
	return readRemoteText(res.Body)
}

func (v *vercelFiles) WriteFile(ctx context.Context, name, content string) error {
	var body bytes.Buffer
	gz := gzip.NewWriter(&body)
	archive := tar.NewWriter(gz)
	if err := archive.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0600, Size: int64(len(content))}); err != nil {
		return err
	}
	if _, err := io.WriteString(archive, content); err != nil {
		return err
	}
	if err := archive.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	header := http.Header{"Content-Type": {"application/gzip"}, "X-Cwd": {"/"}}
	res, err := v.request(ctx, http.MethodPost, "sessions/"+v.session+"/fs/write", url.Values{}, header, &body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var ack *struct{}
	if err := vercelJSON(res.Body, &ack); err != nil {
		return err
	}
	if ack == nil {
		return errors.New("missing Vercel write acknowledgement")
	}
	return nil
}

func (v *vercelFiles) request(ctx context.Context, method, path string, query url.Values, headers http.Header, body io.Reader) (*http.Response, error) {
	if v.team != "" {
		query.Set("teamId", v.team)
	}
	u := url.URL{Scheme: "https", Host: "api.vercel.com", Path: "/v2/sandboxes/" + path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers
	}
	req.Header.Set("Authorization", "Bearer "+v.token)
	res, err := v.client.Do(req)
	if err != nil {
		return nil, vercelIOError(err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("Vercel sandbox returned HTTP %d", res.StatusCode)
	}
	return res, nil
}

func vercelJSON(r io.Reader, dest any) error {
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return vercelIOError(err)
	}
	if len(b) > limit || json.Unmarshal(b, dest) != nil {
		return errors.New("invalid Vercel sandbox response")
	}
	return nil
}

func vercelIOError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errors.New("Vercel sandbox request failed")
	}
}
