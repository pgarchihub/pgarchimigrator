# pgArchiMigrator v2.2.0

A database migration now moves the complete database and finishes the move.

## Added

- **Complete migration.** Besides tables and rows, `upgrade start` moves
  sequences, indexes, foreign keys, triggers, views, materialized views,
  functions, types, policies, owners and permissions. It uses PostgreSQL's
  own `pg_dump` and `pg_restore`, which have to be installed; the Docker
  image has them.
- **Cutover.** `upgrade cutover` stops writes on the source, waits for the
  last change, sets the sequences, compares every row and hands over. If a
  step fails, the source takes writes again.
- **`upgrade abort`** gives up a migration and removes its replication.
- **Checks before the first change**: versions, `wal_level`, free slots,
  roles, extensions, tables without a primary key and more.
- **One answer to "does anything need attention?"**:
  `pgarchimigrator status --json` and `GET /api/v1/status`.
- `GET /readyz`, `version --json`, `archi-product.json` and `test-env.ps1`.

## Security

- **`GET /api/upgrades` and `GET /api/upgrades/{id}` returned the connection
  strings of both databases with their passwords** to every signed-in user,
  viewers included (in 2.0 to operators and administrators). They no longer
  do. If you ran database migrations with an earlier version and others can
  sign in, change the passwords of those database users.

- Built with Go 1.26.12, which fixes vulnerabilities in `net/http` and
  `crypto/x509` of Go 1.26.6.

## Fixed

- A failed database migration left its replication slot on the source, which
  kept log files until the disk was full. If a migration failed with an
  earlier version, look for old slots with
  `SELECT slot_name, active FROM pg_replication_slots`.
- A migration failed when the application wrote during the comparison.
- A migration with a partitioned table never finished.

## Changed

- Exit code 2 means a wrong call, 3 means "done, but something needs
  attention"; every other failure is still 1.
- HTTP errors carry `title`, `status` and `detail`. `error` is still there.
- `GET /api/v1/manifest` answers JSON instead of YAML.
- The Docker image is based on Alpine instead of distroless. It still runs as
  user 65532.
- The Helm chart uses `/readyz`: the pod is not ready while its database does
  not answer.

## Also in this release

2.1.1 was never published; its installation fixes come with 2.2.0:

- The one-line install commands work. Releases carry packages for Linux
  (x64, arm64), macOS (Apple Silicon) and Windows (x64), with
  `checksums.sha256`.
- The Linux package is a static binary, so it also runs on Alpine.
- `pgarchimigrator version` in the Docker image reports the release.
- The Helm chart pulls an image tag that exists.
- `PGARCHIMIGRATOR_DOWNLOAD_BASE` lets the install scripts download from an
  internal mirror.

## Limits

See [Moving a database](docs/DATABASE_MIGRATION.md): no copying back after
the cutover, no large objects or unlogged tables, no schema changes while a
migration runs.
