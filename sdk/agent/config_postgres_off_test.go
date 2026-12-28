//go:build chronos_no_postgres && !postgres

package agent

import (
	"strings"
	"testing"
)

func TestPostgresDisabled(t *testing.T) {
	for _, backend := range []string{"postgres", "postgresql"} {
		store, err := buildStorage(StorageConfig{Backend: backend, DSN: "postgres://localhost/test"})
		if store != nil || err == nil || !strings.Contains(err.Error(), "chronos_no_postgres") {
			t.Fatalf("%s: expected an explicit disabled-backend error, got (%v, %v)", backend, store, err)
		}
	}
}
