package sandboxdriver

import (
	"bytes"
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"syscall"
	"unicode/utf8"
)

// File format v1: magic and version, followed by AES-256-GCM's random
// 12-byte nonce, ciphertext and 16-byte tag. The associated data is the
// header and the workspace path, so a ciphertext opens only at the path it
// was written for, with its workspace's key. Writes go through a staging
// slot in the destination's directory, so a crash leaves the old or the new
// complete file.
const localFileHeader = "\x89APF\r\n\x1a\n\x01"
const stageDirectory = ".agentplane-tmp"

var errLocalEnvelope = errors.New("invalid encrypted workspace file")

type encryptedLocalFiles struct {
	root        *os.Root
	aead        cipher.AEAD
	verifiedKey atomic.Bool // This handle has authenticated or created a workspace data file.
}

// lockLocalRoot locks the directory itself, keeping lock files out of it.
func lockLocalRoot(ctx context.Context, root *os.Root, mode int) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := lockFile(ctx, dir, mode); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func openEncryptedLocalFiles(ctx context.Context, root *os.Root, keyDirectory string) (remoteFiles, error) {
	lock, err := lockLocalRoot(ctx, root, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	aead, err := openLocalKey(ctx, root, keyDirectory)
	if err != nil {
		return nil, err
	}
	files := &encryptedLocalFiles{root: root, aead: aead}
	if err := files.verifyContents(ctx, false); err != nil {
		return nil, fmt.Errorf("validate encrypted workspace: %w", err)
	}
	return files, nil
}

func (f *encryptedLocalFiles) verifyContents(ctx context.Context, firstOnly bool) error {
	return fs.WalkDir(f.root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		if entry.IsDir() && strings.EqualFold(entry.Name(), stageDirectory) {
			return fs.SkipDir
		}
		if entry.IsDir() {
			return nil
		}
		if _, err := f.read(name); err != nil {
			return err
		}
		f.verifiedKey.Store(true)
		if firstOnly {
			return fs.SkipAll
		}
		return nil
	})
}

// read authenticates one regular file. Opening nonblocking rejects a FIFO
// without waiting for a peer.
func (f *encryptedLocalFiles) read(name string) ([]byte, error) {
	file, err := f.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.Join(err, errors.New("encrypted workspace file must be a regular file"))
	}
	// An oversized file is cut short here and then fails authentication.
	data, err := io.ReadAll(io.LimitReader(file, int64(maxTextBytes+len(localFileHeader)+f.aead.Overhead()+1)))
	if err != nil {
		return nil, err
	}
	payload, ok := bytes.CutPrefix(data, []byte(localFileHeader))
	plain, err := f.aead.Open(payload[:0], nil, payload, []byte(localFileHeader+name))
	if !ok || err != nil {
		return nil, errLocalEnvelope
	}
	if !utf8.Valid(plain) {
		return nil, errWorkspaceText
	}
	return plain, nil
}

func (f *encryptedLocalFiles) ReadFile(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data, err := f.read(name)
	return string(data), err
}

func (f *encryptedLocalFiles) WriteFile(ctx context.Context, name, content string) error {
	for component := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(component, stageDirectory) {
			return errors.New("workspace staging directory is reserved")
		}
	}
	lock, err := lockLocalRoot(ctx, f.root, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	// Two handles can attach to the same empty directory with different
	// host key directories. The first publication determines its key.
	if !f.verifiedKey.Load() {
		if err := f.verifyContents(ctx, true); err != nil {
			return err
		}
	}
	// Replace only a file that this key authenticates at this path.
	_, err = f.read(name)
	exists := err == nil
	if !exists && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	stage := path.Join(path.Dir(name), stageDirectory)
	if err := f.root.Mkdir(stage, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	sealed := f.aead.Seal([]byte(localFileHeader), nil, []byte(content), []byte(localFileHeader+name))
	if err := publishLocalFile(f.root, stage+"/write", name, sealed, exists); err != nil {
		return err
	}
	f.verifiedKey.Store(true)
	return nil
}

// publishLocalFile syncs data under temp, then renames it over name or links
// it to a new name, so an unrelated file that appears meanwhile is never
// replaced. Syncing the parent persists the name. A slot left by a crash is
// discarded by the directory's next publication.
func publishLocalFile(dir *os.Root, temp, name string, data []byte, replace bool) error {
	dir.Remove(temp)
	file, err := dir.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(temp)
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if replace {
		err = dir.Rename(temp, name)
	} else {
		err = dir.Link(temp, name)
	}
	if err != nil {
		return err
	}
	return syncLocalDirectory(dir, path.Dir(name))
}

// syncLocalDirectory is a variable so tests can observe and fail the sync.
// On macOS, os.File.Sync issues F_FULLFSYNC.
var syncLocalDirectory = func(root *os.Root, dir string) error {
	file, err := root.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
