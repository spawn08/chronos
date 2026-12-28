//go:build !chronos_no_postgres || postgres

package agent

import (
	"fmt"
	"time"

	"github.com/spawn08/chronos/storage"
	"github.com/spawn08/chronos/storage/adapters/postgres"
)

// The pgx driver opens lazily; BuildAgent invokes Migrate.
func buildPostgresStorage(cfg StorageConfig) (storage.Storage, error) {
	store, err := postgres.New(cfg.DSN, postgresPoolOptions(cfg)...)
	if err != nil {
		return nil, fmt.Errorf("postgres storage: %w", err)
	}
	return store, nil
}

// postgresPoolOptions translates StorageConfig pool tuning into postgres
// adapter options, omitting any left at their zero (adapter-default) value.
func postgresPoolOptions(cfg StorageConfig) []postgres.Option {
	var opts []postgres.Option
	if cfg.MaxOpenConns > 0 {
		opts = append(opts, postgres.WithMaxOpenConns(cfg.MaxOpenConns))
	}
	if cfg.MaxIdleConns > 0 {
		opts = append(opts, postgres.WithMaxIdleConns(cfg.MaxIdleConns))
	}
	if cfg.ConnMaxLifetimeSec > 0 {
		opts = append(opts, postgres.WithConnMaxLifetime(time.Duration(cfg.ConnMaxLifetimeSec)*time.Second))
	}
	return opts
}
