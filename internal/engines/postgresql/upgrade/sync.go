package upgrade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PublicationName and SubscriptionName are derived from a job's ID,
// which is itself already a safe PostgreSQL identifier fragment
// (letters, digits, and underscores only — see newID) so no additional
// quoting/sanitizing is needed to embed it in DDL text here.
func PublicationName(jobID string) string  { return "pgarchimigrator_upgrade_" + jobID }
func SubscriptionName(jobID string) string { return "pgarchimigrator_upgrade_" + jobID }

// CreatePublication issues CREATE PUBLICATION on the source instance,
// scoped to exactly refs — never FOR ALL TABLES, even when job.Schemas
// was empty (meaning Introspect discovered "every table") — see
// Introspect's own doc comment for how that discovery already happened;
// by the time this function runs, the scope is always a concrete,
// already-known table list, so the publication is built to match
// exactly what was actually introspected and created on the target,
// not "whatever exists on source right now," which could silently
// drift from what CreateTableOnTarget actually built if new tables
// appeared on source between introspection and this call.
func CreatePublication(ctx context.Context, sourcePool *pgxpool.Pool, jobID string, refs []TableRef) error {
	if len(refs) == 0 {
		return fmt.Errorf("cannot create a publication with no tables in scope")
	}
	var qualified []string
	for _, ref := range refs {
		qualified = append(qualified, quoteIdent(ref.SchemaName)+"."+quoteIdent(ref.TableName))
	}
	sql := fmt.Sprintf("CREATE PUBLICATION %s FOR TABLE %s", quoteIdent(PublicationName(jobID)), strings.Join(qualified, ", "))
	if _, err := sourcePool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("failed to create publication: %w", err)
	}
	return nil
}

// DropPublication removes the publication created by CreatePublication.
func DropPublication(ctx context.Context, sourcePool *pgxpool.Pool, jobID string) error {
	sql := fmt.Sprintf("DROP PUBLICATION IF EXISTS %s", quoteIdent(PublicationName(jobID)))
	if _, err := sourcePool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("failed to drop publication: %w", err)
	}
	return nil
}

// CreateSubscription issues CREATE SUBSCRIPTION on the target instance,
// pointing at the source via sourceConnString and subscribing to the
// publication CreatePublication already built. PostgreSQL's own
// subscription machinery takes it from here — an initial full copy of
// every in-scope table's existing rows (via per-table "tablesync"
// worker processes), then a live switch to streaming replication of
// ongoing changes, all without this package needing to hand-roll any
// of that itself. See SyncProgress for how this package observes that
// built-in progress rather than driving it.
//
// sourceConnString is a plain libpq connection string (not the "ref"
// used elsewhere in this package) since PostgreSQL's own CONNECTION
// clause requires the real DSN, already resolved via ConnectionProvider
// by this point — see flow.go for where that resolution happens.
func CreateSubscription(ctx context.Context, targetPool *pgxpool.Pool, jobID, sourceConnString string) error {
	sql := fmt.Sprintf(
		"CREATE SUBSCRIPTION %s CONNECTION %s PUBLICATION %s",
		quoteIdent(SubscriptionName(jobID)), quoteLiteral(sourceConnString), quoteIdent(PublicationName(jobID)),
	)
	if _, err := targetPool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("failed to create subscription: %w", err)
	}
	return nil
}

// DropSubscription removes the subscription created by CreateSubscription.
func DropSubscription(ctx context.Context, targetPool *pgxpool.Pool, jobID string) error {
	sql := fmt.Sprintf("DROP SUBSCRIPTION IF EXISTS %s", quoteIdent(SubscriptionName(jobID)))
	if _, err := targetPool.Exec(ctx, sql); err != nil {
		return fmt.Errorf("failed to drop subscription: %w", err)
	}
	return nil
}

// quoteLiteral quotes a string as a DDL string literal (as opposed to
// quoteIdent's identifier quoting) — this package's own copy of the
// exact same helper internal/engines/postgresql/shadowflow already has (see that
// package's own quoteLiteral for the original), needed here because
// CONNECTION expects a string literal, not an identifier.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// rawSubstate is one row of pg_subscription_rel, before translation
// into this package's own Phase vocabulary — shared by SyncProgress and
// AllTablesReady (via querySubstates) so the underlying catalog query
// exists in exactly one place; SyncProgress translates every row via
// mapSubstate, AllTablesReady checks the raw 'r' value directly (see
// its own doc comment for why that distinction matters there but
// nowhere else).
type rawSubstate struct {
	Ref      TableRef
	Substate string
}

// querySubstates is SyncProgress and AllTablesReady's shared query
// against pg_subscription_rel — PostgreSQL's own built-in record of
// per-table replication progress for a subscription.
func querySubstates(ctx context.Context, targetPool *pgxpool.Pool, jobID string) ([]rawSubstate, error) {
	rows, err := targetPool.Query(ctx, `
		SELECT n.nspname, c.relname, sr.srsubstate::text
		FROM pg_subscription_rel sr
		JOIN pg_class c ON c.oid = sr.srrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_subscription s ON s.oid = sr.srsubid
		WHERE s.subname = $1
	`, SubscriptionName(jobID))
	if err != nil {
		return nil, fmt.Errorf("failed to query subscription sync progress: %w", err)
	}
	defer rows.Close()

	var states []rawSubstate
	for rows.Next() {
		var schema, table, substate string
		if err := rows.Scan(&schema, &table, &substate); err != nil {
			return nil, fmt.Errorf("failed to scan subscription sync progress: %w", err)
		}
		states = append(states, rawSubstate{Ref: TableRef{SchemaName: schema, TableName: table}, Substate: substate})
	}
	return states, rows.Err()
}

// replicationFailureLimit is how many failed attempts of the target's own
// workers stop the migration. PostgreSQL repeats a failed attempt forever
// and writes the reason to the log of the target only.
const replicationFailureLimit = 5

// replicationErrors returns an error once the target keeps failing to copy
// or apply. Servers before 15 do not count failures.
func replicationErrors(ctx context.Context, target *pgxpool.Pool, jobID string) error {
	var failures int64
	err := target.QueryRow(ctx, `
		SELECT coalesce(sum(st.apply_error_count + st.sync_error_count), 0)::bigint
		FROM pg_stat_subscription_stats st WHERE st.subname = $1`, SubscriptionName(jobID)).Scan(&failures)
	if err != nil {
		return ctx.Err()
	}
	if failures >= replicationFailureLimit {
		return fmt.Errorf("the target failed %d times to copy or apply changes; the log of the target server says why. A change to a table's structure on the source during the migration is the usual cause", failures)
	}
	return nil
}

func pauseSubscription(ctx context.Context, target *pgxpool.Pool, jobID string) error {
	if _, err := target.Exec(ctx, "ALTER SUBSCRIPTION "+quoteIdent(SubscriptionName(jobID))+" DISABLE"); err != nil {
		return fmt.Errorf("failed to pause replication: %w", err)
	}
	for {
		var workers int
		if err := target.QueryRow(ctx, `SELECT count(*) FROM pg_stat_subscription WHERE subname = $1 AND pid IS NOT NULL`,
			SubscriptionName(jobID)).Scan(&workers); err != nil {
			return fmt.Errorf("failed to pause replication: %w", err)
		}
		if workers == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func resumeSubscription(ctx context.Context, target *pgxpool.Pool, jobID string) error {
	if _, err := target.Exec(ctx, "ALTER SUBSCRIPTION "+quoteIdent(SubscriptionName(jobID))+" ENABLE"); err != nil {
		return fmt.Errorf("failed to resume replication: %w", err)
	}
	return nil
}

// releaseReplication removes the subscription, its slot and the
// publication. It can be repeated, and works when the target can no longer
// reach the source.
func releaseReplication(ctx context.Context, c *connections, jobID string) error {
	name := SubscriptionName(jobID)
	if err := DropSubscription(ctx, c.target, jobID); err != nil {
		for _, sql := range []string{" DISABLE", " SET (slot_name = NONE)"} {
			if _, err := c.target.Exec(ctx, "ALTER SUBSCRIPTION "+quoteIdent(name)+sql); err != nil {
				return fmt.Errorf("failed to drop subscription: %w", err)
			}
		}
		if err := DropSubscription(ctx, c.target, jobID); err != nil {
			return err
		}
	}
	if _, err := c.source.Exec(ctx, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1`, name); err != nil {
		return fmt.Errorf("failed to drop the replication slot: %w", err)
	}
	return DropPublication(ctx, c.source, jobID)
}
