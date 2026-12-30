package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestOpenCreatesParentDirAndMigrationsIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data", "nested")
	path := filepath.Join(dir, "stasis.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("parent directory not created: err=%v", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.IsDir() {
		t.Fatalf("database file not created: err=%v", err)
	}

	countMigrations := func(db *sql.DB) int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
			t.Fatalf("count migrations: %v", err)
		}
		return n
	}
	if got := countMigrations(s.db); got != len(migrations) {
		t.Fatalf("applied migrations = %d, want %d", got, len(migrations))
	}
	var version int
	if err := s.db.QueryRow(`SELECT version FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != 1 {
		t.Fatalf("migration version = %d, want 1", version)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	defer s.Close()
	if got := countMigrations(s.db); got != len(migrations) {
		t.Fatalf("migrations after reopen = %d, want %d", got, len(migrations))
	}
}

func TestEnsureDefaultInstance(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stasis.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	id1, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance (1): %v", err)
	}
	id2, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance (2): %v", err)
	}
	if id1 != id2 {
		t.Fatalf("different ids: %q vs %q", id1, id2)
	}
	if !uuidV4Re.MatchString(id1) || len(id1) != 36 {
		t.Fatalf("id is not a valid UUID v4: %q", id1)
	}

	gotID, err := s.DefaultInstanceID(ctx)
	if err != nil {
		t.Fatalf("DefaultInstanceID: %v", err)
	}
	if gotID != id1 {
		t.Fatalf("DefaultInstanceID = %q, want %q", gotID, id1)
	}

	var (
		name, state, createdAt, updatedAt string
		isDefault                         int
		containerID                       sql.NullString
	)
	err = s.db.QueryRow(`SELECT name, state, is_default, container_id, created_at, updated_at FROM instances WHERE id = ?`, id1).
		Scan(&name, &state, &isDefault, &containerID, &createdAt, &updatedAt)
	if err != nil {
		t.Fatalf("read instance: %v", err)
	}
	if name != "Default" || state != "stopped" || isDefault != 1 {
		t.Fatalf("unexpected row: name=%q state=%q is_default=%d", name, state, isDefault)
	}
	if containerID.Valid {
		t.Fatalf("container_id should be NULL, is %q", containerID.String)
	}
	if _, err := time.Parse(time.RFC3339Nano, createdAt); err != nil {
		t.Fatalf("invalid created_at %q: %v", createdAt, err)
	}
	if _, err := time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		t.Fatalf("invalid updated_at %q: %v", updatedAt, err)
	}

	var defaults, total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE is_default = 1`).Scan(&defaults); err != nil {
		t.Fatalf("count defaults: %v", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM instances`).Scan(&total); err != nil {
		t.Fatalf("count instances: %v", err)
	}
	if defaults != 1 || total != 1 {
		t.Fatalf("instances: defaults=%d total=%d, want 1/1", defaults, total)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	defer s.Close()

	reopenID, err := s.DefaultInstanceID(ctx)
	if err != nil {
		t.Fatalf("DefaultInstanceID after reopen: %v", err)
	}
	if reopenID != id1 {
		t.Fatalf("id after reopen = %q, want %q", reopenID, id1)
	}
	again, err := s.EnsureDefaultInstance(ctx)
	if err != nil {
		t.Fatalf("EnsureDefaultInstance after reopen: %v", err)
	}
	if again != id1 {
		t.Fatalf("EnsureDefaultInstance after reopen = %q, want %q", again, id1)
	}

	// Verification with an independent connection.
	ext, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("external sql.Open: %v", err)
	}
	defer ext.Close()
	if err := ext.QueryRow(`SELECT COUNT(*) FROM instances WHERE is_default = 1`).Scan(&defaults); err != nil {
		t.Fatalf("external query: %v", err)
	}
	if defaults != 1 {
		t.Fatalf("default instances seen from external connection = %d, want 1", defaults)
	}
}

func TestEnsureDefaultInstanceConcurrent(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = s.EnsureDefaultInstance(ctx)
		}(i)
	}
	wg.Wait()

	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("divergent id in goroutine %d: %q vs %q", i, ids[i], ids[0])
		}
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM instances WHERE is_default = 1`).Scan(&count); err != nil {
		t.Fatalf("count defaults: %v", err)
	}
	if count != 1 {
		t.Fatalf("default instances = %d, want 1", count)
	}
}

func TestDefaultInstanceIDNoRows(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "stasis.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	_, err = s.DefaultInstanceID(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("DefaultInstanceID without rows: err=%v, want sql.ErrNoRows", err)
	}
}

func TestOpenErrors(t *testing.T) {
	t.Run("path is directory", func(t *testing.T) {
		if s, err := Open(t.TempDir()); err == nil {
			s.Close()
			t.Fatal("Open on a directory should fail")
		}
	})

	t.Run("parent is file", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
			t.Fatalf("prepare file: %v", err)
		}
		if s, err := Open(filepath.Join(parent, "stasis.db")); err == nil {
			s.Close()
			t.Fatal("Open under a file parent should fail")
		}
	})

	t.Run("corrupt file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "corrupt.db")
		if err := os.WriteFile(path, []byte("this is not a sqlite database"), 0o600); err != nil {
			t.Fatalf("prepare file: %v", err)
		}
		if s, err := Open(path); err == nil {
			s.Close()
			t.Fatal("Open on a corrupt file should fail")
		}
	})
}
