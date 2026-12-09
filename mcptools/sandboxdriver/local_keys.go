package sandboxdriver

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

const localKeySize = 32

var errKeyOverlap = errors.New("workspace and key directory must be disjoint")

// openLocalKey names a workspace's key by the workspace's physical path, in a
// private host directory outside the workspace. Restoring both directories at
// the same workspace path preserves its key.
func openLocalKey(ctx context.Context, workspace *os.Root, keyDirectory string) (cipher.AEAD, error) {
	if keyDirectory == "" {
		config, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		keyDirectory = filepath.Join(config, "agentplane", "keys")
	}
	if !filepath.IsAbs(keyDirectory) || filepath.Clean(keyDirectory) != keyDirectory {
		return nil, errors.New("key directory requires a clean absolute path")
	}
	workspacePath, err := physicalDirectory(workspace)
	if err != nil {
		return nil, err
	}
	workspaceInfo, err := workspace.Stat(".")
	if err != nil {
		return nil, err
	}
	// Another OS user who can rename a key directory or a parent could move
	// keys into an exposed place. Sticky directories protect our entries.
	trusted := func(info os.FileInfo) error {
		stat := info.Sys().(*syscall.Stat_t)
		if os.SameFile(info, workspaceInfo) {
			return errKeyOverlap
		}
		if !info.IsDir() || (stat.Uid != 0 && int(stat.Uid) != os.Geteuid()) ||
			(info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return errors.New("key directory has an untrusted writable parent")
		}
		return nil
	}
	// Check the existing part of the configured path before creating any of it.
	if err := eachAncestor(keyDirectory, trusted); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(keyDirectory, 0700); err != nil {
		return nil, err
	}
	keys, err := os.OpenRoot(keyDirectory)
	if err != nil {
		return nil, err
	}
	defer keys.Close()
	keysInfo, err := keys.Stat(".")
	if err != nil {
		return nil, err
	}
	if !privateOwner(keysInfo, os.ModeDir|0700) {
		return nil, errors.New("key directory must be engine-owned with mode 0700")
	}
	keysPath, err := physicalDirectory(keys)
	if err == nil {
		err = eachAncestor(keysPath, trusted)
	}
	if err == nil {
		err = eachAncestor(workspacePath, func(info os.FileInfo) error {
			if os.SameFile(info, keysInfo) {
				return errKeyOverlap
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	// Serialize lookup and creation across handles and processes.
	lock, err := lockLocalRoot(ctx, keys, syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	name := fmt.Sprintf("%x.key", sha256.Sum256([]byte(workspacePath)))
	key, err := readLocalKey(keys, name)
	if errors.Is(err, fs.ErrNotExist) {
		// A workspace restored without its key must fail, not get a new key.
		err = fs.WalkDir(workspace.FS(), ".", func(_ string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				err = errors.New("workspace contains files without a matching host key")
			}
			return errors.Join(err, ctx.Err())
		})
		if err == nil {
			key = make([]byte, localKeySize)
			rand.Read(key)
			err = publishLocalFile(keys, ".key-tmp", name, key, false)
			clear(key)
		}
		if err == nil {
			key, err = readLocalKey(keys, name)
		}
	}
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	clear(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func readLocalKey(keys *os.Root, name string) ([]byte, error) {
	info, err := keys.Lstat(name)
	if err == nil && !privateOwner(info, 0600) {
		err = errors.New("invalid local workspace key file")
	}
	if err != nil {
		return nil, err
	}
	key, err := keys.ReadFile(name)
	if err == nil && len(key) != localKeySize {
		err = errors.New("invalid local workspace key size")
	}
	return key, err
}

func privateOwner(info os.FileInfo, mode os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode() == mode
}

// eachAncestor checks path and each parent, skipping any not yet created.
func eachAncestor(path string, check func(os.FileInfo) error) error {
	for {
		info, err := os.Stat(path)
		if err == nil {
			err = check(info)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if path == filepath.Dir(path) {
			return nil
		}
		path = filepath.Dir(path)
	}
}
