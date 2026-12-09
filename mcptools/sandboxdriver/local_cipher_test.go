package sandboxdriver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func encryptedTestWorkspace(t testing.TB, root *os.Root, keys string) *Workspace {
	t.Helper()
	files, err := openEncryptedLocalFiles(t.Context(), root, keys)
	if err != nil {
		t.Fatal(err)
	}
	return &Workspace{files: files}
}

func cipherTestRoot(t testing.TB) *os.Root {
	t.Helper()
	root, err := openLocalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func TestEncryptedLocalReadWriteReopen(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	if err := root.Mkdir("notes", 0700); err != nil {
		t.Fatal(err)
	}
	w := encryptedTestWorkspace(t, root, keys)
	const name = "notes/draft.txt"
	const text = "private notes 🌱\r\n"
	var first []byte
	for i := 0; i < 2; i++ {
		if err := w.WriteFile(t.Context(), name, text); err != nil {
			t.Fatal(err)
		}
		raw, err := root.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) != len(localFileHeader)+28+len(text) || bytes.Contains(raw, []byte(text)) || bytes.Equal(first, raw) {
			t.Fatal("invalid envelope or repeated nonce")
		}
		first = raw
	}
	reopened := encryptedTestWorkspace(t, root, keys)
	if got, err := reopened.ReadFile(t.Context(), name); err != nil || got != text {
		t.Fatalf("reopened read = %q, %v", got, err)
	}
	for _, text := range []string{"", strings.Repeat("x", maxTextBytes), "short again"} {
		if err := reopened.WriteFile(t.Context(), name, text); err != nil {
			t.Fatal(err)
		}
		if got, err := reopened.ReadFile(t.Context(), name); err != nil || got != text {
			t.Fatalf("round trip of %d bytes returned %d, %v", len(text), len(got), err)
		}
	}
	for _, text := range []string{"\xff", strings.Repeat("x", maxTextBytes+1)} {
		if err := reopened.WriteFile(t.Context(), name, text); !errors.Is(err, errWorkspaceText) {
			t.Fatalf("invalid text = %v", err)
		}
	}
	if err := root.Rename(name, "notes/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ReadFile(t.Context(), "notes/moved.txt"); !errors.Is(err, errLocalEnvelope) {
		t.Fatalf("moved file read = %v, want %v", err, errLocalEnvelope)
	}
}

func TestEncryptedLocalReopenValidatesEveryFile(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	for name, content := range map[string]string{"a": "", "b": strings.Repeat("x", 4096), "c": "last"} {
		if err := w.WriteFile(t.Context(), name, content); err != nil {
			t.Fatal(err)
		}
	}
	// WalkDir sees a small file, then a larger one, then a small one again.
	encryptedTestWorkspace(t, root, keys)
	raw, err := root.ReadFile("c")
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err := root.WriteFile("c", raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openEncryptedLocalFiles(t.Context(), root, keys); !errors.Is(err, errLocalEnvelope) {
		t.Fatalf("open with tampered final file = %v, want %v", err, errLocalEnvelope)
	}
}

func TestEncryptedLocalRefusesInvalidEnvelopes(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	const name = "file"
	if err := w.WriteFile(t.Context(), name, "original"); err != nil {
		t.Fatal(err)
	}
	raw, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Clone(raw)
	changed[len(changed)-1] ^= 1
	other := cipherTestRoot(t)
	otherWorkspace := encryptedTestWorkspace(t, other, keys)
	if err := otherWorkspace.WriteFile(t.Context(), name, "other workspace"); err != nil {
		t.Fatal(err)
	}
	foreign, err := other.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
		data []byte
	}{
		{"old plaintext", name, []byte("legacy data")},
		{"empty plaintext", name, nil},
		{"truncated header", name, []byte(localFileHeader[:4])},
		{"truncated payload", name, raw[:len(raw)-2]},
		{"bad tag", name, changed},
		{"another path", "other", raw},
		{"another workspace", name, foreign},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := root.WriteFile(tc.path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := w.ReadFile(t.Context(), tc.path); err == nil || got != "" {
				t.Fatal("released unauthenticated data")
			}
			if err := w.WriteFile(t.Context(), tc.path, "overwrite"); err == nil {
				t.Fatal("overwrote unauthenticated file")
			}
			if _, err := openEncryptedLocalFiles(t.Context(), root, keys); err == nil {
				t.Fatal("reopened invalid workspace")
			}
			got, err := root.ReadFile(tc.path)
			if err != nil || !bytes.Equal(tc.data, got) {
				t.Fatal("changed existing data")
			}
			if err := root.Remove(tc.path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEncryptedLocalRejectsLinksAndSpecialFiles(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	if err := root.Mkdir("notes", 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("notes/plain", []byte("private original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink("notes/plain", "masquerade"); err != nil {
		t.Fatal(err)
	}
	if err := root.Link("notes/plain", "hard"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(root.Name()+"/pipe", 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"notes/plain", "masquerade", "hard", "pipe"} {
		if got, err := w.ReadFile(t.Context(), name); got != "" || err == nil {
			t.Errorf("read allowed %s", name)
		}
		if err := w.WriteFile(t.Context(), name, "forbidden"); err == nil {
			t.Errorf("write allowed %s", name)
		}
	}
	if got, err := root.ReadFile("notes/plain"); err != nil || string(got) != "private original" {
		t.Fatal("original file changed")
	}
}

func TestEncryptedLocalConcurrentPublication(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	const a, b = "first text", "second text"
	if err := w.WriteFile(t.Context(), "shared", a); err != nil {
		t.Fatal(err)
	}
	var work sync.WaitGroup
	for _, text := range []string{a, b} {
		work.Go(func() {
			for range 12 {
				if err := w.WriteFile(t.Context(), "shared", text); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 12 {
		other, err := openEncryptedLocalFiles(t.Context(), root, keys)
		if err != nil {
			t.Fatal(err)
		}
		text, err := other.ReadFile(t.Context(), "shared")
		if err != nil || (text != a && text != b) {
			t.Fatalf("concurrent read = %q, %v", text, err)
		}
	}
	work.Wait()
	lock, err := lockLocalRoot(t.Context(), root, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := w.WriteFile(ctx, "shared", "cancelled"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("blocked write = %v", err)
	}
}

func BenchmarkLocalFileIO(b *testing.B) {
	for _, size := range []int{4096, 1 << 20} {
		text := strings.Repeat("a", size)
		for _, mode := range []string{"plain", "encrypted"} {
			b.Run(fmt.Sprintf("%s/%d", mode, size), func(b *testing.B) {
				root := cipherTestRoot(b)
				w := &Workspace{files: &localFiles{root}}
				if mode == "encrypted" {
					w = encryptedTestWorkspace(b, root, filepath.Join(b.TempDir(), "keys"))
				}
				if err := w.WriteFile(b.Context(), "draft", text); err != nil {
					b.Fatal(err)
				}
				b.Run("read", func(b *testing.B) {
					b.SetBytes(int64(size))
					b.ReportAllocs()
					for b.Loop() {
						if _, err := w.ReadFile(b.Context(), "draft"); err != nil {
							b.Fatal(err)
						}
					}
				})
				b.Run("overwrite", func(b *testing.B) {
					b.SetBytes(int64(size))
					b.ReportAllocs()
					for b.Loop() {
						if err := w.WriteFile(b.Context(), "draft", text); err != nil {
							b.Fatal(err)
						}
					}
				})
			})
		}
	}
}

func TestEncryptedLocalIgnoresInterruptedWrite(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	if err := w.WriteFile(t.Context(), "existing", "previous"); err != nil {
		t.Fatal(err)
	}
	const stage = stageDirectory + "/write"
	if err := root.WriteFile(stage, []byte(localFileHeader+"partial"), 0600); err != nil {
		t.Fatal(err)
	}
	w = encryptedTestWorkspace(t, root, keys)
	if got, err := w.ReadFile(t.Context(), "existing"); err != nil || got != "previous" {
		t.Fatalf("interrupted overwrite lost previous file: %q, %v", got, err)
	}
	if err := w.WriteFile(t.Context(), "published", "complete"); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover slot after next write: %v", err)
	}
	if err := w.WriteFile(t.Context(), stage, "untrusted"); err == nil {
		t.Fatal("granted staging path")
	}
}

func TestEncryptedLocalFirstWriterEstablishesWorkspaceKey(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	first := encryptedTestWorkspace(t, root, keys)
	other := encryptedTestWorkspace(t, root, filepath.Join(t.TempDir(), "other-keys"))
	if err := first.WriteFile(t.Context(), "first", "established"); err != nil {
		t.Fatal(err)
	}
	if err := other.WriteFile(t.Context(), "different", "wrong key"); err == nil {
		t.Fatal("published a second key into an established workspace")
	}
	if _, err := root.Lstat("different"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign destination exists: %v", err)
	}
	reopened := encryptedTestWorkspace(t, root, keys)
	if got, err := reopened.ReadFile(t.Context(), "first"); err != nil || got != "established" {
		t.Fatalf("reopened first key: %q, %v", got, err)
	}
}

// Each case leaves the private slot as a crash at one publication step would.
func TestEncryptedLocalCrashLeavesPreviousOrNewFile(t *testing.T) {
	const stage = stageDirectory + "/write"
	for _, test := range []struct {
		name  string
		crash func(root *os.Root, sealed []byte) error
		want  string
	}{
		{"create before link", func(root *os.Root, sealed []byte) error {
			if err := root.Remove("draft"); err != nil {
				return err
			}
			return root.WriteFile(stage, sealed, 0600)
		}, ""},
		{"create after link", func(root *os.Root, _ []byte) error {
			return root.Link("draft", stage)
		}, "new"},
		{"overwrite before rename", func(root *os.Root, sealed []byte) error {
			return root.WriteFile(stage, sealed, 0600)
		}, "previous"},
		{"overwrite after rename", func(root *os.Root, _ []byte) error {
			return root.Link("draft", stage)
		}, "new"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
			w := encryptedTestWorkspace(t, root, keys)
			if err := w.WriteFile(t.Context(), "other", "unchanged"); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteFile(t.Context(), "draft", "new"); err != nil {
				t.Fatal(err)
			}
			sealed, err := root.ReadFile("draft")
			if err != nil {
				t.Fatal(err)
			}
			if test.want == "previous" {
				if err := w.WriteFile(t.Context(), "draft", "previous"); err != nil {
					t.Fatal(err)
				}
			}
			if err := test.crash(root, sealed); err != nil {
				t.Fatal(err)
			}
			w = encryptedTestWorkspace(t, root, keys)
			got, err := w.ReadFile(t.Context(), "draft")
			if test.want == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unpublished create = %q, %v", got, err)
				}
			} else if err != nil || got != test.want {
				t.Fatalf("recovered draft = %q, %v; want %q", got, err, test.want)
			}
			if err := w.WriteFile(t.Context(), "draft", "next"); err != nil {
				t.Fatal(err)
			}
			if _, err := root.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("staging slot after next write: %v", err)
			}
		})
	}
}

func TestEncryptedLocalReturnsDirectorySyncFailure(t *testing.T) {
	root, keys := cipherTestRoot(t), filepath.Join(t.TempDir(), "keys")
	w := encryptedTestWorkspace(t, root, keys)
	failure := errors.New("sync failed")
	sync := syncLocalDirectory
	t.Cleanup(func() { syncLocalDirectory = sync })
	syncLocalDirectory = func(root *os.Root, dir string) error {
		// The parent is synced only once the new name is visible.
		if _, err := root.Lstat(filepath.Join(dir, "draft")); err != nil {
			t.Errorf("synced before publication: %v", err)
		}
		return failure
	}
	for _, text := range []string{"created", "replaced"} {
		if err := w.WriteFile(t.Context(), "draft", text); !errors.Is(err, failure) {
			t.Fatalf("write with failed sync = %v", err)
		}
		reopened := encryptedTestWorkspace(t, root, keys)
		if got, err := reopened.ReadFile(t.Context(), "draft"); err != nil || got != text {
			t.Fatalf("visible after failed sync = %q, %v", got, err)
		}
	}
}
