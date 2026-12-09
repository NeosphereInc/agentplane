package sandboxdriver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/NeosphereInc/agentplane/internal/compliance"
)

const maxTextBytes = 8 << 20

var errWorkspaceText = errors.New("workspace text must be valid UTF-8 and at most 8 MiB")

type remoteFiles interface {
	ReadFile(context.Context, string) (string, error)
	WriteFile(context.Context, string, string) error
}

// Workspace is a host-selected local directory or a whole dedicated cloud guest.
type Workspace struct {
	files     remoteFiles
	localRoot *os.Root
}

// Open attaches to an existing workspace using the named host credential.
// For a local directory, leave credentialRef and workspaceID empty. The
// selected directory itself must not be a symlink. For a dedicated cloud
// guest, root must explicitly be "/" to grant the whole guest.
func Open(ctx context.Context, credentialRef, workspaceID, root string) (*Workspace, error) {
	return open(ctx, credentialRef, workspaceID, root, "")
}

// OpenLocal attaches a local workspace using a private key directory. An empty
// keyDirectory selects the engine account’s default.
func OpenLocal(ctx context.Context, root, keyDirectory string) (*Workspace, error) {
	return open(ctx, "", "", root, keyDirectory)
}

func open(ctx context.Context, credentialRef, workspaceID, root, keyDirectory string) (*Workspace, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	enabled, err := compliance.Mode()
	if err != nil {
		return nil, err
	}
	if credentialRef == "" {
		if _, err := compliance.Check(); err != nil {
			return nil, err
		}
		if workspaceID != "" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return nil, errors.New("local workspace requires an empty ID and a clean absolute directory")
		}
		dir, err := openLocalRoot(root)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return &Workspace{files: &localFiles{root: dir}, localRoot: dir}, nil
		}
		files, err := openEncryptedLocalFiles(ctx, dir, keyDirectory)
		if err != nil {
			dir.Close()
			return nil, err
		}
		return &Workspace{files: files, localRoot: dir}, nil
	}
	if root != "/" || workspaceID == "" {
		return nil, errors.New("cloud workspace requires an existing ID and an explicit whole-guest root (/)")
	}
	switch credentialRef {
	case "RUNTIME_API_KEY", "VERCEL_TOKEN", "VERCEL_OIDC_TOKEN", "E2B_API_KEY":
	default:
		return nil, errors.New("unknown sandbox credential reference")
	}
	token := os.Getenv(credentialRef)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("missing %s for sandbox", credentialRef)
	}
	client := &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	var files remoteFiles
	switch credentialRef {
	case "RUNTIME_API_KEY":
		files, err = openRuntime(ctx, client, workspaceID, token)
	case "VERCEL_TOKEN", "VERCEL_OIDC_TOKEN":
		var team, project string
		if credentialRef == "VERCEL_TOKEN" {
			team, project = os.Getenv("VERCEL_TEAM_ID"), os.Getenv("VERCEL_PROJECT_ID")
			if strings.TrimSpace(team) == "" || strings.TrimSpace(project) == "" {
				return nil, errors.New("Vercel access token requires VERCEL_TEAM_ID and VERCEL_PROJECT_ID")
			}
		}
		files, err = openVercel(ctx, client, workspaceID, token, team, project)
	case "E2B_API_KEY":
		files, err = openE2B(ctx, client, workspaceID, token)
	}
	if err != nil {
		return nil, err
	}
	return &Workspace{files: files}, nil
}

// Close releases the local directory handle. Closing a cloud attachment leaves
// the provider workspace running.
func (w *Workspace) Close() error {
	if w.localRoot != nil {
		return w.localRoot.Close()
	}
	return nil
}

func (w *Workspace) validate(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	drive := len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z'))
	if w.files == nil || drive || name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\x00\\") {
		return errors.New("invalid workspace or relative path")
	}
	return nil
}

func (w *Workspace) ReadFile(ctx context.Context, name string) (string, error) {
	if err := w.validate(ctx, name); err != nil {
		return "", err
	}
	return w.files.ReadFile(ctx, name)
}

func (w *Workspace) WriteFile(ctx context.Context, name, content string) error {
	if err := w.validate(ctx, name); err != nil {
		return err
	}
	if len(content) > maxTextBytes || !utf8.ValidString(content) {
		return errWorkspaceText
	}
	return w.files.WriteFile(ctx, name, content)
}

func readRemoteText(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxTextBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxTextBytes || !utf8.Valid(data) {
		return "", errWorkspaceText
	}
	return string(data), nil
}
