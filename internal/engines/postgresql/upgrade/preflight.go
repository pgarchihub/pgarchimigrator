package upgrade

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// findings is what the preflight learned. A blocker stops the job while
// nothing has been changed on either side; a note is something the owner
// has to know but that does not stop the move.
type findings struct {
	blockers []string
	notes    []string
}

func (f *findings) block(format string, args ...any) {
	f.blockers = append(f.blockers, fmt.Sprintf(format, args...))
}

func (f *findings) note(format string, args ...any) {
	f.notes = append(f.notes, fmt.Sprintf(format, args...))
}

func (f *findings) err() error {
	if len(f.blockers) == 0 {
		return nil
	}
	return errors.New("the migration was not started, nothing was changed: " + strings.Join(f.blockers, "; "))
}

type instance struct {
	major             int
	version           string
	system            string
	walLevel          string
	recovery          bool
	freeSlots         int
	freeSenders       int
	subscriberWorkers int
	encoding, collate string
	user, database    string
}

func readInstance(ctx context.Context, pool *pgxpool.Pool) (instance, error) {
	var i instance
	err := pool.QueryRow(ctx, `
		SELECT current_setting('server_version_num')::int / 10000,
		       current_setting('server_version'),
		       (SELECT system_identifier::text FROM pg_control_system()),
		       current_setting('wal_level'),
		       pg_is_in_recovery(),
		       current_setting('max_replication_slots')::int - (SELECT count(*)::int FROM pg_replication_slots),
		       current_setting('max_wal_senders')::int - (SELECT count(*)::int FROM pg_stat_replication),
		       current_setting('max_logical_replication_workers')::int,
		       pg_encoding_to_char(encoding), datcollate, current_user, datname
		FROM pg_database WHERE datname = current_database()`).Scan(
		&i.major, &i.version, &i.system, &i.walLevel, &i.recovery, &i.freeSlots, &i.freeSenders,
		&i.subscriberWorkers, &i.encoding, &i.collate, &i.user, &i.database)
	return i, err
}

// preflight looks for everything that would stop the move halfway, lose
// something without a word, or break the application on the source.
func preflight(ctx context.Context, job *Job, s scope, c *connections, from, to instance) (findings, error) {
	var f findings

	if from.system == to.system {
		f.block("the source and the target are the same PostgreSQL server")
	}
	if to.major < from.major {
		f.block("the target runs PostgreSQL %d, older than the source (%d)", to.major, from.major)
	}
	if from.recovery {
		f.block("the source is a standby; connect to the primary")
	}
	if to.recovery {
		f.block("the target is a standby; connect to the primary")
	}
	if from.walLevel != "logical" {
		f.block("wal_level on the source is %q; set it to logical and restart the source", from.walLevel)
	}
	if from.freeSlots < 1 {
		f.block("the source has no free replication slot; raise max_replication_slots")
	}
	if from.freeSenders < 1 {
		f.block("the source has no free replication connection; raise max_wal_senders")
	}
	if to.subscriberWorkers < 2 {
		f.block("max_logical_replication_workers on the target is %d; at least 2 are needed", to.subscriberWorkers)
	}
	if from.encoding != to.encoding {
		f.note("The databases use different encodings (%s and %s).", from.encoding, to.encoding)
	}
	if from.collate != to.collate {
		f.note("The databases sort text by different rules (%s and %s); lists may come in another order.", from.collate, to.collate)
	}

	var unlogged, noIdentity []string
	for _, t := range s.tables {
		if t.unlogged {
			unlogged = append(unlogged, t.String())
		}
		if t.noIdentity && !t.partitioned {
			noIdentity = append(noIdentity, t.String())
		}
	}
	if len(unlogged) > 0 {
		f.block("unlogged tables cannot be replicated: %s. Run ALTER TABLE ... SET LOGGED on the source first", listed(unlogged))
	}
	if len(noIdentity) > 0 {
		f.block("these tables have no primary key: %s. PostgreSQL would refuse every UPDATE and DELETE on them while they are replicated, so your application would fail. Add a primary key, or run ALTER TABLE ... REPLICA IDENTITY FULL on the source first", listed(noIdentity))
	}

	if err := checkTarget(ctx, &f, s, c, to); err != nil {
		return f, err
	}
	if err := checkLeftBehind(ctx, &f, s, c.source); err != nil {
		return f, err
	}

	switch job.Roles {
	case RolesSkip:
		f.note("Owners and permissions were not moved; everything on the target belongs to %s.", to.user)
	case RolesCreate, RolesRequire, "":
		missing, err := missingRoles(ctx, s, c)
		if err != nil {
			return f, err
		}
		if len(missing) > 0 && job.Roles != RolesCreate {
			f.block("these roles own or may use objects in the source but do not exist on the target: %s. Create them there, or start again with roles set to %q (copies them, passwords included) or %q (gives everything to %s)",
				listed(missing), RolesCreate, RolesSkip, to.user)
		}
	default:
		f.block("roles must be %q, %q or %q", RolesRequire, RolesCreate, RolesSkip)
	}
	return f, nil
}

func checkTarget(ctx context.Context, f *findings, s scope, c *connections, to instance) error {
	names := make([]string, len(s.tables))
	for i, t := range s.tables {
		names[i] = t.quoted()
	}
	existing, err := queryStrings(ctx, c.target, `SELECT t FROM unnest($1::text[]) t WHERE to_regclass(t) IS NOT NULL ORDER BY 1`, names)
	if err != nil {
		return fmt.Errorf("failed to look at the target: %w", err)
	}
	if len(existing) > 0 {
		f.block("%s already exists on the target database %q. An earlier attempt may have created it. Use an empty database, for example by dropping and creating %q again", listed(existing), to.database, to.database)
	}

	extensions, err := queryStrings(ctx, c.source, `SELECT extname::text FROM pg_extension ORDER BY 1`)
	if err != nil {
		return fmt.Errorf("failed to list extensions: %w", err)
	}
	if !s.whole && len(s.schemas) == 0 {
		return nil // a list of tables brings no extensions
	}
	missing, err := queryStrings(ctx, c.target, `
		SELECT e FROM unnest($1::text[]) e WHERE e NOT IN (SELECT name FROM pg_available_extensions) ORDER BY 1`, extensions)
	if err != nil {
		return fmt.Errorf("failed to list extensions: %w", err)
	}
	if len(missing) > 0 {
		f.block("the target server does not have these extensions installed: %s", listed(missing))
	}
	return nil
}

// checkLeftBehind reports what neither pg_dump nor logical replication
// carries over.
func checkLeftBehind(ctx context.Context, f *findings, s scope, source *pgxpool.Pool) error {
	var largeObjects int64
	if err := source.QueryRow(ctx, `SELECT count(*) FROM pg_largeobject_metadata`).Scan(&largeObjects); err != nil {
		return fmt.Errorf("failed to count large objects: %w", err)
	}
	if largeObjects > 0 {
		if s.whole {
			f.block("the source holds %d large objects (lo_*), which logical replication cannot move. Choose schemas or tables explicitly to move everything else", largeObjects)
		} else {
			f.note("%d large objects (lo_*) of the source are not moved.", largeObjects)
		}
	}
	for _, check := range []struct{ query, text string }{
		{`SELECT pubname::text FROM pg_publication ORDER BY 1`, "Publications are not moved: %s."},
		{`SELECT subname::text FROM pg_subscription WHERE subdbid = (SELECT oid FROM pg_database WHERE datname = current_database()) ORDER BY 1`, "Subscriptions are not moved: %s."},
		{`SELECT c.oid::regclass::text FROM pg_extension e, unnest(e.extconfig) WITH ORDINALITY x(oid, i) JOIN pg_class c ON c.oid = x.oid WHERE c.relkind = 'r' ORDER BY 1`,
			"Rows you added to tables that belong to an extension are not moved: %s."},
	} {
		found, err := queryStrings(ctx, source, check.query)
		if err != nil && strings.Contains(check.query, "pg_subscription") {
			continue // readable by superusers only
		}
		if err != nil {
			return fmt.Errorf("failed to look for objects that stay behind: %w", err)
		}
		if len(found) > 0 {
			f.note(check.text, listed(found))
		}
	}
	return nil
}

func queryStrings(ctx context.Context, pool *pgxpool.Pool, query string, args ...any) ([]string, error) {
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// missingRoles returns the roles the moved objects need that the target
// lacks, including the roles that reach those objects by membership: an
// application often signs in as a member of the owner.
func missingRoles(ctx context.Context, s scope, c *connections) ([]string, error) {
	needed, err := queryStrings(ctx, c.source, `
		WITH RECURSIVE direct AS (
			SELECT d.refobjid AS oid FROM pg_shdepend d
			WHERE d.refclassid = 'pg_authid'::regclass
			  AND d.dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ($1 OR (d.classid = 'pg_class'::regclass AND d.objid = ANY ($2::oid[])))
			UNION
			SELECT relowner FROM pg_class WHERE oid = ANY ($2::oid[])
		), reach(oid) AS (
			SELECT oid FROM direct
			UNION
			SELECT CASE WHEN m.roleid = reach.oid THEN m.member ELSE m.roleid END
			FROM reach JOIN pg_auth_members m ON m.roleid = reach.oid OR m.member = reach.oid
			WHERE reach.oid >= 16384
		)
		SELECT r.rolname::text FROM reach JOIN pg_roles r USING (oid)
		WHERE r.rolname !~ '^pg_' ORDER BY 1`, s.whole || len(s.schemas) > 0, s.oids())
	if err != nil {
		return nil, fmt.Errorf("failed to list roles: %w", err)
	}
	existing, err := queryStrings(ctx, c.target, `SELECT rolname::text FROM pg_roles`)
	if err != nil {
		return nil, fmt.Errorf("failed to list roles: %w", err)
	}
	return slices.DeleteFunc(needed, func(name string) bool { return slices.Contains(existing, name) }), nil
}
