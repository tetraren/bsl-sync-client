//go:build linux || darwin

package projectindex

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func FolderID(root *os.Root) (string, error) {
	info, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	raw := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%x:%x", raw.Dev, raw.Ino), nil
}

func isLink(info fs.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }

func fileStamp(_ *os.File) string { return "" }
