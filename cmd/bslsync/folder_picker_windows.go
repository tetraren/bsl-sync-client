package main

import (
	"fmt"
	"syscall"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

// These are the IFileDialog slots used through IFileOpenDialog.
type fileDialogMethods struct {
	_                      [2]uintptr
	release, show          uintptr
	_                      [5]uintptr
	setOptions, getOptions uintptr
	_                      [6]uintptr
	setTitle               uintptr
	_                      [2]uintptr
	getResult              uintptr
}

type shellItemMethods struct {
	_              [2]uintptr
	release        uintptr
	_              [2]uintptr
	getDisplayName uintptr
}

var folderDialogClass = win.CLSID{Data1: 0xdc1c5a9c, Data2: 0xe88a, Data3: 0x4dde,
	Data4: [8]byte{0xa5, 0xa1, 0x60, 0xf8, 0x2a, 0x20, 0xae, 0xf7}}
var fileOpenDialogIID = win.IID{Data1: 0xd57c7288, Data2: 0xd4ad, Data3: 0x4768,
	Data4: [8]byte{0xbe, 0x02, 0x9d, 0x96, 0x95, 0x32, 0xd9, 0x60}}

func openDirectory(owner win.HWND) (string, error) {
	const (
		noChangeDir     = 0x00000008
		pickFolders     = 0x00000020
		forceFileSystem = 0x00000040
		pathMustExist   = 0x00000800
		dontAddToRecent = 0x02000000
		fileSystemPath  = 0x80058000
		dialogCanceled  = 0x800704c7
	)
	hr := win.CoInitializeEx(nil, win.COINIT_APARTMENTTHREADED)
	if int32(hr) < 0 {
		return "", folderDialogError(uint32(hr))
	}
	defer win.CoUninitialize()

	var dialog unsafe.Pointer
	hr = win.CoCreateInstance(&folderDialogClass, nil, win.CLSCTX_INPROC_SERVER, &fileOpenDialogIID, &dialog)
	if int32(hr) < 0 {
		return "", folderDialogError(uint32(hr))
	}
	methods := *(**fileDialogMethods)(dialog)
	defer syscall.SyscallN(methods.release, uintptr(dialog))

	var options uint32
	result, _, _ := syscall.SyscallN(methods.getOptions, uintptr(dialog), uintptr(unsafe.Pointer(&options)))
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	options |= noChangeDir | pickFolders | forceFileSystem | pathMustExist | dontAddToRecent
	result, _, _ = syscall.SyscallN(methods.setOptions, uintptr(dialog), uintptr(options))
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	caption, _ := windows.UTF16PtrFromString("Открытие каталога")
	result, _, _ = syscall.SyscallN(methods.setTitle, uintptr(dialog), uintptr(unsafe.Pointer(caption)))
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	result, _, _ = syscall.SyscallN(methods.show, uintptr(dialog), uintptr(owner))
	if uint32(result) == dialogCanceled {
		return "", nil
	}
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	var item unsafe.Pointer
	result, _, _ = syscall.SyscallN(methods.getResult, uintptr(dialog), uintptr(unsafe.Pointer(&item)))
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	itemMethods := *(**shellItemMethods)(item)
	defer syscall.SyscallN(itemMethods.release, uintptr(item))

	var name *uint16
	result, _, _ = syscall.SyscallN(itemMethods.getDisplayName, uintptr(item), fileSystemPath, uintptr(unsafe.Pointer(&name)))
	if int32(result) < 0 {
		return "", folderDialogError(uint32(result))
	}
	path := windows.UTF16PtrToString(name)
	win.CoTaskMemFree(uintptr(unsafe.Pointer(name)))
	return path, nil
}

func folderDialogError(code uint32) error {
	return fmt.Errorf("не удалось открыть каталог (код 0x%08x)", code)
}
