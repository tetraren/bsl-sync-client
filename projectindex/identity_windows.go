package projectindex

import (
	"fmt"
	"golang.org/x/sys/windows"
	"io/fs"
	"os"
	"syscall"
	"unsafe"
)

func fileStamp(f *os.File) string {
	h := windows.Handle(f.Fd())
	var id windows.ByHandleFileInformation
	var basic struct {
		Created, Accessed, Written, Changed int64
		Attributes, Padding                 uint32
	}
	if windows.GetFileInformationByHandle(h, &id) != nil || id.FileIndexHigh == 0 && id.FileIndexLow == 0 {
		return ""
	}
	if windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) != nil || basic.Changed == 0 {
		return ""
	}
	return fmt.Sprintf("%x:%x:%x:%x", id.VolumeSerialNumber, id.FileIndexHigh, id.FileIndexLow, basic.Changed)
}

func FolderID(root *os.Root) (string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer dir.Close()
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &info); err != nil {
		return "", err
	}
	return windowsFolderID(info), nil
}

func windowsFolderID(info windows.ByHandleFileInformation) string {
	return fmt.Sprintf("%08x:%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}

func isLink(info fs.FileInfo) bool {
	raw, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return info.Mode()&os.ModeSymlink != 0 || ok && raw.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
