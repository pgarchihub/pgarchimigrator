package upgrade

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// table is one in-scope table as the source catalog describes it.
type table struct {
	TableRef
	oid         uint32
	partitioned bool // holds no rows itself; its partitions are listed separately
	unlogged    bool
	noIdentity  bool // UPDATE and DELETE fail while such a table is published
}

// scope is what one job moves.
type scope struct {
	whole   bool
	schemas []string
	tables  []table
}

// Conditions on pg_namespace n: only schemas a user made.
const userSchema = `n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'`

func notFromExtension(class, oid string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = '%s'::regclass AND e.objid = %s AND e.deptype = 'e')`, class, oid)
}

func readScope(ctx context.Context, source *pgxpool.Pool, job *Job) (scope, error) {
	s := scope{whole: len(job.Schemas) == 0 && len(job.Tables) == 0, schemas: job.Schemas}

	filter, args := "", []any{}
	switch {
	case len(job.Tables) > 0:
		s.schemas = nil
		names := make([]string, len(job.Tables))
		for i, ref := range job.Tables {
			names[i] = ref.quoted()
		}
		// A chosen partitioned table brings its partitions.
		filter = `AND (c.oid IN (SELECT to_regclass(t) FROM unnest($1::text[]) t)
			OR c.oid IN (SELECT p.relid FROM unnest($1::text[]) t, pg_partition_tree(to_regclass(t)) p))`
		args = append(args, names)
	case len(job.Schemas) > 0:
		filter = `AND n.nspname = ANY ($1::text[])`
		args = append(args, job.Schemas)
	}

	rows, err := source.Query(ctx, `
		SELECT n.nspname, c.relname, c.oid, c.relkind = 'p', c.relpersistence = 'u',
		       c.relreplident = 'n' OR (c.relreplident = 'd' AND NOT EXISTS (
		           SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary))
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') AND c.relpersistence <> 't'
		  AND `+userSchema+` AND `+notFromExtension("pg_class", "c.oid")+` `+filter+`
		ORDER BY 1, 2`, args...)
	if err != nil {
		return s, fmt.Errorf("failed to list the tables of the source: %w", err)
	}
	s.tables, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (table, error) {
		var t table
		err := row.Scan(&t.SchemaName, &t.TableName, &t.oid, &t.partitioned, &t.unlogged, &t.noIdentity)
		return t, err
	})
	if err != nil {
		return s, fmt.Errorf("failed to list the tables of the source: %w", err)
	}

	for _, wanted := range job.Tables {
		if !slices.ContainsFunc(s.tables, func(t table) bool { return t.TableRef == wanted }) {
			return s, fmt.Errorf("%s does not exist on the source, or is not a table that can be moved", wanted)
		}
	}
	return s, nil
}

// withRows returns the tables that hold rows. Only these are published,
// synced and compared; a partitioned parent has no rows of its own.
func (s scope) withRows() []TableRef {
	refs := []TableRef{}
	for _, t := range s.tables {
		if !t.partitioned {
			refs = append(refs, t.TableRef)
		}
	}
	return refs
}

func (s scope) oids() []uint32 {
	oids := make([]uint32, len(s.tables))
	for i, t := range s.tables {
		oids[i] = t.oid
	}
	return oids
}

// dumpArguments limits pg_dump to the scope.
func (s scope) dumpArguments(toolMajor int) []string {
	if s.whole {
		return nil
	}
	var args []string
	if len(s.schemas) > 0 {
		for _, name := range s.schemas {
			args = append(args, "--schema="+quoteIdent(name))
		}
		if toolMajor >= 14 {
			args = append(args, "--extension=*") // otherwise left out, and columns may use their types
		}
		return args
	}
	for _, t := range s.tables {
		args = append(args, "--table="+t.quoted())
	}
	return args
}

// relations lists sequences ("S") or materialized views ("m") in scope.
// Materialized views come in the order they depend on each other.
func (s scope) relations(ctx context.Context, source *pgxpool.Pool, kind string) ([]TableRef, error) {
	if len(s.schemas) == 0 && !s.whole && kind == "m" {
		return nil, nil // a list of tables has no views
	}
	rows, err := source.Query(ctx, `
		WITH RECURSIVE reads AS (
			SELECT DISTINCT r.ev_class AS reader, d.refobjid AS read
			FROM pg_rewrite r JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.objid = r.oid
			WHERE d.refclassid = 'pg_class'::regclass AND d.refobjid <> r.ev_class
		), depth(oid, level) AS (
			SELECT oid, 0 FROM pg_class WHERE relkind IN ('m', 'v')
			UNION
			SELECT reads.reader, depth.level + 1 FROM depth JOIN reads ON reads.read = depth.oid
		)
		SELECT n.nspname, c.relname
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = $1::text::"char" AND c.relpersistence <> 't'
		  AND `+userSchema+` AND `+notFromExtension("pg_class", "c.oid")+`
		  AND ($2 OR n.nspname = ANY ($3::text[]) OR EXISTS (
		      SELECT 1 FROM pg_depend d
		      WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a', 'i')
		        AND d.refclassid = 'pg_class'::regclass AND d.refobjid = ANY ($4::oid[])))
		ORDER BY coalesce((SELECT max(level) FROM depth WHERE depth.oid = c.oid), 0), 1, 2`,
		kind, s.whole, nonNil(s.schemas), s.oids())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (TableRef, error) {
		var ref TableRef
		err := row.Scan(&ref.SchemaName, &ref.TableName)
		return ref, err
	})
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func (t TableRef) quoted() string {
	return quoteIdent(t.SchemaName) + "." + quoteIdent(t.TableName)
}

func listed(names []string) string {
	const most = 10
	if len(names) > most {
		return strings.Join(names[:most], ", ") + fmt.Sprintf(" and %d more", len(names)-most)
	}
	return strings.Join(names, ", ")
}
