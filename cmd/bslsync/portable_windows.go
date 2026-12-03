package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"bsl-sync-client/internal/syncclient"
	"bsl-sync-client/projectindex"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const portableFolder = "bsl-sync-data"

func dataDirectory(executable string) (string, error) {
	portable := filepath.Join(filepath.Dir(executable), portableFolder)
	fallback := ""
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		fallback = filepath.Join(base, "BSLSyncClient")
	}
	// Once AppData is in use, keep its binding when the executable folder later becomes writable.
	if fallback != "" {
		if _, err := os.Stat(filepath.Join(fallback, "settings.json")); err == nil {
			if _, err := os.Stat(filepath.Join(portable, "settings.json")); errors.Is(err, fs.ErrNotExist) {
				return fallback, writableDirectory(fallback)
			}
		}
	}
	if err := writableDirectory(portable); err == nil {
		return portable, nil
	}
	if fallback == "" {
		return "", errors.New("папка приложения недоступна для записи и Windows не указала путь к AppData")
	}
	if err := writableDirectory(fallback); err != nil {
		return "", err
	}
	return fallback, nil
}

func writableDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(dir, ".write-test-")
	if err != nil {
		return err
	}
	return errors.Join(probe.Close(), os.Remove(probe.Name()))
}

func lockInstance(dir string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(filepath.Join(dir, "client.lock"))
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
		windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

func saveFile(name string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(name), ".bsl-sync-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(file.Name())
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func loadConfig(dir string) (syncclient.Config, error) {
	config := syncclient.Config{Hub: "https://myvpn.mytunnel.org/sync"}
	raw, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return config, err
	}
	seen := make(map[string]bool)
	localIDs := make(map[string]bool)
	for _, project := range config.Projects {
		if err := syncclient.ValidateProject(project); err != nil {
			return config, err
		}
		if seen[project.Name] {
			return config, errors.New("в настройках повторяется имя проекта")
		}
		seen[project.Name] = true
		if id := project.LocalProjectID; id != "" {
			if localIDs[id] {
				return config, errors.New("в настройках повторяется идентификатор локального проекта")
			}
			localIDs[id] = true
		}
	}
	for _, id := range config.LocalRemovals {
		if !syncclient.ValidLocalProjectID(id) {
			return config, errors.New("в очереди отключения указан недопустимый идентификатор локального проекта")
		}
	}
	return config, nil
}

func saveConfig(dir string, config syncclient.Config) error {
	raw, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return saveFile(filepath.Join(dir, "settings.json"), append(raw, '\n'))
}

type vault struct{ name string }

func newVault(dir string, config syncclient.Config) vault {
	id := sha256.Sum256([]byte(config.Issuer + "\n" + config.ClientID + "\n" + config.Hub))
	return vault{filepath.Join(dir, "session-"+hex.EncodeToString(id[:16])+".dpapi")}
}

func (v vault) Load() ([]byte, error) {
	raw, err := os.ReadFile(v.name)
	if err != nil {
		return nil, err
	}
	clear, err := crypt(raw, false)
	if err != nil {
		return nil, errors.New("сохранённый вход недоступен для этого пользователя Windows. Войдите снова")
	}
	return clear, nil
}

func (v vault) Save(data []byte) error {
	protected, err := crypt(data, true)
	if err != nil {
		return err
	}
	return saveFile(v.name, protected)
}

func (v vault) Clear() error {
	err := os.Remove(v.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func crypt(raw []byte, protect bool) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("пустые данные сеанса")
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

func folderIdentity(root *os.Root) (string, error) {
	return projectindex.FolderID(root)
}

func openBrowser(address string) error {
	verb, _ := windows.UTF16PtrFromString("open")
	target, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, target, nil, nil, windows.SW_SHOWNORMAL)
}

const startupKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const startupName = "BSLSyncClient"

func startupCommand(exe string) string { return `"` + exe + `" --tray` }

func startsAtLogin(exe string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, startupKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	command, _, err := key.GetStringValue(startupName)
	return err == nil && strings.EqualFold(command, startupCommand(exe))
}

func setStartup(exe string, enabled bool) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, startupKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if enabled {
		return key.SetStringValue(startupName, startupCommand(exe))
	}
	err = key.DeleteValue(startupName)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}
