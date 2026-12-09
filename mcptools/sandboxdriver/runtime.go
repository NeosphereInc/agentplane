package sandboxdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var runtimeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type runtimeFiles struct {
	client *http.Client
	url    string
	token  string
}

func (f *runtimeFiles) request(ctx context.Context, method, suffix string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, f.url+suffix, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("Runtime workspace returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func readRuntimeJSON(r io.Reader, target any) error {
	const maxMetadata = 1 << 20
	data, err := io.ReadAll(io.LimitReader(r, maxMetadata+1))
	if err != nil {
		return err
	}
	if len(data) > maxMetadata || json.Unmarshal(data, target) != nil {
		return errors.New("invalid Runtime workspace response")
	}
	return nil
}

func openRuntime(ctx context.Context, client *http.Client, id, token string) (remoteFiles, error) {
	if !runtimeID.MatchString(id) || token == "" {
		return nil, errors.New("invalid Runtime workspace ID or credential")
	}
	files := &runtimeFiles{client, "https://api.withruntime.com/v2/workspaces/" + id, token}
	state := func(method, suffix string) (string, error) {
		resp, err := files.request(ctx, method, suffix, nil)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var instance struct{ ID, Object, State string }
		if err := readRuntimeJSON(resp.Body, &instance); err != nil {
			return "", err
		}
		if instance.ID != id || instance.Object != "workspace" {
			return "", errors.New("Runtime returned a different workspace")
		}
		return instance.State, nil
	}
	status, err := state(http.MethodGet, "")
	if err == nil && status == "paused" {
		status, err = state(http.MethodPost, ":resume")
	}
	if err != nil {
		return nil, err
	}
	if status != "running" {
		return nil, errors.New("Runtime workspace is not running")
	}
	return files, nil
}

func (f *runtimeFiles) ReadFile(ctx context.Context, name string) (string, error) {
	resp, err := f.request(ctx, http.MethodGet, "/files?path="+url.QueryEscape("/"+name), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return readRemoteText(resp.Body)
}

func (f *runtimeFiles) WriteFile(ctx context.Context, name, text string) error {
	path := "/" + name
	resp, err := f.request(ctx, http.MethodPut, "/files?path="+url.QueryEscape(path), strings.NewReader(text))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var receipt struct {
		Path string
		Size *int64
	}
	if err := readRuntimeJSON(resp.Body, &receipt); err != nil {
		return err
	}
	if receipt.Path != path || receipt.Size == nil || *receipt.Size != int64(len(text)) {
		return errors.New("Runtime did not confirm the complete workspace write")
	}
	return nil
}
