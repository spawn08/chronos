//go:build chronos_no_postgres && !postgres

package agent

import (
	"fmt"

	"github.com/spawn08/chronos/storage"
)

// Keep the adapter (and its database/sql driver registration) out of binaries
// that do not offer Postgres. Never substitute a different storage backend.
func buildPostgresStorage(StorageConfig) (storage.Storage, error) {
	return nil, fmt.Errorf("postgres storage not compiled: rebuild without chronos_no_postgres or with -tags postgres")
}
