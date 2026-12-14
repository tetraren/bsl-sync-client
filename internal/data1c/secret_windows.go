//go:build windows

package data1c

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PasswordVault stores per-DataSource 1C passwords encrypted with Windows DPAPI (CurrentUser).
type PasswordVault struct {
	dir string
}

func NewPasswordVault(dataDir string) *PasswordVault {
	return &PasswordVault{dir: filepath.Join(dataDir, "data-secrets")}
}

func (v *PasswordVault) pathFor(sourceID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sourceID)))
	return filepath.Join(v.dir, "cred-"+hex.EncodeToString(sum[:16])+".dpapi")
}

func (v *PasswordVault) Save(sourceID, password string) error {
	if strings.TrimSpace(sourceID) == "" {
		return errors.New("empty data source id")
	}
	if password == "" {
		return v.Delete(sourceID)
	}
	if err := os.MkdirAll(v.dir, 0700); err != nil {
		return err
	}
	protected, err := dpapiCrypt([]byte(password), true)
	if err != nil {
		return err
	}
	target := v.pathFor(sourceID)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, protected, 0600); err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	to, err := windows.UTF16PtrFromString(target)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (v *PasswordVault) Load(sourceID string) (string, error) {
	if strings.TrimSpace(sourceID) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(v.pathFor(sourceID))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	plain, err := dpapiCrypt(raw, false)
	if err != nil {
		return "", errors.New("сохранённый пароль ИБ недоступен для текущего пользователя Windows")
	}
	return string(plain), nil
}

func (v *PasswordVault) Delete(sourceID string) error {
	err := os.Remove(v.pathFor(sourceID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func dpapiCrypt(raw []byte, protect bool) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty secret")
	}
	in := windows.DataBlob{Size: uint32(len(raw)), Data: &raw[0]}
	var out windows.DataBlob
	var err error
	if protect {
		err = windows.CryptProtectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	} else {
		err = windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	}
	if err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}
