package upgrade

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultCutoverTimeout bounds how long the application may be without a
// writable database before the cutover gives up and opens the source again.
const DefaultCutoverTimeout = 10 * time.Minute

// CutoverOptions shapes one cutover.
type CutoverOptions struct {
	// Timeout covers everything from closing the source to the end.
	Timeout time.Duration
	// SkipVerification leaves out the final comparison of every row. It
	// shortens the interruption on a large database.
	SkipVerification bool
}

// Cutover ends a migration: it stops writes on the source, waits until the
// target holds the last change, brings sequences and materialized views up
// to date, compares every table and removes the replication. After it the
// target stands on its own and the source stays read-only, so that nothing
// is written to the old side by accident.
//
// If any step fails, the source takes writes again, replication goes on
// and the job is back at PhaseReady.
func (f *Flow) Cutover(ctx context.Context, job *Job, options CutoverOptions) error {
	if job.Phase != PhaseReady && job.Phase != PhaseCuttingOver {
		return fmt.Errorf("a cutover needs a job that is %s; this one is %s", PhaseReady, job.Phase)
	}
	if options.Timeout <= 0 {
		options.Timeout = DefaultCutoverTimeout
	}
	c, err := f.connect(ctx, job)
	if err != nil {
		return err
	}
	defer c.close()

	unlock, err := lockJob(ctx, c.target, job.ID)
	if err != nil {
		return err
	}
	defer unlock()
	// Another process may have finished the cutover since job was read.
	// Going on would open a source that nobody may write to any more.
	if err := f.reload(ctx, job); err != nil {
		return err
	}
	if job.Phase != PhaseReady && job.Phase != PhaseCuttingOver {
		return fmt.Errorf("this migration is %s by now", job.Phase)
	}

	// reopen leaves the application working on the source. It also covers a
	// cutover that an earlier process did not finish.
	reopen := func(err error) error {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer stop()
		if failed := openSource(cleanup, c.source, job.ID); failed != nil {
			err = fmt.Errorf("%w. The source could not be opened for writing again (%s); run `pgarchimigrator upgrade abort %s`", err, failed, job.ID)
			_ = f.Store.UpdateJobPhaseWithError(cleanup, job.ID, PhaseCuttingOver, err.Error())
			job.Phase, job.LastError = PhaseCuttingOver, err.Error()
			return err
		}
		err = fmt.Errorf("%w. The source takes writes and nothing is lost; the cutover can be repeated", err)
		_ = f.Store.UpdateJobPhaseWithError(cleanup, job.ID, PhaseReady, err.Error())
		job.Phase, job.LastError = PhaseReady, err.Error()
		return err
	}

	s, err := f.readyToCutOver(ctx, job, c)
	if err != nil {
		return reopen(err)
	}
	if err := f.enter(ctx, job, PhaseCuttingOver); err != nil {
		return err
	}

	limited, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	if err := f.cutOver(limited, job, s, c, options); err != nil {
		if limited.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("the cutover took longer than %s (%w)", options.Timeout, err)
		}
		return reopen(err)
	}

	// From here on the target is complete. A failure to clean up must not
	// send the application back.
	done, stop := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer stop()
	if err := releaseReplication(done, c, job.ID); err != nil {
		_ = f.addNotes(done, job, fmt.Sprintf("Replication could not be removed from the source (%s). Drop the replication slot %s there.", err, SubscriptionName(job.ID)))
	}
	if err := f.Store.UpdateJobPhase(done, job.ID, PhaseCutOver); err != nil {
		return fmt.Errorf("the cutover is complete, but recording it failed: %w", err)
	}
	job.Phase, job.LastError = PhaseCutOver, ""
	return nil
}

// readyToCutOver checks, while the application still runs, what would make
// the cutover fail after it was stopped.
func (f *Flow) readyToCutOver(ctx context.Context, job *Job, c *connections) (scope, error) {
	s, err := readScope(ctx, c.source, job)
	if err != nil {
		return s, err
	}
	moved, err := f.Store.ListTables(ctx, job.ID)
	if err != nil {
		return s, err
	}
	known := map[TableRef]bool{}
	for _, t := range moved {
		known[TableRef{SchemaName: t.SchemaName, TableName: t.TableName}] = true
	}
	var added []string
	for _, ref := range s.withRows() {
		if !known[ref] {
			added = append(added, ref.String())
		}
	}
	if len(added) > 0 {
		return s, fmt.Errorf("these tables were created on the source after the migration started and are not on the target: %s", listed(added))
	}
	if len(s.withRows()) != len(moved) {
		return s, errors.New("tables were dropped from the source after the migration started")
	}

	var prepared int
	if err := c.source.QueryRow(ctx, `SELECT count(*) FROM pg_prepared_xacts WHERE database = current_database()`).Scan(&prepared); err != nil {
		return s, err
	}
	if prepared > 0 {
		return s, fmt.Errorf("the source has %d prepared transactions (two-phase commit); finish them first", prepared)
	}
	if err := replicationErrors(ctx, c.target, job.ID); err != nil {
		return s, err
	}
	if err := waitForReplay(ctx, c, job.ID, time.Minute); err != nil {
		return s, fmt.Errorf("the target is too far behind the source: %w", err)
	}
	return s, nil
}

func (f *Flow) cutOver(ctx context.Context, job *Job, s scope, c *connections, options CutoverOptions) error {
	if err := closeSource(ctx, c.source, job.ID); err != nil {
		return err
	}
	if err := waitForReplay(ctx, c, job.ID, 0); err != nil {
		return err
	}
	if err := copyDerived(ctx, s, c); err != nil {
		return err
	}
	if !options.SkipVerification {
		refs := s.withRows()
		differing, err := compareAll(ctx, c, refs)
		if err != nil {
			return fmt.Errorf("the final comparison failed: %w", err)
		}
		if len(differing) > 0 {
			return fmt.Errorf("the rows on the source and on the target differ in: %s", listed(differing))
		}
		if err := f.Store.UpdateJobProgress(ctx, job.ID, job.TablesTotal, job.TablesTotal, len(refs)); err != nil {
			return err
		}
		job.TablesVerified = len(refs)
	}
	triggers, err := replicaTriggers(ctx, s, c.source)
	if err != nil {
		return err
	}
	return setReplicaTriggers(ctx, c.target, triggers, true)
}

// copyDerived brings over what logical replication does not carry: the
// position of sequences and the content of materialized views.
func copyDerived(ctx context.Context, s scope, c *connections) error {
	sequences, err := s.relations(ctx, c.source, "S")
	if err != nil {
		return fmt.Errorf("failed to list sequences: %w", err)
	}
	if err := copySequences(ctx, sequences, c); err != nil {
		return err
	}
	views, err := s.relations(ctx, c.source, "m")
	if err != nil {
		return fmt.Errorf("failed to list materialized views: %w", err)
	}
	return refreshViews(ctx, views, c.target)
}

// closeSource makes the source database read-only for every session but
// this job's own, and ends the sessions that started before.
func closeSource(ctx context.Context, source *pgxpool.Pool, jobID string) error {
	err := setReadOnly(ctx, source, true)
	if err == nil {
		err = endSessions(ctx, source, jobID)
	}
	if err != nil {
		return fmt.Errorf("failed to stop writes on the source: %w", err)
	}
	return nil
}

func openSource(ctx context.Context, source *pgxpool.Pool, jobID string) error {
	var closed bool
	if err := source.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pg_db_role_setting, unnest(setconfig) c
		               WHERE setrole = 0 AND c = 'default_transaction_read_only=on'
		                 AND setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&closed); err != nil {
		return err
	}
	if !closed {
		return nil // leave the application's sessions alone
	}
	if err := setReadOnly(ctx, source, false); err != nil {
		return err
	}
	return endSessions(ctx, source, jobID)
}

func setReadOnly(ctx context.Context, source *pgxpool.Pool, on bool) error {
	var database string
	if err := source.QueryRow(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		return err
	}
	action := " RESET default_transaction_read_only"
	if on {
		action = " SET default_transaction_read_only = on"
	}
	_, err := source.Exec(ctx, "ALTER DATABASE "+quoteIdent(database)+action)
	return err
}

// endSessions ends the application's sessions that began before now; new
// ones take the database's current setting.
func endSessions(ctx context.Context, source *pgxpool.Pool, jobID string) error {
	const others = `FROM pg_stat_activity
		WHERE datname = current_database() AND backend_type = 'client backend'
		  AND pid <> pg_backend_pid() AND application_name <> $1 AND backend_start < $2`
	var now time.Time
	if err := source.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	for {
		if _, err := source.Exec(ctx, `SELECT pg_terminate_backend(pid) `+others, applicationName(jobID), now); err != nil {
			return err
		}
		var left int
		if err := source.QueryRow(ctx, `SELECT count(*) `+others, applicationName(jobID), now).Scan(&left); err != nil {
			return err
		}
		if left == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d sessions did not end: %w", left, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// waitForReplay waits until the target has confirmed everything the source
// had written when the call began. A limit of 0 leaves it to ctx.
func waitForReplay(ctx context.Context, c *connections, jobID string, limit time.Duration) error {
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	var position string
	if err := c.source.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&position); err != nil {
		return fmt.Errorf("failed to read the position of the source: %w", err)
	}
	for {
		var reached *bool
		err := c.source.QueryRow(ctx, `
			SELECT (SELECT confirmed_flush_lsn >= $2::text::pg_lsn FROM pg_replication_slots WHERE slot_name = $1)`,
			SubscriptionName(jobID), position).Scan(&reached)
		if err != nil {
			return fmt.Errorf("failed to follow the replication: %w", err)
		}
		if reached == nil {
			return fmt.Errorf("the replication slot %s is gone from the source; the migration has to start again", SubscriptionName(jobID))
		}
		if *reached {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the target did not catch up with the source: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Abort gives a migration up: replication is removed, and the source takes
// writes again if a cutover had closed it. What was already copied stays
// on the target. A run of this job elsewhere notices and stops.
func (f *Flow) Abort(ctx context.Context, job *Job) error {
	if job.Phase == PhaseCutOver {
		return errors.New("this migration is already cut over; there is nothing to abort")
	}
	c, err := f.connect(ctx, job)
	if err != nil {
		return err
	}
	defer c.close()
	unlock, err := lockJob(ctx, c.target, job.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := f.reload(ctx, job); err != nil {
		return err
	}
	if job.Phase == PhaseCutOver {
		return errors.New("this migration was cut over meanwhile; there is nothing to abort")
	}
	if job.Phase == PhaseCuttingOver {
		if err := openSource(ctx, c.source, job.ID); err != nil {
			return fmt.Errorf("failed to open the source for writing: %w", err)
		}
	}
	if err := f.Store.UpdateJobPhase(ctx, job.ID, PhaseAborted); err != nil {
		return fmt.Errorf("failed to record job phase: %w", err)
	}
	job.Phase = PhaseAborted
	if err := releaseReplication(ctx, c, job.ID); err != nil {
		return fmt.Errorf("the migration is aborted, but the replication slot %s may remain on the source; drop it there: %w", SubscriptionName(job.ID), err)
	}
	return nil
}

// reload brings job up to date with the store.
func (f *Flow) reload(ctx context.Context, job *Job) error {
	current, err := f.Store.GetJob(ctx, job.ID)
	if err != nil {
		return fmt.Errorf("failed to read the job: %w", err)
	}
	*job = *current
	return nil
}

// lockJob keeps two cutovers of one job apart, across processes too.
func lockJob(ctx context.Context, target *pgxpool.Pool, jobID string) (unlock func(), err error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(jobID))
	key := int64(h.Sum64())
	conn, err := target.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked)
	if err == nil && !locked {
		err = errors.New("a cutover of this migration is already running")
	}
	if err != nil {
		conn.Release()
		return nil, err
	}
	return func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, key)
		conn.Release()
	}, nil
}
