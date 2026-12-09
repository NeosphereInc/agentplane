package sandboxdriver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLocalExplicitSelectionAndConfinement(t *testing.T) {
	t.Setenv("RUNTIME_API_KEY", "unused")
	dir := t.TempDir()
	w, err := OpenLocal(t.Context(), dir, filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	const text = "Notes 🌿\r\n"
	if err := w.WriteFile(t.Context(), "draft", text); err != nil {
		t.Fatal(err)
	}
	if got, err := w.ReadFile(t.Context(), "draft"); got != text || err != nil {
		t.Fatalf("read = %q, %v", got, err)
	}
	if err := w.WriteFile(t.Context(), "draft", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := w.ReadFile(t.Context(), "draft"); err != nil || got != "" {
		t.Fatalf("replaced with empty = %q, %v", got, err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "target"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "/etc/hosts", "../file", "a/../draft", "C:drive", "a\\b", "link/target", "pipe"} {
		if _, err := w.ReadFile(t.Context(), name); err == nil {
			t.Errorf("read accepted %q", name)
		}
		if err := w.WriteFile(t.Context(), name, "changed"); err == nil {
			t.Errorf("write accepted %q", name)
		}
	}
	if got, err := os.ReadFile(filepath.Join(outside, "target")); err != nil || string(got) != "outside" {
		t.Fatalf("outside file = %q, %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binary"), []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadFile(t.Context(), "binary"); err == nil {
		t.Fatal("accepted non-UTF-8 read")
	}
	if err := w.WriteFile(t.Context(), "draft", string([]byte{0xff})); err == nil {
		t.Fatal("accepted non-UTF-8 write")
	}
}

func TestLocalCancellationWhileFileLocked(t *testing.T) {
	// The plaintext adapter takes a descriptor lock on an existing draft.
	t.Setenv("AGENTPLANE_COMPLIANCE", "off")
	dir := t.TempDir()
	w, err := Open(t.Context(), "", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	file, err := os.Create(filepath.Join(dir, "draft"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := w.WriteFile(ctx, "draft", "ignored"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("locked write = %v", err)
	}
}

func TestSelectionRejectsIncompleteConfiguration(t *testing.T) {
	for _, ref := range []string{"RUNTIME_API_KEY", "VERCEL_TOKEN", "VERCEL_OIDC_TOKEN", "E2B_API_KEY", "UNKNOWN"} {
		t.Setenv(ref, "")
		if _, err := Open(t.Context(), ref, "sandbox", "/"); err == nil {
			t.Errorf("missing/unknown credential %s accepted", ref)
		}
	}
	t.Setenv("VERCEL_TOKEN", "sensitive")
	t.Setenv("VERCEL_PROJECT_ID", "")
	if _, err := Open(t.Context(), "VERCEL_TOKEN", "sandbox", "/"); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Errorf("incomplete Vercel setup reported incorrectly")
	}
	if _, err := Open(t.Context(), "", "cloud-id", t.TempDir()); err == nil {
		t.Fatal("local selection accepted cloud ID")
	}
}

func TestLocalHandleKeepsOpenedDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "workspace")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	w, err := OpenLocal(t.Context(), dir, filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	original := filepath.Join(parent, "original")
	if err := os.Rename(dir, original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile(t.Context(), "draft", "authorized"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "draft")); !os.IsNotExist(err) {
		t.Fatalf("replacement contains draft: %v", err)
	}
	if _, err := os.Stat(filepath.Join(original, "draft")); err != nil {
		t.Fatalf("draft missing from original directory: %v", err)
	}
	got, err := w.ReadFile(t.Context(), "draft")
	if err != nil || got != "authorized" {
		t.Fatalf("original draft = %q, %v", got, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ReadFile(t.Context(), "draft"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("read after Close = %v", err)
	}
}

func TestLocalWorkspaceRootSymlink(t *testing.T) {
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "workspace"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	if w, err := Open(t.Context(), "", "", alias); err == nil {
		w.Close()
		t.Fatal("Open accepted a symlink as the selected local workspace root")
	}
	w, err := OpenLocal(t.Context(), filepath.Join(alias, "workspace"), filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatalf("Open rejected a directory beneath an aliased parent: %v", err)
	}
	defer w.Close()
}

func TestOpenChecksComplianceBeforeSelectingDriver(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "invalid")
	for _, ref := range []string{"", "E2B_API_KEY"} {
		_, err := Open(t.Context(), ref, "", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "AGENTPLANE_COMPLIANCE") {
			t.Errorf("Open with %q credential returned %v", ref, err)
		}
	}
}

func TestExplicitOptOutReadsPlaintext(t *testing.T) {
	t.Setenv("AGENTPLANE_COMPLIANCE", "false")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "draft"), []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err := Open(t.Context(), "", "", root)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if got, err := w.ReadFile(t.Context(), "draft"); err != nil || got != "saved" {
		t.Fatalf("plaintext draft = %q, %v", got, err)
	}
}
