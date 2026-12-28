//go:build !chronos_no_postgres || postgres

package agent

import (
	"context"
	"os"
	"testing"
)

func TestBuildStorage_PostgresqlWired(t *testing.T) {
	// Postgres is now wired via the pgx driver; the "postgresql" alias
	// builds a store from a valid DSN (lazy open, no live connection).
	st, err := buildStorage(StorageConfig{Backend: "postgresql", DSN: "postgres://localhost/x"})
	if err != nil {
		t.Fatalf("expected postgresql store to build, got %v", err)
	}
	if st == nil {
		t.Fatal("expected non-nil store")
		return
	}
	_ = st.Close()
}

func TestBuildStorage_PostgresConstructs(t *testing.T) {
	// Without a live server the pgx driver opens lazily, so construction with a
	// valid DSN and pool tuning must succeed and yield a real *Store.
	store, err := buildStorage(StorageConfig{
		Backend:            "postgres",
		DSN:                "postgres://user:pass@localhost:5432/chronos?sslmode=disable",
		MaxOpenConns:       10,
		MaxIdleConns:       2,
		ConnMaxLifetimeSec: 60,
	})
	if err != nil {
		t.Fatalf("buildStorage postgres: %v", err)
	}
	if store == nil {
		t.Fatal("expected non-nil postgres store")
		return
	}
	defer func() { _ = store.Close() }()

	// Missing DSN is a clear error.
	if _, derr := buildStorage(StorageConfig{Backend: "postgresql"}); derr == nil {
		t.Fatal("expected error for postgres without dsn")
	}

	// Optionally exercise a live server when one is provided.
	dsn := os.Getenv("CHRONOS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Log("CHRONOS_TEST_POSTGRES_DSN not set; skipping live postgres check")
		return
	}
	live, err := buildStorage(StorageConfig{Backend: "postgres", DSN: dsn})
	if err != nil {
		t.Fatalf("live buildStorage: %v", err)
	}
	defer func() { _ = live.Close() }()
	if err := live.Migrate(context.Background()); err != nil {
		t.Fatalf("live migrate: %v", err)
	}
}
