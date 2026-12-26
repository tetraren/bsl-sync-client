package syncclient

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindRedactionMarkerLeaks(t *testing.T) {
	dir := t.TempDir()
	clean := filepath.Join(dir, "Clean.bsl")
	leaked := filepath.Join(dir, "Leaked.bsl")
	binFile := filepath.Join(dir, "Template.bin")
	_ = os.WriteFile(clean, []byte("Процедура Тест()\n\tА = 1;\nКонецПроцедуры\n"), 0600)
	_ = os.WriteFile(leaked, []byte("Процедура Тест()\n\tПароль = \"BSL_HUB_REDACTED_password_DO_NOT_WRITE\";\nКонецПроцедуры\n"), 0600)
	_ = os.WriteFile(binFile, []byte("BSL_HUB_REDACTED_password_DO_NOT_WRITE"), 0600)

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	leaks := FindRedactionMarkerLeaks(root, []string{"Clean.bsl", "Leaked.bsl", "Template.bin"}, 10)
	if len(leaks) != 1 || leaks[0].Path != "Leaked.bsl" || leaks[0].Line != 2 {
		t.Fatalf("unexpected leaks: %+v", leaks)
	}
}
