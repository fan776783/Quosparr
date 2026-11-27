package sqliteruntime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/plugins/sqlite"
)

func createTestWALDB(t *testing.T) (string, FileState) {
	t.Helper()
	if err := Load(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	ctx := context.Background()
	db, err := sqlite.Open(ctx, dbPath, sqlite.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA wal_autocheckpoint=0`,
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`INSERT INTO items (id, name) VALUES (1, 'base')`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`INSERT INTO items (id, name) VALUES (2, 'wal-one')`,
		`INSERT INTO items (id, name) VALUES (3, 'wal-two')`,
	} {
		if _, err := db.Execute(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	state, err := StateOf(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if state.WALSize <= 0 {
		t.Fatalf("expected uncheckpointed WAL data, got WALSize=%d", state.WALSize)
	}
	return dbPath, state
}

func readTestItems(ctx context.Context, db *sqlite.DB) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT name FROM items ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, row := range rows.Values {
		if name, ok := row[0].(string); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

func listDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

func stubPlainCopyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	return err
}

func TestWithCopyDefaultPath(t *testing.T) {
	dbPath, before := createTestWALDB(t)
	liveDir := filepath.Dir(dbPath)
	entriesBefore := listDirNames(t, liveDir)

	var got []string
	ctx := context.Background()
	state, err := WithCopy(ctx, dbPath, 0, func(db *sqlite.DB, copyPath string) error {
		if copyPath == dbPath {
			t.Fatalf("copyPath = %q, expected temp copy path", copyPath)
		}
		var err error
		got, err = readTestItems(ctx, db)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"base", "wal-one", "wal-two"}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	if !state.Same(before) {
		t.Fatalf("returned state %+v != before %+v", state, before)
	}
	after, err := StateOf(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Same(before) {
		t.Fatalf("live state changed: after %+v != before %+v", after, before)
	}

	entriesAfter := listDirNames(t, liveDir)
	if !slices.Equal(entriesAfter, entriesBefore) {
		t.Fatalf("live dir entries changed: got %v, want %v", entriesAfter, entriesBefore)
	}
	for _, name := range entriesAfter {
		if strings.HasPrefix(name, "copy.db") {
			t.Fatalf("unexpected copy artifact in live dir: %s", name)
		}
	}
}

func TestWithCopyCloneIgnoresMaxBytes(t *testing.T) {
	dbPath, _ := createTestWALDB(t)
	orig := cloneFn
	t.Cleanup(func() { cloneFn = orig })

	var cloned []string
	cloneFn = func(from, to string) error {
		cloned = append(cloned, from)
		return stubPlainCopyFile(from, to)
	}

	var got []string
	ctx := context.Background()
	if _, err := WithCopy(ctx, dbPath, 1, func(db *sqlite.DB, _ string) error {
		var err error
		got, err = readTestItems(ctx, db)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	want := []string{"base", "wal-one", "wal-two"}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	if !slices.Contains(cloned, dbPath) {
		t.Fatalf("expected cloneFn to be called for %q, got %v", dbPath, cloned)
	}
}

func TestWithCopyCloneFallbackRespectsMaxBytes(t *testing.T) {
	dbPath, state := createTestWALDB(t)
	orig := cloneFn
	t.Cleanup(func() { cloneFn = orig })

	cloneFn = func(from, to string) error {
		// Leave a partial target file to verify fallback cleanup before O_EXCL copy.
		_ = os.WriteFile(to, []byte("partial"), 0o600)
		return errors.ErrUnsupported
	}

	ctx := context.Background()
	_, err := WithCopy(ctx, dbPath, 1, func(_ *sqlite.DB, _ string) error {
		t.Fatal("read callback should not run when fallback exceeds maxBytes")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "is too large") {
		t.Fatalf("err = %v, want error containing %q", err, "is too large")
	}

	var got []string
	if _, err := WithCopy(ctx, dbPath, state.DBSize+state.WALSize, func(db *sqlite.DB, _ string) error {
		var err error
		got, err = readTestItems(ctx, db)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"base", "wal-one", "wal-two"}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}

	// Only WAL falls back: DB clone does not count toward maxBytes.
	cloneFn = func(from, to string) error {
		if from == dbPath {
			return stubPlainCopyFile(from, to)
		}
		return errors.ErrUnsupported
	}
	if _, err := WithCopy(ctx, dbPath, state.WALSize, func(db *sqlite.DB, _ string) error {
		var err error
		got, err = readTestItems(ctx, db)
		return err
	}); err != nil {
		t.Fatalf("expected WAL-only fallback to fit within WALSize=%d: %v", state.WALSize, err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
}

func TestCloneFileDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("APFS clonefile is darwin-only")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "source.bin")
	dst := filepath.Join(dir, "cloned.bin")
	want := bytes.Repeat([]byte("quosparr-apfs-clone-"), 2048)
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cloneFile(src, dst); err != nil {
		t.Fatalf("cloneFile: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("cloned content mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
}
