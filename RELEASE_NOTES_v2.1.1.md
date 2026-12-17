# pgArchiMigrator v2.1.1

A fix release for installation. Migration behavior is unchanged.

## Fixed

- **The one-line install commands now work.** Earlier releases had no
  downloadable packages, so `install.sh` and `install.ps1` ended with a
  404. Releases now carry packages for Linux (x64, arm64), macOS (Apple
  Silicon) and Windows (x64), with `checksums.sha256`. They are installed
  with the same scripts before a release is published.
- **The Linux package is a static binary**, so it also runs on Alpine and
  on older distributions.
- **`pgarchimigrator version` in the Docker image** reports the release
  instead of `dev`.
- **The Helm chart** pulled an image tag that does not exist (`2.1.0`
  instead of `v2.1.0`).

## Added

- `PGARCHIMIGRATOR_DOWNLOAD_BASE` lets the install scripts download from
  an internal mirror.

## Known limitation

`upgrade start`, the copy of a whole database to a new PostgreSQL
version, creates tables with their columns and primary keys only. It
stops at a table that uses a sequence (`serial`, `bigserial`), and does
not create secondary indexes, foreign keys, triggers or views. Use it
only for tables without these. This is planned for v2.2.
