package upgrade

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TableRef identifies one table in scope for an upgrade — the plain
// schema+name pair Introspect discovers and every other function in
// this package threads through.
type TableRef struct {
	SchemaName string `json:"schema"`
	TableName  string `json:"table"`
}

func (t TableRef) String() string {
	return t.SchemaName + "." + t.TableName
}

// Introspect lists the tables of the source whose rows the job moves: the
// listed tables, every table of the listed schemas, or every table of the
// database. Partitions are listed instead of their partitioned parent, and
// tables that an extension created are left to that extension.
func Introspect(ctx context.Context, sourcePool *pgxpool.Pool, job *Job) ([]TableRef, error) {
	s, err := readScope(ctx, sourcePool, job)
	if err != nil {
		return nil, err
	}
	return s.withRows(), nil
}

// quoteIdent applies simple escaping for identifiers in DDL statements
// — this package's own copy of the exact same helper
// internal/engines/postgresql/ddlflow/internal/engines/postgresql/shadowflow each already have; kept local
// rather than exported from one of those packages specifically because
// internal/engines/postgresql/upgrade has no other dependency on either (see the package
// doc comment for why this is a deliberately separate package), and a
// three-line identifier-quoting function isn't worth a cross-package
// dependency to avoid duplicating.
func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
