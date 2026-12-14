//go:build windows

package data1c

import "testing"

func TestParseIBasesV8IEdgeCases(t *testing.T) {
	sample := "\xEF\xBB\xBF" +
		"[Бухгалтерия]\r\n" +
		`Connect=File="D:\Базы 1С\Бух; тест";Usr="Admin";Pwd="secret";` + "\r\n" +
		"Folder=/Рабочие/\r\n" +
		"Version=8.3.27\r\n" +
		"App=Auto\r\n\r\n" +
		"[Бухгалтерия]\r\n" +
		`Connect=Srvr="srv:1541";Ref="acc_test";Pwd="topsecret"` + "\r\n" +
		"Folder=/Тестовые/\r\n" +
		"Version=8.3.27.2490\r\n\r\n" +
		"[Веб-база]\r\n" +
		`Connect=ws="https://example.org/accounting/";` + "\r\n" +
		"Version=8.3\r\n"

	entries := ParseIBasesV8I([]byte(sample))
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries (preserving duplicate names), got %d: %+v", len(entries), entries)
	}
	if entries[0].Kind != KindFile || entries[0].FileDir != `D:\Базы 1С\Бух; тест` {
		t.Fatalf("entry 0 mismatch: %+v", entries[0])
	}
	if entries[0].ConnectionString != `File="D:\Базы 1С\Бух; тест";` {
		t.Fatalf("entry 0 conn should strip credentials: %q", entries[0].ConnectionString)
	}
	if entries[1].Kind != KindServer || entries[1].ConnectionString != `Srvr="srv:1541";Ref="acc_test";` {
		t.Fatalf("entry 1 mismatch: %+v", entries[1])
	}
	if entries[2].Mode != ModeExternalURL || !entries[2].IsWeb || entries[2].ExternalURL != "https://example.org/accounting/hs/bsl-data" {
		t.Fatalf("entry 2 mismatch: %+v", entries[2])
	}
	if got := ExtractFileDirFromConn(entries[0].ConnectionString); got != `D:\Базы 1С\Бух; тест` {
		t.Fatalf("ExtractFileDirFromConn=%q", got)
	}
}

func TestVersionCompareAndMatch(t *testing.T) {
	if CompareVersions("8.3.27.2490", "8.3.9.1000") <= 0 {
		t.Fatalf("expected 8.3.27.2490 > 8.3.9.1000 numerically")
	}
	installed := []PlatformInstallation{
		{Version: "8.3.9.1000", BinDir: `C:\1cv8\8.3.9.1000\bin`, Compatible64: true},
		{Version: "8.3.27.1786", BinDir: `C:\1cv8\8.3.27.1786\bin`, Compatible64: true},
		{Version: "8.3.27.2490", BinDir: `C:\1cv8\8.3.27.2490\bin`, Compatible64: true},
		{Version: "8.5.1.1343", BinDir: `C:\1cv8\8.5.1.1343\bin`, Compatible64: true},
		{Version: "8.3.25.1000", BinDir: `C:\1cv8x86\8.3.25.1000\bin`, Compatible64: false},
	}

	p, _, ok := MatchPlatformVersion("8.3.27", installed)
	if !ok || p.Version != "8.3.27.2490" {
		t.Fatalf("branch match 8.3.27 failed: %+v ok=%v", p, ok)
	}
	p, _, ok = MatchPlatformVersion("8.3.27.1786", installed)
	if !ok || p.Version != "8.3.27.1786" {
		t.Fatalf("exact match failed: %+v ok=%v", p, ok)
	}
	p, _, ok = MatchPlatformVersion("8.3", installed)
	if !ok || p.Version != "8.3.27.2490" {
		t.Fatalf("major match 8.3 failed: %+v ok=%v", p, ok)
	}
	p, _, ok = MatchPlatformVersion("", installed)
	if !ok || p.Version != "8.5.1.1343" {
		t.Fatalf("empty match should return newest 64-bit: %+v ok=%v", p, ok)
	}
	if _, warn, ok := MatchPlatformVersion("8.3.25.1000", installed); ok || warn == "" {
		t.Fatalf("must not silently substitute missing/32-bit version")
	}
}
