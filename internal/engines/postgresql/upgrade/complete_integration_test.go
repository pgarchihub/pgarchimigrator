//go:build integration

// Run with:
//
//	docker compose -f deploy/docker-compose.dev.yml up -d
//	go test ./internal/engines/postgresql/upgrade/... -tags=integration -v -run TestComplete -timeout 5m
//
// pg_dump and pg_restore of the target's version have to be installed.
package upgrade_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgarchihub/pgarchimigrator/internal/engines/postgresql/upgrade"
)

// shopSchema has one of everything an ordinary application uses.
const shopSchema = `
CREATE EXTENSION pg_trgm;
CREATE SCHEMA shop AUTHORIZATION shop_owner;
CREATE SCHEMA "Odd Name";
CREATE TYPE shop.state AS ENUM ('new', 'paid', 'sent');
CREATE DOMAIN shop.email AS text CHECK (VALUE ~ '@');

CREATE TABLE shop.customers (
	id bigserial PRIMARY KEY,
	email shop.email NOT NULL UNIQUE,
	name text NOT NULL,
	born date,
	balance double precision DEFAULT 0.1,
	seen timestamptz DEFAULT now(),
	"Mixed Case" text
);
CREATE TABLE shop.orders (
	id bigint GENERATED ALWAYS AS IDENTITY (START 1000) PRIMARY KEY,
	customer_id bigint NOT NULL REFERENCES shop.customers ON DELETE CASCADE,
	state shop.state NOT NULL DEFAULT 'new',
	net numeric(12,2) NOT NULL CHECK (net >= 0),
	gross numeric(12,2) GENERATED ALWAYS AS (net * 1.2) STORED,
	tags text[] DEFAULT '{}',
	details jsonb
);
CREATE INDEX orders_state ON shop.orders (state) WHERE state <> 'sent';
CREATE INDEX customers_name ON shop.customers USING gin (name gin_trgm_ops);
CREATE TABLE shop.audit (id bigserial PRIMARY KEY, what text NOT NULL);
CREATE TABLE shop.counters (k text NOT NULL, n int NOT NULL);
CREATE UNIQUE INDEX counters_k ON shop.counters (k);
ALTER TABLE shop.counters REPLICA IDENTITY USING INDEX counters_k;
CREATE TABLE shop.loose (v int);
ALTER TABLE shop.loose REPLICA IDENTITY FULL;

CREATE TABLE shop.events (id bigint, at date NOT NULL, body text, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
CREATE TABLE shop.events_2025 PARTITION OF shop.events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
CREATE TABLE shop.events_2026 PARTITION OF shop.events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE TABLE "Odd Name"."Table.With Dot" (id int PRIMARY KEY);

CREATE FUNCTION shop.note_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO shop.audit (what) VALUES (TG_OP || ' ' || NEW.id); RETURN NEW; END $$;
CREATE TRIGGER orders_note AFTER INSERT ON shop.orders FOR EACH ROW EXECUTE FUNCTION shop.note_order();
CREATE FUNCTION shop.count_customer() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN UPDATE shop.counters SET n = n + 1 WHERE k = 'customers'; RETURN NEW; END $$;
CREATE TRIGGER customers_count AFTER INSERT ON shop.customers FOR EACH ROW EXECUTE FUNCTION shop.count_customer();
ALTER TABLE shop.customers ENABLE ALWAYS TRIGGER customers_count;

CREATE VIEW shop.open_orders AS SELECT * FROM shop.orders WHERE state = 'new';
CREATE MATERIALIZED VIEW shop.zz_totals AS SELECT customer_id, sum(net) AS total FROM shop.orders GROUP BY 1;
CREATE UNIQUE INDEX zz_totals_customer ON shop.zz_totals (customer_id);
CREATE MATERIALIZED VIEW shop.aa_best AS SELECT max(total) AS best FROM shop.zz_totals;
ALTER TABLE shop.customers ENABLE ROW LEVEL SECURITY;
CREATE POLICY everyone ON shop.customers USING (true) WITH CHECK (true);
COMMENT ON TABLE shop.orders IS 'what was bought';

ALTER TABLE shop.customers OWNER TO shop_owner;
ALTER TABLE shop.orders OWNER TO shop_owner;
GRANT USAGE ON SCHEMA shop TO shop_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA shop TO shop_app;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA shop TO shop_app;

INSERT INTO shop.counters VALUES ('customers', 0);
INSERT INTO shop.customers (email, name, born) SELECT 'c' || g || '@example.test', 'Customer ' || g, '1980-01-01'::date + g FROM generate_series(1, 2000) g;
INSERT INTO shop.orders (customer_id, net, tags, details) SELECT 1 + g % 2000, g / 7.0, ARRAY['a', g::text], jsonb_build_object('g', g) FROM generate_series(1, 5000) g;
INSERT INTO shop.events SELECT g, '2025-06-01'::date + g, 'e' || g FROM generate_series(1, 500) g;
INSERT INTO shop.loose SELECT g FROM generate_series(1, 50) g;
INSERT INTO "Odd Name"."Table.With Dot" VALUES (1), (2);
REFRESH MATERIALIZED VIEW shop.zz_totals;
REFRESH MATERIALIZED VIEW shop.aa_best;
`

// inventory describes every object of a database in words that do not
// depend on the version of the server. Servers from 16 on leave out the
// table name in front of a column of a view where it is not needed.
const inventory = `
WITH x AS MATERIALIZED (
	SELECT 'relation ' || n.nspname || '.' || c.relname || ' ' || c.relkind::text || ' owner=' || pg_get_userbyid(c.relowner) || ' rls=' || c.relrowsecurity || ' acl=' ||
	       coalesce((SELECT string_agg(pg_get_userbyid(a.grantee) || ':' || a.privilege_type, ',' ORDER BY pg_get_userbyid(a.grantee) || a.privilege_type)
	                 FROM (SELECT DISTINCT grantee, privilege_type FROM aclexplode(c.relacl) WHERE privilege_type <> 'MAINTAIN') a), '') AS line
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r','p','v','m','S','i','I')
	UNION ALL
	SELECT 'column ' || c.oid::regclass || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' ' || a.attnotnull || a.attidentity::text || a.attgenerated::text || ' ' || coalesce(pg_get_expr(d.adbin, d.adrelid), '')
	FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	JOIN pg_namespace n ON n.oid = c.relnamespace WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r','p','v','m')
	UNION ALL SELECT 'index ' || pg_get_indexdef(i.indexrelid) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
	UNION ALL SELECT 'constraint ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || ' ' || convalidated FROM pg_constraint WHERE contype <> 'n' AND conrelid <> 0
	UNION ALL SELECT 'trigger ' || pg_get_triggerdef(oid) || ' ' || tgenabled::text FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT 'function ' || pg_get_functiondef(p.oid) FROM pg_proc p WHERE p.pronamespace = 'shop'::regnamespace
	UNION ALL SELECT 'view ' || c.oid::regclass || regexp_replace(pg_get_viewdef(c.oid), '\m\w+\.', '', 'g') FROM pg_class c WHERE c.relkind IN ('v','m')
	UNION ALL SELECT 'policy ' || polrelid::regclass || ' ' || polname FROM pg_policy
	UNION ALL SELECT 'type ' || typname || ' ' || coalesce((SELECT string_agg(enumlabel, ',' ORDER BY enumsortorder) FROM pg_enum WHERE enumtypid = t.oid), '') FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace WHERE n.nspname = 'shop' AND typtype IN ('e', 'd')
	UNION ALL SELECT 'extension ' || extname FROM pg_extension
	UNION ALL SELECT 'comment ' || objoid::regclass || description FROM pg_description WHERE classoid = 'pg_class'::regclass AND objsubid = 0 AND objoid >= 16384
	UNION ALL SELECT 'setting ' || unnest(setconfig) FROM pg_db_role_setting WHERE setrole = 0 AND setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())
) SELECT line FROM x WHERE line !~ '(pg_catalog|information_schema|pg_toast)\.' AND line !~ '(column|view|index CREATE.* ON|constraint) (pg_|information_schema)' ORDER BY 1`

func dsnFor(dsn, database, user string) string {
	dsn = strings.Replace(dsn, "/pgarchimigrator_test?", "/"+database+"?", 1)
	if user != "" {
		dsn = strings.Replace(dsn, "pgarchimigrator:pgarchimigrator_dev_only@", user+":shop-test@", 1)
	}
	return dsn
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
}

func value[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
	return v
}

func lines(t *testing.T, pool *pgxpool.Pool, sql string) []string {
	t.Helper()
	return value[[]string](t, pool, `SELECT array_agg(line) FROM (`+sql+`) y`)
}

type shop struct {
	adminSource, adminTarget *pgxpool.Pool // superuser, in the shop databases
	store                    *upgrade.SQLiteStore
	flow                     *upgrade.Flow
	database                 string
}

func newShop(t *testing.T) shop {
	t.Helper()
	source, target := connectTestPool(t, sourceTestDSN), connectTestPool(t, targetTestDSN)
	database := fmt.Sprintf("shop_%d", time.Now().UnixNano())
	dropRoles := func() {
		for _, pool := range []*pgxpool.Pool{source, target} {
			_, _ = pool.Exec(context.Background(), `DROP ROLE IF EXISTS shop_app, shop_login, shop_owner`)
		}
	}
	dropRoles()
	exec(t, source, `CREATE ROLE shop_owner`)
	exec(t, source, `CREATE ROLE shop_app`)
	exec(t, source, `CREATE ROLE shop_login LOGIN PASSWORD 'shop-test' IN ROLE shop_app`)
	exec(t, source, `CREATE DATABASE `+database)
	exec(t, target, `CREATE DATABASE `+database)
	t.Cleanup(func() {
		for _, pool := range []*pgxpool.Pool{source, target} {
			_, _ = pool.Exec(context.Background(), `DROP DATABASE IF EXISTS `+database)
		}
		dropRoles()
	})
	s := shop{
		adminSource: connectTestPool(t, dsnFor(sourceTestDSN, database, "")),
		adminTarget: connectTestPool(t, dsnFor(targetTestDSN, database, "")),
		database:    database,
	}
	exec(t, s.adminSource, shopSchema)
	exec(t, s.adminSource, `ALTER DATABASE `+database+` SET search_path TO shop, "$user", public`)

	store, err := upgrade.NewSQLiteStore(filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s.store = store
	s.flow = &upgrade.Flow{Store: store, ConnectionProvider: upgrade.StaticConnectionProvider{}}
	return s
}

func (s shop) job(t *testing.T, change func(*upgrade.Job)) *upgrade.Job {
	t.Helper()
	job := &upgrade.Job{
		SourceConnectionRef:  dsnFor(sourceTestDSN, s.database, ""),
		TargetConnectionRef:  dsnFor(targetTestDSN, s.database, ""),
		SourceReplicationRef: dsnFor(sourceReplicationTestDSN, s.database, ""),
	}
	if change != nil {
		change(job)
	}
	if err := s.store.CreateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	// Before the databases are dropped: a slot would keep the source's.
	t.Cleanup(func() {
		if job.Phase != upgrade.PhaseCutOver {
			_ = s.flow.Abort(context.Background(), job)
		}
	})
	return job
}

func (s shop) leftovers(t *testing.T) int {
	t.Helper()
	return value[int](t, s.adminSource, `SELECT (SELECT count(*) FROM pg_replication_slots WHERE database = current_database()) + (SELECT count(*) FROM pg_publication)`) +
		value[int](t, s.adminTarget, `SELECT count(*) FROM pg_subscription s JOIN pg_database d ON d.oid = s.subdbid WHERE d.datname = current_database()`)
}

// TestCompleteMigration_WithCutover is the promise of this package: a
// database with one of everything moves to a newer server while its
// application goes on writing, and after the cutover the application works
// on the new side with nothing lost and nothing missing.
func TestCompleteMigration_WithCutover(t *testing.T) {
	s := newShop(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	job := s.job(t, func(j *upgrade.Job) { j.Roles = upgrade.RolesCreate })

	// The application: a customer and an order, over and over, as its own
	// role. An order counts only once the database confirmed it.
	application, err := pgxpool.New(ctx, dsnFor(sourceTestDSN, s.database, "shop_login"))
	if err != nil {
		t.Fatal(err)
	}
	defer application.Close()
	var confirmed atomic.Int64
	var readOnly atomic.Bool
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			_, err := application.Exec(ctx, `WITH c AS (INSERT INTO shop.customers (email, name) VALUES ($1::text || '@example.test', 'Live') RETURNING id)
				INSERT INTO shop.counters SELECT $1::text, id::int FROM c`, fmt.Sprintf("live%d", i))
			if err == nil {
				confirmed.Add(1)
			} else if strings.Contains(err.Error(), "read-only") {
				readOnly.Store(true)
			}
			_, _ = application.Exec(ctx, `UPDATE shop.orders SET state = 'paid' WHERE id = 1000 + $1::bigint`, i)
		}
	}()

	if err := s.flow.Run(ctx, job); err != nil {
		t.Fatalf("the migration failed: %v", err)
	}
	if job.Phase != upgrade.PhaseReady {
		t.Fatalf("expected %s, got %s", upgrade.PhaseReady, job.Phase)
	}
	during := confirmed.Load()
	if during == 0 {
		t.Fatal("the application could not write during the migration")
	}

	began := time.Now()
	if err := s.flow.Cutover(ctx, job, upgrade.CutoverOptions{Timeout: time.Minute}); err != nil {
		t.Fatalf("the cutover failed: %v", err)
	}
	if job.Phase != upgrade.PhaseCutOver {
		t.Fatalf("expected %s, got %s", upgrade.PhaseCutOver, job.Phase)
	}
	t.Logf("the cutover took %s; the application had written %d customers", time.Since(began).Round(time.Millisecond), confirmed.Load())
	time.Sleep(300 * time.Millisecond)
	close(stop)
	<-stopped
	if !readOnly.Load() {
		t.Error("the source still took writes after the cutover")
	}

	// Every confirmed write is on the target, and the ALWAYS trigger did
	// not count replicated customers a second time.
	if got := value[int64](t, s.adminTarget, `SELECT count(*) FROM shop.customers WHERE name = 'Live'`); got != confirmed.Load() {
		t.Errorf("the application wrote %d customers, the target has %d", confirmed.Load(), got)
	}
	if got, want := value[int64](t, s.adminTarget, `SELECT n FROM shop.counters WHERE k = 'customers'`), 2000+confirmed.Load(); got != want {
		t.Errorf("the customer counter is %d, want %d", got, want)
	}

	before, after := lines(t, s.adminSource, inventory), lines(t, s.adminTarget, inventory)
	have := map[string]bool{}
	for _, line := range after {
		have[line] = true
	}
	for _, line := range before {
		if strings.Contains(line, "default_transaction_read_only") {
			continue
		}
		if !have[line] {
			t.Errorf("missing on the target: %s", line)
		}
	}
	if len(before) < 60 || len(after) != len(before)-1 { // the source alone is read-only
		t.Errorf("the source has %d objects, the target %d", len(before), len(after))
	}
	for _, sql := range []string{`SELECT best FROM shop.aa_best`, `SELECT sum(total) FROM shop.zz_totals`} {
		if a, b := value[float64](t, s.adminSource, sql), value[float64](t, s.adminTarget, sql); a != b {
			t.Errorf("%s: %v on the source, %v on the target", sql, a, b)
		}
	}

	// Servers before 14 keep md5 passwords, which this target refuses. The
	// owner has to hear about it; everyone else keeps the old password.
	if strings.HasPrefix(value[string](t, s.adminSource, `SELECT rolpassword FROM pg_authid WHERE rolname = 'shop_login'`), "md5") {
		if !strings.Contains(strings.Join(job.Notes, "\n"), "md5 form: shop_login") {
			t.Errorf("the notes do not mention the md5 password: %v", job.Notes)
		}
		exec(t, s.adminTarget, `ALTER ROLE shop_login PASSWORD 'shop-test'`)
	}

	// The application signs in and goes on working:
	// new ids, foreign keys, triggers, partitions, permissions.
	moved, err := pgxpool.New(ctx, dsnFor(targetTestDSN, s.database, "shop_login"))
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	notes := value[int64](t, s.adminTarget, `SELECT count(*) FROM shop.audit`)
	customer := value[int64](t, moved, `INSERT INTO customers (email, name) VALUES ('after@example.test', 'After') RETURNING id`)
	if customer <= 2000+confirmed.Load() {
		t.Errorf("the new customer got the id %d", customer)
	}
	order := value[int64](t, moved, `INSERT INTO orders (customer_id, net) VALUES ($1, 10) RETURNING id`, customer)
	if order != 6000 {
		t.Errorf("the new order got the id %d, want 6000", order)
	}
	if got := value[int64](t, s.adminTarget, `SELECT count(*) FROM shop.audit`); got != notes+1 {
		t.Errorf("the audit trigger wrote %d rows, want 1", got-notes)
	}
	if got, want := value[int64](t, s.adminTarget, `SELECT n FROM shop.counters WHERE k = 'customers'`), 2001+confirmed.Load(); got != want {
		t.Errorf("the ALWAYS trigger is not active again: counter %d, want %d", got, want)
	}
	exec(t, moved, `INSERT INTO shop.events VALUES (9001, '2026-12-24', 'new side')`)
	if _, err := moved.Exec(ctx, `INSERT INTO orders (customer_id, net) VALUES (-1, 10)`); err == nil {
		t.Error("the foreign key does not hold on the target")
	}
	if left := s.leftovers(t); left != 0 {
		t.Errorf("%d slots, publications or subscriptions were left behind", left)
	}
}

// Whatever stops a migration is found before anything changes.
func TestCompleteMigration_PreflightStopsBeforeAnyChange(t *testing.T) {
	s := newShop(t)
	exec(t, s.adminSource, `CREATE TABLE shop.no_key (v int); CREATE UNLOGGED TABLE shop.scratch (id int PRIMARY KEY); SELECT lo_create(0)`)
	exec(t, s.adminTarget, `CREATE SCHEMA shop; CREATE TABLE shop.orders (id int)`)
	job := s.job(t, nil)
	err := s.flow.Run(context.Background(), job)
	if err == nil {
		t.Fatal("the migration started")
	}
	for _, want := range []string{"nothing was changed", "shop.no_key", "shop.scratch", "large objects", "shop_login", "shop_owner", "already exists", "orders"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the message does not mention %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "shop.loose") {
		t.Errorf("a table with REPLICA IDENTITY FULL was refused: %v", err)
	}
	if job.Phase != upgrade.PhaseFailed || s.leftovers(t) != 0 {
		t.Errorf("phase %s, %d leftovers", job.Phase, s.leftovers(t))
	}
	if n := value[int](t, s.adminTarget, `SELECT count(*) FROM pg_class WHERE relnamespace = 'shop'::regnamespace`); n != 1 {
		t.Errorf("the target has %d relations in shop, want the 1 it had", n)
	}
}

// Some tables only: what points outside is left out and reported.
func TestCompleteMigration_ChosenTables(t *testing.T) {
	s := newShop(t)
	exec(t, s.adminTarget, `CREATE SCHEMA shop; CREATE TYPE shop.state AS ENUM ('new', 'paid', 'sent')`)
	job := s.job(t, func(j *upgrade.Job) {
		j.Roles = upgrade.RolesSkip
		j.Tables = []upgrade.TableRef{{SchemaName: "shop", TableName: "orders"}, {SchemaName: "shop", TableName: "events"}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := s.flow.Run(ctx, job); err != nil {
		t.Fatal(err)
	}
	if job.TablesTotal != 3 { // orders and the two partitions of events
		t.Errorf("moved %d tables, want 3", job.TablesTotal)
	}
	if n := value[int](t, s.adminTarget, `SELECT count(*) FROM shop.events`); n != 500 {
		t.Errorf("events has %d rows, want 500", n)
	}
	notes := strings.Join(job.Notes, "\n")
	for _, want := range []string{"orders_customer_id_fkey", "orders_note", "Owners and permissions"} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes do not mention %q: %s", want, notes)
		}
	}
	if err := s.flow.Abort(ctx, job); err != nil {
		t.Fatal(err)
	}
	if left := s.leftovers(t); left != 0 {
		t.Errorf("%d slots, publications or subscriptions were left behind", left)
	}
}

// A cutover that cannot finish gives the source back to the application.
func TestCutover_FailureOpensTheSourceAgain(t *testing.T) {
	s := newShop(t)
	job := s.job(t, func(j *upgrade.Job) { j.Roles = upgrade.RolesCreate })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := s.flow.Run(ctx, job); err != nil {
		t.Fatal(err)
	}

	// A row only the target has.
	exec(t, s.adminTarget, `INSERT INTO "Odd Name"."Table.With Dot" VALUES (99)`)
	err := s.flow.Cutover(ctx, job, upgrade.CutoverOptions{})
	if err == nil || !strings.Contains(err.Error(), "Table.With Dot") {
		t.Fatalf("the cutover did not notice the difference: %v", err)
	}
	if job.Phase != upgrade.PhaseReady {
		t.Errorf("expected %s, got %s", upgrade.PhaseReady, job.Phase)
	}
	application := connectTestPool(t, dsnFor(sourceTestDSN, s.database, "shop_login"))
	exec(t, application, `INSERT INTO shop.customers (email, name) VALUES ('still@example.test', 'Still here')`)

	// A table added meanwhile is noticed before the application is stopped.
	exec(t, s.adminSource, `CREATE TABLE shop.late (id int PRIMARY KEY)`)
	if err := s.flow.Cutover(ctx, job, upgrade.CutoverOptions{}); err == nil || !strings.Contains(err.Error(), "shop.late") {
		t.Errorf("the new table was not noticed: %v", err)
	}
	exec(t, s.adminSource, `DROP TABLE shop.late`)

	exec(t, s.adminTarget, `DELETE FROM "Odd Name"."Table.With Dot" WHERE id = 99`)
	if err := s.flow.Cutover(ctx, job, upgrade.CutoverOptions{}); err != nil {
		t.Fatalf("the repeated cutover failed: %v", err)
	}
	if n := value[int](t, s.adminTarget, `SELECT count(*) FROM shop.customers WHERE name = 'Still here'`); n != 1 {
		t.Error("a write between the two cutovers was lost")
	}

	// A second request that still saw the job as READY must not open the
	// source again: the application writes to the target by now.
	for name, act := range map[string]func(*upgrade.Job) error{
		"cutover": func(j *upgrade.Job) error { return s.flow.Cutover(ctx, j, upgrade.CutoverOptions{}) },
		"abort":   func(j *upgrade.Job) error { return s.flow.Abort(ctx, j) },
	} {
		stale := *job
		stale.Phase = upgrade.PhaseReady
		if err := act(&stale); err == nil {
			t.Errorf("a late %s was accepted", name)
		}
	}
	late := connectTestPool(t, dsnFor(sourceTestDSN, s.database, "shop_login"))
	if value[string](t, late, `SHOW default_transaction_read_only`) != "on" {
		t.Error("a late request opened the source for writing")
	}
}

// Aborting from another process ends a run that is still copying.
func TestAbort_StopsARunningMigration(t *testing.T) {
	s := newShop(t)
	exec(t, s.adminSource, `INSERT INTO shop.loose SELECT g FROM generate_series(1, 3000000) g`)
	job := s.job(t, func(j *upgrade.Job) { j.Roles = upgrade.RolesCreate })
	result := make(chan error, 1)
	go func() { result <- s.flow.Run(context.Background(), job) }()
	for value[int](t, s.adminTarget, `SELECT count(*) FROM pg_subscription s JOIN pg_database d ON d.oid = s.subdbid WHERE d.datname = current_database()`) == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	stored, err := s.store.GetJob(context.Background(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.flow.Abort(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Error("the run ended as if it had succeeded")
		}
	case <-time.After(time.Minute):
		t.Fatal("the run did not notice the abort")
	}
	if stored, _ = s.store.GetJob(context.Background(), job.ID); stored.Phase != upgrade.PhaseAborted {
		t.Errorf("expected %s, got %s", upgrade.PhaseAborted, stored.Phase)
	}
	if left := s.leftovers(t); left != 0 {
		t.Errorf("%d slots, publications or subscriptions were left behind", left)
	}
}
