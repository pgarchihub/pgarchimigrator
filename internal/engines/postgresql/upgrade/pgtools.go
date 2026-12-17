package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ToolsDirEnv names the directory holding pg_dump and pg_restore when
// they are neither on PATH nor in a usual install location.
const ToolsDirEnv = "PGARCHIMIGRATOR_PG_BIN"

// pgTools is one installed pair of pg_dump and pg_restore.
//
// The schema is moved with PostgreSQL's own tools. They know every object
// type of every version; a hand-written copy of the schema knew columns and
// primary keys, and stopped at the first serial column.
type pgTools struct {
	dir   string
	major int
}

var toolVersion = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

func executable(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func toolDirectories() []string {
	if dir := os.Getenv(ToolsDirEnv); dir != "" {
		return []string{dir}
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for _, pattern := range []string{
		"/usr/lib/postgresql/*/bin",
		"/usr/libexec/postgresql*",
		"/usr/pgsql-*/bin",
		"/opt/homebrew/opt/postgresql@*/bin",
		"/opt/homebrew/opt/libpq/bin",
		"/usr/local/opt/postgresql@*/bin",
		"/usr/local/opt/libpq/bin",
		"/Applications/Postgres.app/Contents/Versions/*/bin",
		filepath.Join(os.Getenv("ProgramFiles"), "PostgreSQL", "*", "bin"),
	} {
		found, _ := filepath.Glob(pattern)
		dirs = append(dirs, found...)
	}
	return dirs
}

func installedTools(ctx context.Context) []pgTools {
	var tools []pgTools
	seen := map[string]bool{}
	for _, dir := range toolDirectories() {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		if _, err := os.Stat(filepath.Join(dir, executable("pg_restore"))); err != nil {
			continue
		}
		out, err := exec.CommandContext(ctx, filepath.Join(dir, executable("pg_dump")), "--version").Output()
		if err != nil {
			continue
		}
		if match := toolVersion.FindSubmatch(out); match != nil {
			major, _ := strconv.Atoi(string(match[1]))
			tools = append(tools, pgTools{dir: dir, major: major})
		}
	}
	return tools
}

// chooseTools picks the pair that can read the source and whose output the
// target understands: the target's own version first, then an older one,
// then a newer one. Tools from 17 on write a setting that servers before 17
// refuse.
func chooseTools(tools []pgTools, sourceMajor, targetMajor int) (pgTools, error) {
	var usable []pgTools
	for _, t := range tools {
		if t.major >= sourceMajor && (t.major <= targetMajor || targetMajor >= 17 || t.major <= 16) {
			usable = append(usable, t)
		}
	}
	if len(usable) == 0 {
		return pgTools{}, fmt.Errorf(
			"pg_dump and pg_restore of PostgreSQL %d are needed on the machine that runs pgArchiMigrator. Install the PostgreSQL %d client tools, or set %s to the directory that holds them",
			targetMajor, targetMajor, ToolsDirEnv)
	}
	rank := func(t pgTools) int {
		if t.major <= targetMajor {
			return targetMajor - t.major
		}
		return 1000 + t.major
	}
	sort.SliceStable(usable, func(i, j int) bool { return rank(usable[i]) < rank(usable[j]) })
	return usable[0], nil
}

// run executes one tool against dsn. The password goes through the
// environment: a command line is visible to every user of the machine.
func (t pgTools) run(ctx context.Context, name, dsn string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(t.dir, executable(name)), args...)
	cmd.Env = append(os.Environ(), "LC_MESSAGES=C", "PGAPPNAME=pgarchimigrator")
	if dsn != "" {
		conn, password, err := splitPassword(dsn)
		if err != nil {
			return "", err
		}
		cmd.Args = append(cmd.Args, "--no-password", "--dbname="+conn)
		if password != "" {
			cmd.Env = append(cmd.Env, "PGPASSWORD="+password)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		message := strings.TrimSpace(stderr.String())
		if len(message) > 2000 {
			message = message[:2000] + " ..."
		}
		if message == "" {
			message = err.Error()
		}
		return "", fmt.Errorf("%s: %s", name, message)
	}
	return stdout.String(), nil
}

// Settings pgx reads from a connection string that libpq refuses.
var driverOnlySetting = regexp.MustCompile(`^(pool_.*|default_query_exec_mode|statement_cache_capacity|description_cache_capacity)$`)

var keywordSetting = regexp.MustCompile(`(\w+)\s*=\s*('(?:\\.|[^'\\])*'|[^\s']\S*)`)

func isURL(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// editDSN returns dsn without the settings that drop selects and without
// the ones only pgx knows.
func editDSN(dsn string, drop func(name string) bool) (string, error) {
	if isURL(dsn) {
		u, err := url.Parse(dsn)
		if err != nil {
			// url.Parse quotes its input, password included.
			return "", errors.New("the connection string is not a valid URL")
		}
		if drop("password") && u.User != nil {
			u.User = url.User(u.User.Username())
		}
		query := u.Query()
		for name := range query {
			if drop(name) || driverOnlySetting.MatchString(name) {
				query.Del(name)
			}
		}
		u.RawQuery = query.Encode()
		return u.String(), nil
	}
	var kept []string
	for _, m := range keywordSetting.FindAllStringSubmatch(dsn, -1) {
		if !drop(m[1]) && !driverOnlySetting.MatchString(m[1]) {
			kept = append(kept, m[1]+"="+m[2])
		}
	}
	return strings.Join(kept, " "), nil
}

func splitPassword(dsn string) (withoutPassword, password string, err error) {
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "", "", errors.New("the connection string could not be read")
	}
	conn, err := editDSN(dsn, func(name string) bool { return name == "password" })
	return conn, cfg.Password, err
}

// RedactDSN returns dsn without its password, for anything a person or
// another program reads.
func RedactDSN(dsn string) string {
	if dsn == "" {
		return ""
	}
	conn, err := editDSN(dsn, func(name string) bool {
		return name == "password" || name == "sslpassword" || name == "passfile"
	})
	if err != nil {
		return "(hidden)"
	}
	return conn
}
