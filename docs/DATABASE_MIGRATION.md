# Moving a database to a new PostgreSQL version

`pgarchimigrator upgrade` moves a database between two running servers. The
application keeps using the old one until the cutover.

## What you need

- A new, empty database on a server of the same or a newer version.
- `wal_level = logical` on the source. Changing it needs a restart.
- `pg_dump` and `pg_restore` on the machine that runs pgArchiMigrator, at
  least as new as the source. The Docker image has them. Elsewhere, install
  the PostgreSQL client tools, or name their folder in
  `PGARCHIMIGRATOR_PG_BIN`.
- The rights in [Privilege requirements](DATABASE_MIGRATION_PRIVILEGES.md).

## The steps

```
pgarchimigrator upgrade start --source-dsn ... --target-dsn ...
pgarchimigrator upgrade cutover <job-id> --yes
```

**Start** first checks both servers and changes nothing if something is
missing. It then creates the schema, copies the rows, builds indexes, foreign
keys and triggers, and compares every row. When it ends, the job is `READY`
and the target keeps following the source, for hours or days if you like.

**Cutover** makes the source database read-only and ends its sessions, waits
for the last change, refreshes materialized views, sets the sequences and
compares every row once more. Then the target is in charge: point the
application at it. The source stays read-only and complete. If a step fails
or takes longer than `--timeout` (10 minutes), the source takes writes again
and you can repeat the cutover later.

The final comparison reads every row while writes are stopped. For a large
database `--skip-verification` leaves it out; the comparison before the
cutover has already run.

**Give up** with `pgarchimigrator upgrade abort <job-id>`. This removes the
replication. Do this for a migration you no longer want: a source that is
still being followed keeps its log files until the target has read them, and
its disk can fill.

The dashboard offers the same steps under *Database Migration*.

## Owners and permissions

`--roles require` (default) stops before any change when the target lacks a
role that owns something or has rights. `create` copies the missing roles
with their passwords, never as superusers. `skip` leaves owners and
permissions out.

Passwords stored as `md5` are copied as they are. A target that only accepts
`scram-sha-256` refuses them; the start tells you, set those passwords again
before the cutover.

## What is not moved

The start stops, and names them, when it finds:

- tables without a primary key or another replica identity,
- unlogged tables,
- large objects (when the whole database is moved).

It tells you about these and goes on:

- publications and subscriptions,
- foreign keys and triggers that lead out of a partial scope.

Please also know:

- **No way back with the new data.** After the cutover nothing is copied back
  to the source. What the application writes on the target exists only there.
- **No schema changes meanwhile.** A change to the source's tables between
  start and cutover does not reach the target.
- **The whole source database becomes read-only**, also when you move only
  some schemas or tables.
- Server settings, tablespaces and other databases are not moved.
