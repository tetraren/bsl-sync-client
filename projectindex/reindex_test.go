package projectindex

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReindexReadsAllFilesAndPreservesRemoteState(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	name := filepath.Join(root, "arbitrary.db")
	db, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("INSERT INTO acknowledged VALUES ('binding','module.bsl',5,123,'remote')"); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{"module.bsl": "first", "CommonPictures/img.png": "image", ".deleted/first/img.png": "removed", "Поставка.cf": "supplier"} {
		target := filepath.Join(root, path)
		if err = os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(target, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := Reindex(ctx, db, root, name)
	if err != nil || stats.Files != 3 || stats.Updated != 3 || stats.Bytes != 18 {
		t.Fatalf("first: %+v %v", stats, err)
	}
	stats, err = Reindex(ctx, db, root, name)
	if err != nil || stats.Updated != 0 || stats.Bytes != 18 {
		t.Fatalf("repeat: %+v %v", stats, err)
	}
	path := filepath.Join(root, "module.bsl")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, time.Now(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(root, "CommonPictures/img.png")); err != nil {
		t.Fatal(err)
	}
	stats, err = Reindex(ctx, db, root, name)
	if err != nil || stats.Updated != 1 || stats.Removed != 1 {
		t.Fatalf("modified: %+v %v", stats, err)
	}
	var local, remote string
	if err = db.QueryRow("SELECT sha256 FROM fs_observations WHERE path='module.bsl'").Scan(&local); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT hash FROM acknowledged").Scan(&remote); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("other"))
	if local != hex.EncodeToString(sum[:]) || remote != "remote" {
		t.Fatalf("hash mismatch: %s %s", local, remote)
	}
}

func TestInterruptedPublicationKeepsPreviousRows(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	name := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = os.WriteFile(filepath.Join(root, "old.xml"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Reindex(ctx, db, root, name); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(root, "old.xml")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "new.xml"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TRIGGER simulate_failure BEFORE INSERT ON fs_observations BEGIN SELECT RAISE(ABORT,'test failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ReindexWithWorkers(ctx, db, root, name, 4); err == nil {
		t.Fatal("expected publication failure")
	}
	var complete int
	var retained string
	if err = db.QueryRow("SELECT complete,path FROM local_project JOIN fs_observations USING(root_id)").Scan(&complete, &retained); err != nil || complete != 0 || retained != "old.xml" {
		t.Fatal(complete, retained, err)
	}
	if _, err = db.Exec("DROP TRIGGER simulate_failure"); err != nil {
		t.Fatal(err)
	}
	stats, err := Reindex(ctx, db, root, name)
	if err != nil || stats.Updated != 1 || stats.Removed != 1 {
		t.Fatal(stats, err)
	}
}

func TestReindexReadersPublishSameIndex(t *testing.T) {
	ctx := t.Context()
	folder := t.TempDir()
	indexes := t.TempDir()
	for i := range 300 {
		path := filepath.Join(folder, fmt.Sprintf("group-%d", i%11), fmt.Sprintf("file-%03d.xml", i))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, fmt.Appendf(nil, "sample %03d\n", i), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	id, err := FolderID(root)
	if err != nil {
		t.Fatal(err)
	}
	var serial map[string]File
	for _, workers := range []int{1, 2, 4} {
		dbPath := filepath.Join(indexes, fmt.Sprintf("index-%d.db", workers))
		db, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		stats, err := ReindexWithWorkers(ctx, db, folder, dbPath, workers)
		if err != nil || stats.Files != 300 || stats.Bytes != 3300 || stats.Updated != 300 || stats.Workers != workers {
			t.Fatalf("%d readers: %+v, %v", workers, stats, err)
		}
		index, err := Snapshot(ctx, db, id, func(string) bool { return true })
		if err != nil || len(index) != 300 {
			t.Fatalf("%d readers: snapshot with %d files, %v", workers, len(index), err)
		}
		if workers == 1 {
			serial = index
		} else if !maps.Equal(serial, index) {
			t.Fatalf("%d readers: observations differ from the serial scan", workers)
		}
	}
}

func TestConfirmScanRootRejectsReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "project")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := FolderID(root)
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := confirmScanRoot(path, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(dir, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := confirmScanRoot(path, id); !errors.Is(err, errProjectChanged) {
		t.Fatalf("replacement was not detected: %v", err)
	}
}

func TestMigrationPreservesPendingAndRejectsFutureVersion(t *testing.T) {
	name := filepath.Join(t.TempDir(), "sync.db")
	db, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DROP TABLE unpack_files; DROP TABLE unpack_project; DROP TABLE fs_observations; DROP TABLE local_project; PRAGMA user_version=0;
        INSERT INTO binding VALUES ('id','owner','root',7,'packet','[]');
        INSERT INTO acknowledged VALUES ('id','x.xml',10,99,'sha')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(name)
	if err != nil {
		t.Fatal(err)
	}
	var packet, hash string
	if err = db.QueryRow("SELECT pending_id,hash FROM binding JOIN acknowledged ON binding.id=acknowledged.binding").Scan(&packet, &hash); err != nil || packet != "packet" || hash != "sha" {
		t.Fatal(packet, hash, err)
	}
	_, err = db.Exec("PRAGMA user_version=99")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if unknown, err := Open(name); err == nil {
		unknown.Close()
		t.Fatal("accepted future schema")
	}
	raw, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version int
	if err = raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 99 {
		t.Fatal(version, err)
	}
}

func TestMigrateV3ToV4PreservesUnpackProject(t *testing.T) {
	name := filepath.Join(t.TempDir(), "v3.db")
	db, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DROP TABLE unpack_files; DROP TABLE unpack_project;
		CREATE TABLE unpack_project(root_id TEXT PRIMARY KEY, identity TEXT NOT NULL, pending TEXT NOT NULL DEFAULT '');
		CREATE TABLE unpack_files(root_id TEXT NOT NULL REFERENCES unpack_project(root_id), path TEXT NOT NULL, sha256 TEXT NOT NULL, PRIMARY KEY(root_id,path)) WITHOUT ROWID;
		INSERT INTO unpack_project VALUES('r1','cf:abc','');
		PRAGMA user_version=3`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db, err = Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var identity, summary string
	var partial int
	if err = db.QueryRow("SELECT identity,partial_errors,partial_summary FROM unpack_project WHERE root_id='r1'").Scan(&identity, &partial, &summary); err != nil {
		t.Fatal(err)
	}
	if identity != "cf:abc" || partial != 0 || summary != "" {
		t.Fatalf("got (%q, %d, %q), want (cf:abc, 0, '')", identity, partial, summary)
	}
}
