package sandboxdriver

import (
	"fmt"
	"os"
)

// physicalDirectory returns the kernel's name for the open directory.
func physicalDirectory(root *os.Root) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dir.Fd()))
}
