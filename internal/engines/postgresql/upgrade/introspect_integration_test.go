//go:build integration

// Run with:
//
//	docker compose -f deploy/docker-compose.dev.yml up -d
//	go test ./internal/engines/postgresql/upgrade/... -tags=integration -v -run TestIntrospect -timeout 60s
package upgrade_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgarchihub/pgarchimigrator/internal/engines/postgresql/upgrade"
)

// sourceTestDSN/targetTestDSN point at deploy/docker-compose.dev.yml's
// own pg-logical (source) and pg-upgrade-target (target) services —
// see that file's own comments for why internal/engines/postgresql/upgrade needs a
// genuinely SEPARATE second instance, unlike every other integration
// test in this repo (internal/engines/postgresql/shadowflow's own), which syncs within one
// instance.
const (
	sourceTestDSN = "postgresql://pgarchimigrator:pgarchimigrator_dev_only@127.0.0.1:55432/pgarchimigrator_test?sslmode=disable"
	targetTestDSN = "postgresql://pgarchimigrator:pgarchimigrator_dev_only@127.0.0.1:55434/pgarchimigrator_test?sslmode=disable"
	// sourceReplicationTestDSN is sourceTestDSN's own network-topology
	// counterpart for CREATE SUBSCRIPTION specifically — see
	// upgrade.Job.SourceReplicationRef's own doc comment for the real,
	// user-reported bug this distinction exists to fix: CREATE
	// SUBSCRIPTION is executed by pg-upgrade-target's OWN PostgreSQL
	// server, not by this test process, so it needs "pg-logical" (the
	// Docker Compose network's own service hostname, reachable from
	// WITHIN pg-upgrade-target's container) rather than "localhost"
	// (which, from inside that container, refers to the container
	// itself — sourceTestDSN's host-mapped port is only reachable from
	// THIS test process, never from another container). Every test in
	// this file that calls CreateSubscription (directly, or indirectly
	// via Flow.Run) must set Job.SourceReplicationRef to this constant,
	// not leave it empty (which would silently fall back to
	// sourceTestDSN and fail exactly the way the real bug report did).
	sourceReplicationTestDSN = "postgresql://pgarchimigrator:pgarchimigrator_dev_only@pg-logical:5432/pgarchimigrator_test?sslmode=disable"
)

func connectTestPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("could not connect to %s (is docker compose up?): %v", dsn, err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestIntrospect_DiscoversTablesAcrossSchemas(t *testing.T) {
	sourcePool := connectTestPool(t, sourceTestDSN)
	ctx := context.Background()

	_, _ = sourcePool.Exec(ctx, `DROP SCHEMA IF EXISTS upgrade_introspect_test CASCADE`)
	if _, err := sourcePool.Exec(ctx, `CREATE SCHEMA upgrade_introspect_test`); err != nil {
		t.Fatalf("could not create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = sourcePool.Exec(context.Background(), `DROP SCHEMA IF EXISTS upgrade_introspect_test CASCADE`)
	})

	if _, err := sourcePool.Exec(ctx, `CREATE TABLE upgrade_introspect_test.orders (id BIGINT PRIMARY KEY)`); err != nil {
		t.Fatalf("could not create test table: %v", err)
	}
	if _, err := sourcePool.Exec(ctx, `CREATE TABLE upgrade_introspect_test.customers (id BIGINT PRIMARY KEY)`); err != nil {
		t.Fatalf("could not create test table: %v", err)
	}

	job := &upgrade.Job{Schemas: []string{"upgrade_introspect_test"}}
	refs, err := upgrade.Introspect(ctx, sourcePool, job)
	if err != nil {
		t.Fatalf("Introspect failed: %v", err)
	}

	found := make(map[string]bool)
	for _, r := range refs {
		found[r.String()] = true
	}
	if !found["upgrade_introspect_test.orders"] {
		t.Error("expected orders to be discovered")
	}
	if !found["upgrade_introspect_test.customers"] {
		t.Error("expected customers to be discovered")
	}
}
