package sandboxdriver

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

// localFiles accesses ordinary workspace data in one authorized directory.
// The host owns its mount layout, including device nodes and bind mounts.
type localFiles struct{ root *os.Root }

func openLocalRoot(path string) (*os.Root, error) {
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err != nil {
		dir.Close()
		return nil, err
	}
	// Lstat follows ancestor aliases but identifies the final entry itself.
	// Keep the opened directory pinned while comparing the two identities.
	selected, err := os.Lstat(path)
	if err == nil && !os.SameFile(opened, selected) {
		err = errors.New("local workspace root is a symlink or changed while opening")
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func (f *localFiles) openFile(ctx context.Context, name string, flag int) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Opening nonblocking permits rejecting a FIFO without waiting for a peer.
	file, err := f.root.OpenFile(name, flag|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("workspace file must be a regular file")
	}
	// Serialize cooperating writers across local directory handles.
	// The OS releases the lock when the descriptor closes, including on exit.
	lock := syscall.LOCK_SH
	if flag&os.O_WRONLY != 0 {
		lock = syscall.LOCK_EX
	}
	if err := lockFile(ctx, file, lock); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func lockFile(ctx context.Context, file *os.File, lock int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(file.Fd()), lock|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (f *localFiles) ReadFile(ctx context.Context, name string) (string, error) {
	file, err := f.openFile(ctx, name, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return readRemoteText(file)
}

func (f *localFiles) WriteFile(ctx context.Context, name, content string) error {
	file, err := f.openFile(ctx, name, os.O_WRONLY|os.O_CREATE)
	if err != nil {
		return err
	}
	// Truncate only after checking the opened descriptor. Write through the
	// authorized inode so existing ACLs, ownership and symlinks are preserved.
	if _, err = file.WriteString(content); err == nil {
		err = file.Truncate(int64(len(content)))
	}
	closeErr := file.Close()
	return errors.Join(err, closeErr)
}
