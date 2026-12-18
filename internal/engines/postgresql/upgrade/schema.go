package upgrade

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// schemaDump is the schema of the source in an archive, and the order in
// which its entries go to the target:
//
//	before: what the rows need. Types, functions, tables, sequences, views,
//	        then primary keys and unique constraints.
//	after:  what the rows do not need and what would slow their copy down or
//	        disturb it. Indexes, foreign keys, triggers, policies.
type schemaDump struct {
	tools pgTools
	// restoreArguments goes to every pg_restore call that writes.
	restoreArguments []string
	dir              string
	before, after    []string
	notes            []string
	// replicaTriggers fire even for replicated rows. They stay off until
	// the cutover, or they would repeat work the source already did.
	replicaTriggers []replicaTrigger
}

type replicaTrigger struct {
	table  TableRef
	name   string
	always bool
}

func (d *schemaDump) remove() { _ = os.RemoveAll(d.dir) }

func (d *schemaDump) archive() string { return filepath.Join(d.dir, "schema.dump") }

// dumpSchema reads the schema of the source. Nothing is written to either
// database.
func dumpSchema(ctx context.Context, tools pgTools, s scope, roles RolePolicy, c *connections) (*schemaDump, error) {
	dir, err := os.MkdirTemp("", "pgarchimigrator-schema-")
	if err != nil {
		return nil, fmt.Errorf("failed to create a temporary directory: %w", err)
	}
	d := &schemaDump{tools: tools, dir: dir}
	if err := d.fill(ctx, s, roles, c); err != nil {
		d.remove()
		return nil, err
	}
	return d, nil
}

func (d *schemaDump) fill(ctx context.Context, s scope, roles RolePolicy, c *connections) error {
	args := []string{"--schema-only", "--format=custom", "--file=" + d.archive(), "--no-publications", "--no-subscriptions"}
	if roles == RolesSkip {
		// An archive always names the owners; pg_restore has to leave them out.
		d.restoreArguments = []string{"--no-owner", "--no-acl"}
	}
	if _, err := d.tools.run(ctx, "pg_dump", c.sourceDSN, append(args, s.dumpArguments(d.tools.major)...)...); err != nil {
		return fmt.Errorf("failed to read the schema of the source: %w", err)
	}

	early, err := identityIndexes(ctx, c.source)
	if err != nil {
		return err
	}
	dropped, err := d.outOfScope(ctx, s, c.source)
	if err != nil {
		return err
	}
	if d.replicaTriggers, err = replicaTriggers(ctx, s, c.source); err != nil {
		return err
	}
	existingSchemas, err := queryStrings(ctx, c.target, `SELECT nspname::text FROM pg_namespace`)
	if err != nil {
		return err
	}

	pre, err := d.tools.run(ctx, "pg_restore", "", "--list", "--section=pre-data", d.archive())
	if err != nil {
		return fmt.Errorf("failed to read the schema archive: %w", err)
	}
	for _, e := range parseEntries(pre) {
		if e.class == namespaceClass && e.isSchemaIn(existingSchemas) {
			continue // every new database already has "public"
		}
		d.before = append(d.before, e.line)
	}
	post, err := d.tools.run(ctx, "pg_restore", "", "--list", "--section=post-data", d.archive())
	if err != nil {
		return fmt.Errorf("failed to read the schema archive: %w", err)
	}
	for _, e := range parseEntries(post) {
		switch {
		case dropped[e.object]:
		case strings.HasPrefix(e.text, "CONSTRAINT "), e.class == relationClass && early[e.object]:
			d.before = append(d.before, e.line)
		default:
			d.after = append(d.after, e.line)
		}
	}
	return nil
}

// The catalogs an archive entry can name: pg_namespace and pg_class.
const (
	namespaceClass = 2615
	relationClass  = 1259
)

type entry struct {
	class, object uint32 // the catalog and the object on the source
	text          string // "TABLE public orders app"
	line          string
}

var entryLine = regexp.MustCompile(`^\d+; (\d+) (\d+) (.+)$`)

func parseEntries(list string) []entry {
	var entries []entry
	for _, line := range strings.Split(list, "\n") {
		line = strings.TrimRight(line, "\r")
		match := entryLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		class, _ := strconv.ParseUint(match[1], 10, 32)
		object, _ := strconv.ParseUint(match[2], 10, 32)
		entries = append(entries, entry{class: uint32(class), object: uint32(object), text: match[3], line: line})
	}
	return entries
}

func (e entry) isSchemaIn(names []string) bool {
	for _, name := range names {
		if strings.HasPrefix(e.text, "SCHEMA - "+name+" ") {
			return true
		}
	}
	return false
}

func (d *schemaDump) restoreBefore(ctx context.Context, dsn string) error {
	// One transaction: a failure leaves the target as it was.
	return d.restore(ctx, dsn, "before", d.before, "--single-transaction")
}

func (d *schemaDump) restoreAfter(ctx context.Context, dsn string) error {
	return d.restore(ctx, dsn, "after", d.after)
}

func (d *schemaDump) restore(ctx context.Context, dsn, name string, entries []string, args ...string) error {
	if len(entries) == 0 {
		return nil
	}
	list := filepath.Join(d.dir, name+".list")
	if err := os.WriteFile(list, []byte(strings.Join(entries, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	_, err := d.tools.run(ctx, "pg_restore", dsn, append(append(args, d.restoreArguments...), "--exit-on-error", "--use-list="+list, d.archive())...)
	return err
}

// identityIndexes returns the indexes that identify a row for replication
// where that is not the primary key.
func identityIndexes(ctx context.Context, source *pgxpool.Pool) (map[uint32]bool, error) {
	rows, err := source.Query(ctx, `SELECT indexrelid FROM pg_index WHERE indisreplident`)
	if err != nil {
		return nil, fmt.Errorf("failed to list indexes: %w", err)
	}
	oids, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	if err != nil {
		return nil, fmt.Errorf("failed to list indexes: %w", err)
	}
	set := map[uint32]bool{}
	for _, oid := range oids {
		set[oid] = true
	}
	return set, nil
}

// outOfScope finds foreign keys and triggers that point outside a partial
// scope. They cannot exist on the target; the owner is told which.
func (d *schemaDump) outOfScope(ctx context.Context, s scope, source *pgxpool.Pool) (map[uint32]bool, error) {
	dropped := map[uint32]bool{}
	if s.whole {
		return dropped, nil
	}
	for _, find := range []struct {
		text, query string
		args        []any
	}{
		{"Foreign keys to tables that are not moved were left out: %s.", `
			SELECT k.oid, k.conrelid::regclass::text || '.' || k.conname FROM pg_constraint k
			WHERE k.contype = 'f' AND k.conrelid = ANY ($1::oid[]) AND NOT k.confrelid = ANY ($1::oid[])
			ORDER BY 2`, []any{s.oids()}},
		{"Triggers whose function is not moved were left out: %s.", `
			SELECT t.oid, t.tgrelid::regclass::text || '.' || t.tgname
			FROM pg_trigger t JOIN pg_proc p ON p.oid = t.tgfoid JOIN pg_namespace n ON n.oid = p.pronamespace
			WHERE NOT t.tgisinternal AND t.tgrelid = ANY ($1::oid[])
			  AND n.nspname <> 'pg_catalog' AND NOT n.nspname = ANY ($2::text[])
			ORDER BY 2`, []any{s.oids(), nonNil(s.schemas)}},
	} {
		rows, err := source.Query(ctx, find.query, find.args...)
		if err != nil {
			return nil, fmt.Errorf("failed to look for objects outside the scope: %w", err)
		}
		var oid uint32
		var name string
		var names []string
		if _, err := pgx.ForEachRow(rows, []any{&oid, &name}, func() error {
			dropped[oid] = true
			names = append(names, name)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("failed to look for objects outside the scope: %w", err)
		}
		if len(names) > 0 {
			d.notes = append(d.notes, fmt.Sprintf(find.text, listed(names)))
		}
	}
	return dropped, nil
}

func replicaTriggers(ctx context.Context, s scope, source *pgxpool.Pool) ([]replicaTrigger, error) {
	rows, err := source.Query(ctx, `
		SELECT n.nspname, c.relname, t.tgname, t.tgenabled = 'A'
		FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE NOT t.tgisinternal AND t.tgenabled IN ('A', 'R') AND c.oid = ANY ($1::oid[])
		ORDER BY 1, 2, 3`, s.oids())
	if err != nil {
		return nil, fmt.Errorf("failed to list triggers: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (replicaTrigger, error) {
		var t replicaTrigger
		err := row.Scan(&t.table.SchemaName, &t.table.TableName, &t.name, &t.always)
		return t, err
	})
}

// setReplicaTriggers turns the triggers off, or back to how the source has
// them. A trigger that was left out of the target is passed over.
func setReplicaTriggers(ctx context.Context, target *pgxpool.Pool, triggers []replicaTrigger, on bool) error {
	for _, t := range triggers {
		var exists bool
		if err := target.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = to_regclass($1) AND tgname = $2)`,
			t.table.quoted(), t.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		action := "DISABLE TRIGGER "
		if on && t.always {
			action = "ENABLE ALWAYS TRIGGER "
		} else if on {
			action = "ENABLE REPLICA TRIGGER "
		}
		if _, err := target.Exec(ctx, "ALTER TABLE "+t.table.quoted()+" "+action+quoteIdent(t.name)); err != nil {
			return fmt.Errorf("failed to set trigger %s on %s: %w", t.name, t.table, err)
		}
	}
	return nil
}

// copySequences gives every sequence of the target the value it has on the
// source. Logical replication does not: without this the first new row of
// the application meets an id that already exists.
func copySequences(ctx context.Context, sequences []TableRef, c *connections) error {
	for _, seq := range sequences {
		var last int64
		var called bool
		if err := c.source.QueryRow(ctx, "SELECT last_value, is_called FROM "+seq.quoted()).Scan(&last, &called); err != nil {
			return fmt.Errorf("failed to read sequence %s: %w", seq, err)
		}
		if _, err := c.target.Exec(ctx, `SELECT setval($1::text::regclass, $2, $3)`, seq.quoted(), last, called); err != nil {
			return fmt.Errorf("failed to set sequence %s: %w", seq, err)
		}
	}
	return nil
}

func refreshViews(ctx context.Context, views []TableRef, target *pgxpool.Pool) error {
	for _, view := range views {
		if _, err := target.Exec(ctx, "REFRESH MATERIALIZED VIEW "+view.quoted()); err != nil {
			return fmt.Errorf("failed to fill materialized view %s: %w", view, err)
		}
	}
	return nil
}
