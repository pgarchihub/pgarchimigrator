package upgrade

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// createRoles copies the missing roles to the target. A superuser on the
// source stays an ordinary role on the target: giving that right away is
// the owner's decision.
func createRoles(ctx context.Context, names []string, c *connections) (notes []string, err error) {
	if len(names) == 0 {
		return nil, nil
	}
	passwords := map[string]string{}
	rows, err := c.source.Query(ctx, `SELECT rolname::text, rolpassword FROM pg_authid WHERE rolname = ANY ($1::text[]) AND rolpassword IS NOT NULL`, names)
	if err == nil {
		var name, hash string
		_, err = pgx.ForEachRow(rows, []any{&name, &hash}, func() error { passwords[name] = hash; return nil })
	}
	if err != nil {
		notes = append(notes, "The passwords of the new roles could not be read from the source; set them on the target.")
	}

	var old []string
	for name, hash := range passwords {
		if strings.HasPrefix(hash, "md5") {
			old = append(old, name)
		}
	}
	if len(old) > 0 {
		slices.Sort(old)
		notes = append(notes, "The source keeps the passwords of these roles in the old md5 form: "+listed(old)+". A target that accepts scram-sha-256 only, the default since PostgreSQL 14, will refuse them. Before the cutover set each password again on the target with ALTER ROLE ... PASSWORD, the same one is fine.")
	}

	tx, err := c.target.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit

	rows, err = c.source.Query(ctx, `
		SELECT rolname::text, rolsuper, rolinherit, rolcreaterole, rolcreatedb, rolcanlogin, rolreplication, rolbypassrls,
		       rolconnlimit, rolvaliduntil::text
		FROM pg_roles WHERE rolname = ANY ($1::text[]) ORDER BY 1`, names)
	if err != nil {
		return nil, err
	}
	type role struct {
		Name                                                             string
		Super, Inherit, CreateRole, CreateDB, Login, Replication, Bypass bool
		Limit                                                            int
		Until                                                            *string
	}
	roles, err := pgx.CollectRows(rows, pgx.RowToStructByPos[role])
	if err != nil {
		return nil, err
	}
	for _, r := range roles {
		sql := "CREATE ROLE " + quoteIdent(r.Name)
		for _, option := range []struct {
			on   bool
			name string
		}{{r.Inherit, "INHERIT"}, {r.CreateRole, "CREATEROLE"}, {r.CreateDB, "CREATEDB"}, {r.Login, "LOGIN"}, {r.Replication, "REPLICATION"}, {r.Bypass, "BYPASSRLS"}} {
			if option.on {
				sql += " " + option.name
			} else {
				sql += " NO" + option.name
			}
		}
		sql += fmt.Sprintf(" CONNECTION LIMIT %d", r.Limit)
		if r.Until != nil {
			sql += " VALID UNTIL " + quoteLiteral(*r.Until)
		}
		if hash, ok := passwords[r.Name]; ok {
			sql += " PASSWORD " + quoteLiteral(hash)
		}
		if _, err := tx.Exec(ctx, sql); err != nil {
			return nil, fmt.Errorf("failed to create role %s on the target: %w", r.Name, err)
		}
		if r.Super {
			notes = append(notes, fmt.Sprintf("Role %s is a superuser on the source and an ordinary role on the target.", r.Name))
		}
	}

	rows, err = c.source.Query(ctx, `
		SELECT DISTINCT g.rolname::text, m.rolname::text, a.admin_option
		FROM pg_auth_members a JOIN pg_roles g ON g.oid = a.roleid JOIN pg_roles m ON m.oid = a.member
		WHERE m.rolname = ANY ($1::text[]) OR g.rolname = ANY ($1::text[])`, names)
	if err != nil {
		return nil, err
	}
	var group, member string
	var admin bool
	var grants []string
	if _, err := pgx.ForEachRow(rows, []any{&group, &member, &admin}, func() error {
		sql := fmt.Sprintf("GRANT %s TO %s", quoteIdent(group), quoteIdent(member))
		if admin {
			sql += " WITH ADMIN OPTION"
		}
		grants = append(grants, sql)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, sql := range grants {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return nil, fmt.Errorf("failed to restore a role membership (%s): %w", sql, err)
		}
	}
	notes = append(notes, "Created on the target: roles "+listed(names)+".")
	return notes, tx.Commit(ctx)
}

// copySettings repeats ALTER DATABASE ... SET and ALTER ROLE ... SET on the
// target. pg_dump leaves them out, and an application that relies on a
// search_path set this way finds no table without it.
func copySettings(ctx context.Context, c *connections) error {
	rows, err := c.source.Query(ctx, `
		SELECT coalesce(r.rolname::text, ''), s.setdatabase <> 0, s.setconfig
		FROM pg_db_role_setting s LEFT JOIN pg_roles r ON r.oid = s.setrole
		WHERE s.setdatabase IN (0, (SELECT oid FROM pg_database WHERE datname = current_database()))
		  AND (s.setrole <> 0 OR s.setdatabase <> 0)`)
	if err != nil {
		return fmt.Errorf("failed to read database settings: %w", err)
	}
	type entry struct {
		Role     string
		Database bool
		Settings []string
	}
	entries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
	if err != nil {
		return fmt.Errorf("failed to read database settings: %w", err)
	}
	var database string
	if err := c.target.QueryRow(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		return err
	}
	roles, err := queryStrings(ctx, c.target, `SELECT rolname::text FROM pg_roles WHERE NOT rolsuper`)
	if err != nil {
		return err
	}
	for _, e := range entries {
		on := "DATABASE " + quoteIdent(database)
		if e.Role != "" {
			if !slices.Contains(roles, e.Role) {
				continue
			}
			on = "ROLE " + quoteIdent(e.Role)
			if e.Database {
				on += " IN DATABASE " + quoteIdent(database)
			}
		}
		for _, setting := range e.Settings {
			name, value, _ := strings.Cut(setting, "=")
			if name == "default_transaction_read_only" {
				continue // how a cutover closes the source; never right for the target
			}
			if _, err := c.target.Exec(ctx, fmt.Sprintf("ALTER %s SET %s TO %s", on, quoteSettingName(name), settingValue(name, value))); err != nil {
				return fmt.Errorf("failed to copy the setting %s: %w", name, err)
			}
		}
	}
	return nil
}

func quoteSettingName(name string) string {
	parts := strings.Split(name, ".")
	for i := range parts {
		parts[i] = quoteIdent(parts[i])
	}
	return strings.Join(parts, ".")
}

// settingValue writes a stored value back as SQL. A list such as
// search_path is stored as one string and has to be written item by item.
func settingValue(name, value string) string {
	switch strings.ToLower(name) {
	case "search_path", "temp_tablespaces", "session_preload_libraries", "local_preload_libraries":
	default:
		return quoteLiteral(value)
	}
	var items []string
	var item strings.Builder
	inQuotes := false
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case c == '"' && inQuotes && i+1 < len(value) && value[i+1] == '"':
			item.WriteByte('"')
			i++
		case c == '"':
			inQuotes = !inQuotes
		case c == ',' && !inQuotes:
			items = append(items, quoteLiteral(item.String()))
			item.Reset()
		case c == ' ' && !inQuotes:
		default:
			item.WriteByte(c)
		}
	}
	return strings.Join(append(items, quoteLiteral(item.String())), ", ")
}
