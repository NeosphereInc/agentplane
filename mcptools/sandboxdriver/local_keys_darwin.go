package sandboxdriver

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// physicalDirectory returns the filesystem's spelling of the open directory.
func physicalDirectory(root *os.Root) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	var path [1024]byte // Darwin MAXPATHLEN required by F_GETPATH.
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, dir.Fd(), syscall.F_GETPATH, uintptr(unsafe.Pointer(&path[0]))); errno != 0 {
		return "", errno
	}
	name, _, _ := bytes.Cut(path[:], []byte{0})
	return string(name), nil
}
