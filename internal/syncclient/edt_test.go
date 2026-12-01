package syncclient

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeEDTScan(t *testing.T) {
	dir := t.TempDir()
	names := []string{".project", ".settings/org.eclipse.core.resources.prefs", "DT-INF/PROJECT.PMF", "src/Configuration/Configuration.mdo", "src/Catalogs/Test/Forms/Main/Form.form", "src/Catalogs/Test/Forms/Main/Module.bsl", "src/Subsystems/Test/CommandInterface.cmi"}
	names = append(names, "src/Reports/Test/Templates/Main/_files/Картинка")
	for _, name := range append(append([]string{}, names...), ".settings/private.xml", ".git/private.xml", "src/Reports/Test/unknown") {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files, _, err := scanFolder(context.Background(), root)
	if err != nil || len(files) != len(names) {
		t.Fatal(files, err)
	}
	for _, name := range names {
		if files[name].Hash == "" {
			t.Fatal(name)
		}
	}
}
