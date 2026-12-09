package sandboxdriver

import (
	"bytes"
	"crypto/cipher"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func keyTestRoot(t *testing.T, path string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func onlyKeyFile(t *testing.T, dir string) string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || filepath.Ext(files[0].Name()) != ".key" {
		t.Fatalf("got %d key directory entries, want one .key file", len(files))
	}
	return filepath.Join(dir, files[0].Name())
}

func TestLocalKeyConcurrentFirstOpen(t *testing.T) {
	workspace := keyTestRoot(t, t.TempDir())
	directory := filepath.Join(t.TempDir(), "new", "keys")
	const count = 12
	ciphers := make([]cipher.AEAD, count)
	var wg sync.WaitGroup
	for i := range ciphers {
		wg.Go(func() {
			var err error
			ciphers[i], err = openLocalKey(t.Context(), workspace, directory)
			if err != nil {
				t.Errorf("open %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	data := []byte("notes")
	ciphertext := ciphers[0].Seal(nil, nil, data, nil)
	for i, c := range ciphers {
		plain, err := c.Open(nil, nil, ciphertext, nil)
		if err != nil || !bytes.Equal(data, plain) {
			t.Fatalf("open %d used a different key: %v", i, err)
		}
	}
	key := onlyKeyFile(t, directory)
	info, err := os.Stat(key)
	if err != nil {
		t.Fatal(err)
	}
	if !privateOwner(info, 0600) || info.Size() != localKeySize {
		t.Fatalf("key file mode %v, size %d", info.Mode(), info.Size())
	}
}

func TestLocalKeyIsolationAndRestore(t *testing.T) {
	workspace := keyTestRoot(t, t.TempDir())
	directory := filepath.Join(t.TempDir(), "keys")
	first, err := openLocalKey(t.Context(), workspace, directory)
	if err != nil {
		t.Fatal(err)
	}
	key := onlyKeyFile(t, directory)
	saved, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	data := first.Seal(nil, nil, []byte("private"), nil)
	if err := workspace.WriteFile("note", data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := openLocalKey(t.Context(), workspace, directory); err == nil {
		t.Fatal("opened populated workspace without its key")
	}
	if _, err := os.Stat(key); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replacement key published: %v", err)
	}
	if err := os.WriteFile(key, saved, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := openLocalKey(t.Context(), workspace, directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Open(nil, nil, data, nil); err != nil {
		t.Fatalf("restored key: %v", err)
	}
	other, err := openLocalKey(t.Context(), keyTestRoot(t, t.TempDir()), directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Open(nil, nil, data, nil); err == nil {
		t.Fatal("distinct workspace used the same key")
	}
}

func TestLocalKeyRejectsUntrustedFiles(t *testing.T) {
	for _, kind := range []string{"short", "read-only", "shared", "symlink", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			workspace := keyTestRoot(t, t.TempDir())
			directory := filepath.Join(t.TempDir(), "keys")
			if _, err := openLocalKey(t.Context(), workspace, directory); err != nil {
				t.Fatal(err)
			}
			key := onlyKeyFile(t, directory)
			other := filepath.Join(t.TempDir(), "test-key")
			var err error
			switch kind {
			case "short":
				err = os.Truncate(key, 2)
			case "read-only":
				err = os.Chmod(key, 0400)
			case "shared":
				err = os.Chmod(key, 0644)
			case "symlink", "dangling":
				err = os.Rename(key, other)
				if err == nil && kind == "dangling" {
					err = os.Remove(other)
				}
				if err == nil {
					err = os.Symlink(other, key)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := openLocalKey(t.Context(), workspace, directory); err == nil {
				t.Fatal("untrusted key accepted")
			}
		})
	}
}

func TestLocalKeyDirectoryBoundaries(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	workspacePath := filepath.Join(parent, "workspace")
	if err := os.Mkdir(workspacePath, 0700); err != nil {
		t.Fatal(err)
	}
	workspace := keyTestRoot(t, workspacePath)
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(workspacePath, alias); err != nil {
		t.Fatal(err)
	}
	unsafe := t.TempDir()
	if err := os.Chmod(unsafe, 0777); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{parent, workspacePath, filepath.Join(workspacePath, "keys"), filepath.Join(alias, "new", "keys"), filepath.Join(unsafe, "keys")} {
		if _, err := openLocalKey(t.Context(), workspace, path); err == nil {
			t.Fatalf("accepted unsafe key path %s", path)
		}
	}
	files, err := workspace.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	names, err := files.Readdirnames(-1)
	if err != nil || len(names) != 0 {
		t.Fatalf("overlap created entries inside workspace: %q, %v", names, err)
	}
}

func TestLocalKeyHostAliasIdentity(t *testing.T) {
	parent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parent, "one", "work"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(filepath.Join(parent, "one"), alias); err != nil {
		t.Fatal(err)
	}
	workspace := keyTestRoot(t, filepath.Join(alias, "work"))
	keys := filepath.Join(t.TempDir(), "keys")
	a, err := openLocalKey(t.Context(), workspace, keys)
	if err != nil {
		t.Fatal(err)
	}
	real := keyTestRoot(t, filepath.Join(parent, "one", "work"))
	b, err := openLocalKey(t.Context(), real, keys)
	if err != nil {
		t.Fatal(err)
	}
	data := a.Seal(nil, nil, []byte("same binding"), nil)
	if _, err := b.Open(nil, nil, data, nil); err != nil {
		t.Fatalf("ancestor alias selected different workspace key: %v", err)
	}
}

func TestLocalKeyDefaultAndInterruptedCreation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(config, "agentplane", "keys")
	if err := os.MkdirAll(keys, 0700); err != nil {
		t.Fatal(err)
	}
	// A process killed before its key rename can leave only this private
	// unfinished temporary. Reopening must never consume it as a key.
	if err := os.WriteFile(filepath.Join(keys, ".key-unfinished"), []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	root := keyTestRoot(t, t.TempDir())
	a, err := openLocalKey(t.Context(), root, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := openLocalKey(t.Context(), root, keys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Open(nil, nil, a.Seal(nil, nil, []byte("complete key"), nil), nil); err != nil {
		t.Fatalf("explicit key directory cannot reopen default key: %v", err)
	}
}

func TestOtherManagedHandleCannotAccessRawKey(t *testing.T) {
	otherRoot := keyTestRoot(t, t.TempDir())
	other, err := openEncryptedLocalFiles(t.Context(), otherRoot, filepath.Join(t.TempDir(), "keys"))
	if err != nil {
		t.Fatal(err)
	}
	// A second embedder incorrectly selects a key directory inside the first
	// embedder's already-open grant.
	misplaced := filepath.Join(otherRoot.Name(), "misplaced")
	if _, err := openLocalKey(t.Context(), keyTestRoot(t, t.TempDir()), misplaced); err != nil {
		t.Fatal(err)
	}
	key := onlyKeyFile(t, misplaced)
	original, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	check := func(path string) {
		t.Helper()
		if value, err := other.ReadFile(t.Context(), path); err == nil || value != "" {
			t.Fatal("managed reader accessed a raw host key")
		}
		if err := other.WriteFile(t.Context(), path, "overwrite"); err == nil {
			t.Fatal("managed writer replaced a raw host key")
		}
	}
	check("misplaced/" + filepath.Base(key))
	if err := os.Link(key, filepath.Join(otherRoot.Name(), "linked")); err != nil {
		t.Fatal(err)
	}
	check("linked")
	after, err := os.ReadFile(key)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatal("host key changed")
	}
}
