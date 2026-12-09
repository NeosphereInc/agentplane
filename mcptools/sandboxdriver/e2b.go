package sandboxdriver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
)

var e2bID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// openE2B connects or resumes the supplied ID. The account key is only
// used here. The returned capability holds the guest token and routing ID.
func openE2B(ctx context.Context, c *http.Client, id, apiKey string) (remoteFiles, error) {
	if !e2bID.MatchString(id) || apiKey == "" {
		return nil, errors.New("invalid E2B sandbox configuration")
	}
	client := &http.Client{Transport: c.Transport, Timeout: c.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.e2b.app/v2/sandboxes/"+id+"/connect", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", apiKey)
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("E2B sandbox connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("E2B sandbox connect returned HTTP %d", res.StatusCode)
	}
	var sandbox struct {
		SandboxID       string
		Domain          string
		EnvdAccessToken string
	}
	if !readE2BJSON(res.Body, &sandbox) ||
		sandbox.SandboxID != id || sandbox.EnvdAccessToken == "" || sandbox.EnvdAccessToken == apiKey {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("E2B did not return the requested secure sandbox")
	}
	// Use E2B's stable routing host and explicit sandbox headers. A domain
	// returned as metadata must never direct the guest token to another host.
	switch sandbox.Domain {
	case "":
		sandbox.Domain = "e2b.app"
	case "e2b.app", "e2b.dev", "e2b.pro":
	default:
		return nil, errors.New("unsupported E2B sandbox domain")
	}
	return &e2bFiles{client: client, endpoint: "https://sandbox." + sandbox.Domain + "/files", id: id, token: sandbox.EnvdAccessToken}, nil
}

type e2bFiles struct {
	client              *http.Client
	endpoint, id, token string
}

// The native file service acts as envd inside a dedicated sandbox. The host
// authorizes the whole guest filesystem before attaching this capability.
func (f *e2bFiles) request(ctx context.Context, method, name, mediaType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.endpoint+"?"+url.Values{"path": {"/" + name}}.Encode(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("E2b-Sandbox-Id", f.id)
	req.Header.Set("E2b-Sandbox-Port", "49983")
	req.Header.Set("X-Access-Token", f.token)
	if mediaType != "" {
		req.Header.Set("Content-Type", mediaType)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("E2B file request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("E2B file service returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (f *e2bFiles) ReadFile(ctx context.Context, name string) (string, error) {
	resp, err := f.request(ctx, http.MethodGet, name, "", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return readRemoteText(resp.Body)
}

func (f *e2bFiles) WriteFile(ctx context.Context, name, content string) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "file")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(part, content); err != nil {
		return err
	}
	if err := form.Close(); err != nil {
		return err
	}
	resp, err := f.request(ctx, http.MethodPost, name, form.FormDataContentType(), &body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var files []struct{ Path, Type string }
	if !readE2BJSON(resp.Body, &files) || len(files) != 1 || files[0].Path != "/"+name || files[0].Type != "file" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("E2B did not confirm the workspace write")
	}
	return nil
}

func readE2BJSON(r io.Reader, v any) bool {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, v) == nil
}
