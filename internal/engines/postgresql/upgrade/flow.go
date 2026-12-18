package upgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// syncPollInterval is how often the flow looks at the progress PostgreSQL
// reports. The copy itself is PostgreSQL's work.
const syncPollInterval = 2 * time.Second

// cleanupTimeout bounds the work done after a failure or a cancellation.
const cleanupTimeout = 30 * time.Second

// errAborted ends a run whose job was aborted from elsewhere.
var errAborted = errors.New("the migration was aborted")

// Flow runs one upgrade Job from PhaseIntrospecting to PhaseReady, and
// later through its cutover. It is deliberately not an orchestrator.Flow,
// whose interface is built around state.Job; see the package comment.
type Flow struct {
	Store              Store
	ConnectionProvider ConnectionProvider
}

// connections is what every step of a job works with.
type connections struct {
	source, target                       *pgxpool.Pool
	sourceDSN, targetDSN, replicationDSN string
}

func (c *connections) close() {
	if c.source != nil {
		c.source.Close()
	}
	if c.target != nil {
		c.target.Close()
	}
}

// applicationName marks this job's own sessions, so that a cutover does not
// end them along with those of the application.
func applicationName(jobID string) string { return "pgarchimigrator_" + jobID }

func openPool(ctx context.Context, dsn, jobID string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("the connection string could not be read")
	}
	for name, value := range map[string]string{
		"application_name": applicationName(jobID),
		// A cutover makes the source read-only by default; this job still
		// has to clean up there.
		"default_transaction_read_only": "off",
		// Both sides have to write a value as the same text to compare rows.
		"timezone":           "UTC",
		"datestyle":          "ISO, MDY",
		"intervalstyle":      "postgres",
		"extra_float_digits": "1",
		"bytea_output":       "hex",
		// Names are always written out; a search_path of the role must not
		// change what they mean.
		"search_path": "pg_catalog",
	} {
		cfg.ConnConfig.RuntimeParams[name] = value
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func (f *Flow) connect(ctx context.Context, job *Job) (*connections, error) {
	c := &connections{}
	var err error
	if c.sourceDSN, err = f.ConnectionProvider.SourceDSN(ctx, job); err != nil {
		return nil, fmt.Errorf("failed to resolve source connection: %w", err)
	}
	if c.targetDSN, err = f.ConnectionProvider.TargetDSN(ctx, job); err != nil {
		return nil, fmt.Errorf("failed to resolve target connection: %w", err)
	}
	// What the target's own server uses to reach the source; see
	// Job.SourceReplicationRef.
	if c.replicationDSN, err = f.ConnectionProvider.ReplicationDSN(ctx, job); err != nil {
		return nil, fmt.Errorf("failed to resolve replication connection: %w", err)
	}
	if c.replicationDSN, err = editDSN(c.replicationDSN, func(string) bool { return false }); err != nil {
		return nil, err
	}
	if c.source, err = openPool(ctx, c.sourceDSN, job.ID); err != nil {
		return nil, fmt.Errorf("failed to connect to source: %w", err)
	}
	if c.target, err = openPool(ctx, c.targetDSN, job.ID); err != nil {
		c.close()
		return nil, fmt.Errorf("failed to connect to target: %w", err)
	}
	return c, nil
}

// Run moves the database and leaves the target following the source, at
// PhaseReady. It blocks until then; a caller that wants it in the
// background gives it a goroutine and a long-lived context.
//
// On a failure the job ends at PhaseFailed with the reason, and the
// replication slot is removed from the source: an abandoned slot keeps
// write-ahead log there until the disk is full.
func (f *Flow) Run(ctx context.Context, job *Job) error {
	c, err := f.connect(ctx, job)
	if err != nil {
		return f.fail(ctx, job, nil, err)
	}
	defer c.close()
	if err := f.run(ctx, job, c); err != nil {
		return f.fail(ctx, job, c, err)
	}
	return nil
}

func (f *Flow) run(ctx context.Context, job *Job, c *connections) error {
	s, err := f.introspect(ctx, job, c.source)
	if err != nil {
		return err
	}
	dump, err := f.prepare(ctx, job, s, c)
	if err != nil {
		return err
	}
	defer dump.remove()

	if err := f.createSchema(ctx, job, s, dump, c); err != nil {
		return err
	}
	if err := f.sync(ctx, job, c, s.withRows()); err != nil {
		return err
	}
	if err := f.finishSchema(ctx, job, s, dump, c); err != nil {
		return err
	}
	if err := f.validate(ctx, job, c, s.withRows()); err != nil {
		return err
	}
	return f.enter(ctx, job, PhaseReady)
}

// enter moves the job to phase unless someone aborted it meanwhile.
func (f *Flow) enter(ctx context.Context, job *Job, phase Phase) error {
	if err := f.checkAborted(ctx, job); err != nil {
		return err
	}
	if err := f.Store.UpdateJobPhase(ctx, job.ID, phase); err != nil {
		return fmt.Errorf("failed to record job phase: %w", err)
	}
	job.Phase = phase
	return nil
}

func (f *Flow) checkAborted(ctx context.Context, job *Job) error {
	stored, err := f.Store.GetJob(ctx, job.ID)
	if err != nil {
		return fmt.Errorf("failed to read the job: %w", err)
	}
	if stored.Phase == PhaseAborted {
		return errAborted
	}
	return nil
}

func (f *Flow) addNotes(ctx context.Context, job *Job, notes ...string) error {
	if len(notes) == 0 {
		return nil
	}
	job.Notes = append(job.Notes, notes...)
	if err := f.Store.UpdateJobNotes(ctx, job.ID, job.Notes); err != nil {
		return fmt.Errorf("failed to record notes: %w", err)
	}
	return nil
}

func (f *Flow) introspect(ctx context.Context, job *Job, source *pgxpool.Pool) (scope, error) {
	s, err := readScope(ctx, source, job)
	if err != nil {
		return s, fmt.Errorf("introspection failed: %w", err)
	}
	refs := s.withRows()
	if len(refs) == 0 {
		return s, fmt.Errorf("no tables found in scope on the source instance")
	}
	for _, ref := range refs {
		if err := f.Store.CreateTable(ctx, &Table{JobID: job.ID, SchemaName: ref.SchemaName, TableName: ref.TableName, Phase: PhaseIntrospecting}); err != nil {
			return s, fmt.Errorf("failed to record table %s: %w", ref, err)
		}
	}
	if err := f.Store.UpdateJobProgress(ctx, job.ID, len(refs), 0, 0); err != nil {
		return s, fmt.Errorf("failed to record table count: %w", err)
	}
	job.TablesTotal = len(refs)
	return s, nil
}

// prepare does everything that can fail without changing either side.
func (f *Flow) prepare(ctx context.Context, job *Job, s scope, c *connections) (*schemaDump, error) {
	from, err := readInstance(ctx, c.source)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect the source: %w", err)
	}
	to, err := readInstance(ctx, c.target)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect the target: %w", err)
	}
	found, err := preflight(ctx, job, s, c, from, to)
	if err != nil {
		return nil, err
	}
	tools, err := chooseTools(installedTools(ctx), from.major, to.major)
	if err != nil && to.major >= from.major {
		found.block("%s", err)
	}
	if err := found.err(); err != nil {
		return nil, err
	}
	dump, err := dumpSchema(ctx, tools, s, job.Roles, c)
	if err != nil {
		return nil, err
	}
	if err := f.addNotes(ctx, job, append(found.notes, dump.notes...)...); err != nil {
		dump.remove()
		return nil, err
	}
	return dump, nil
}

func (f *Flow) createSchema(ctx context.Context, job *Job, s scope, dump *schemaDump, c *connections) error {
	if job.Roles == RolesCreate {
		missing, err := missingRoles(ctx, s, c)
		if err != nil {
			return err
		}
		notes, err := createRoles(ctx, missing, c)
		if err != nil {
			return err
		}
		if err := f.addNotes(ctx, job, notes...); err != nil {
			return err
		}
	}
	if err := dump.restoreBefore(ctx, c.targetDSN); err != nil {
		return fmt.Errorf("failed to create the schema on the target: %w", err)
	}
	if s.whole {
		if err := copySettings(ctx, c); err != nil {
			return err
		}
	}
	for _, ref := range s.withRows() {
		if err := f.Store.UpdateTablePhase(ctx, job.ID, ref.SchemaName, ref.TableName, PhaseSchemaCreated, ""); err != nil {
			return fmt.Errorf("failed to record table %s progress: %w", ref, err)
		}
	}
	return f.enter(ctx, job, PhaseSchemaCreated)
}

func (f *Flow) sync(ctx context.Context, job *Job, c *connections, refs []TableRef) error {
	if err := f.checkAborted(ctx, job); err != nil {
		return err
	}
	if err := CreatePublication(ctx, c.source, job.ID, refs); err != nil {
		return fmt.Errorf("sync setup failed: %w", err)
	}
	if err := CreateSubscription(ctx, c.target, job.ID, c.replicationDSN); err != nil {
		// CREATE SUBSCRIPTION is executed by the target's own server. If it
		// cannot connect, it usually cannot reach the source under the
		// address this process uses.
		if job.SourceReplicationRef == "" && isConnectionFailureErr(err) {
			return fmt.Errorf(
				"sync setup failed: failed to create subscription: %w — this usually means the TARGET instance's own PostgreSQL server can't reach the source using the same address this process uses (no replication address override is set on this job). Retry with a replication host/port override, or start a new database migration with the \"Advanced: different replication address\" field filled in",
				err,
			)
		}
		return fmt.Errorf("sync setup failed: %w", err)
	}
	if err := f.enter(ctx, job, PhaseSyncing); err != nil {
		return err
	}

	// No limit beyond ctx: the first copy of a large database can take
	// hours, and nobody but the caller knows how long is too long.
	ticker := time.NewTicker(syncPollInterval)
	defer ticker.Stop()
	counted := map[TableRef]bool{}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("sync did not complete before the context was canceled: %w", ctx.Err())
		case <-ticker.C:
			if err := f.checkAborted(ctx, job); err != nil {
				return err
			}
			if err := replicationErrors(ctx, c.target, job.ID); err != nil {
				return err
			}
			done, err := f.recordCopied(ctx, job, c.target, refs, counted)
			if err != nil {
				return fmt.Errorf("failed to check sync progress: %w", err)
			}
			if done {
				return nil
			}
		}
	}
}

// recordCopied updates the per-table progress and reports whether every
// table is in sync. A finished table is counted once; counting every table
// on every tick would read a large database over and over.
func (f *Flow) recordCopied(ctx context.Context, job *Job, target *pgxpool.Pool, refs []TableRef, counted map[TableRef]bool) (bool, error) {
	states, err := querySubstates(ctx, target, job.ID)
	if err != nil {
		return false, err
	}
	copying := copyProgress(ctx, target)
	for _, state := range states {
		ref := state.Ref
		rows, inCopy := copying[ref]
		if state.Substate == "r" && !counted[ref] {
			if err := target.QueryRow(ctx, "SELECT count(*) FROM ONLY "+ref.quoted()).Scan(&rows); err != nil {
				return false, err
			}
			counted[ref] = true
			if err := f.Store.UpdateJobProgress(ctx, job.ID, job.TablesTotal, len(counted), 0); err != nil {
				return false, err
			}
		} else if !inCopy {
			continue
		}
		if err := f.Store.UpdateTablePhase(ctx, job.ID, ref.SchemaName, ref.TableName, PhaseSyncing, ""); err != nil {
			return false, err
		}
		if err := f.Store.UpdateTableRowsSynced(ctx, job.ID, ref.SchemaName, ref.TableName, rows); err != nil {
			return false, err
		}
	}
	job.TablesSynced = len(counted)
	for _, ref := range refs {
		if !counted[ref] {
			return false, nil
		}
	}
	return true, nil
}

// copyProgress is for display only; servers before 14 do not report it.
func copyProgress(ctx context.Context, target *pgxpool.Pool) map[TableRef]int64 {
	copied := map[TableRef]int64{}
	rows, err := target.Query(ctx, `
		SELECT n.nspname, c.relname, p.tuples_processed
		FROM pg_stat_progress_copy p JOIN pg_class c ON c.oid = p.relid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE p.datname = current_database()`)
	if err != nil {
		return copied
	}
	defer rows.Close()
	for rows.Next() {
		var ref TableRef
		var count int64
		if rows.Scan(&ref.SchemaName, &ref.TableName, &count) == nil {
			copied[ref] = count
		}
	}
	return copied
}

// finishSchema adds what the rows did not need. Replication rests
// meanwhile, so that building an index and applying changes cannot lock
// each other out; the source keeps the changes until it goes on.
func (f *Flow) finishSchema(ctx context.Context, job *Job, s scope, dump *schemaDump, c *connections) error {
	if err := f.enter(ctx, job, PhaseFinishing); err != nil {
		return err
	}
	if err := pauseSubscription(ctx, c.target, job.ID); err != nil {
		return err
	}
	if err := dump.restoreAfter(ctx, c.targetDSN); err != nil {
		return fmt.Errorf("failed to add indexes, constraints and triggers on the target: %w", err)
	}
	if err := setReplicaTriggers(ctx, c.target, dump.replicaTriggers, false); err != nil {
		return err
	}
	if err := resumeSubscription(ctx, c.target, job.ID); err != nil {
		return err
	}
	if err := copyDerived(ctx, s, c); err != nil {
		return err
	}
	// Without statistics the first queries of the application would be slow.
	for _, ref := range s.withRows() {
		if _, err := c.target.Exec(ctx, "ANALYZE "+ref.quoted()); err != nil {
			return fmt.Errorf("failed to analyze %s: %w", ref, err)
		}
	}
	return nil
}

func (f *Flow) validate(ctx context.Context, job *Job, c *connections, refs []TableRef) error {
	if err := f.enter(ctx, job, PhaseValidating); err != nil {
		return err
	}
	verified := 0
	var moving []string
	for _, ref := range refs {
		if err := f.checkAborted(ctx, job); err != nil {
			return err
		}
		result, err := compareLive(ctx, c, job.ID, ref)
		if err != nil {
			return fmt.Errorf("validation failed for %s: %w", ref, err)
		}
		switch result {
		case tableDiffers:
			_ = f.Store.UpdateTablePhase(ctx, job.ID, ref.SchemaName, ref.TableName, PhaseFailed, "the rows on the source and on the target differ")
			return fmt.Errorf("%s failed validation (source and target data do not match)", ref)
		case tableMoving:
			moving = append(moving, ref.String())
		case tableMatches:
			verified++
		}
		if err := f.Store.UpdateTablePhase(ctx, job.ID, ref.SchemaName, ref.TableName, PhaseReady, ""); err != nil {
			return fmt.Errorf("failed to record table %s progress: %w", ref, err)
		}
		if err := f.Store.UpdateJobProgress(ctx, job.ID, job.TablesTotal, job.TablesTotal, verified); err != nil {
			return fmt.Errorf("failed to record validation progress: %w", err)
		}
	}
	job.TablesSynced = job.TablesTotal
	job.TablesVerified = verified
	if len(moving) > 0 {
		return f.addNotes(ctx, job, fmt.Sprintf("These tables changed the whole time they were compared, so their rows are verified during the cutover: %s.", listed(moving)))
	}
	return nil
}

// fail records the reason, whatever happened to ctx, and frees the source.
func (f *Flow) fail(ctx context.Context, job *Job, c *connections, err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if c != nil {
		if cleanup := releaseReplication(ctx, c, job.ID); cleanup != nil {
			err = fmt.Errorf("%w. Replication could not be removed (%s); run `pgarchimigrator upgrade abort %s`, or the source keeps write-ahead log until its disk is full", err, cleanup, job.ID)
		}
	}
	// Aborting removes the replication this run was waiting for, so any
	// error can be its consequence.
	if f.checkAborted(ctx, job) == errAborted {
		job.Phase = PhaseAborted
		return errAborted
	}
	_ = f.Store.UpdateJobPhaseWithError(ctx, job.ID, PhaseFailed, err.Error())
	job.Phase = PhaseFailed
	job.LastError = err.Error()
	return err
}

// isConnectionFailureErr reports whether PostgreSQL itself raised a
// connection exception (SQLSTATE class 08). At CREATE SUBSCRIPTION that
// means the target could not reach the source.
func isConnectionFailureErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "08")
}
