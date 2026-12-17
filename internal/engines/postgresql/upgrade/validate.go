package upgrade

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TableValidationResult compares one table on both sides. Equal row counts
// and checksums are strong evidence that the copy is right, not a proof.
type TableValidationResult struct {
	Ref            TableRef
	SourceRowCount int64
	TargetRowCount int64
	SourceChecksum int64
	TargetChecksum int64
	Matched        bool
}

type fingerprint struct {
	rows, checksum int64
}

// ValidateTable reads the table on both sides once. Both pools have to use
// the same text formats; see openPool.
func ValidateTable(ctx context.Context, sourcePool, targetPool *pgxpool.Pool, ref TableRef) (TableValidationResult, error) {
	result := TableValidationResult{Ref: ref}
	source, err := countAndChecksum(ctx, sourcePool, ref)
	if err != nil {
		return result, fmt.Errorf("failed to validate %s on source: %w", ref, err)
	}
	target, err := countAndChecksum(ctx, targetPool, ref)
	if err != nil {
		return result, fmt.Errorf("failed to validate %s on target: %w", ref, err)
	}
	result.SourceRowCount, result.SourceChecksum = source.rows, source.checksum
	result.TargetRowCount, result.TargetChecksum = target.rows, target.checksum
	result.Matched = source == target
	return result, nil
}

// countAndChecksum does not depend on the order of the rows. ONLY leaves
// out the rows of inheriting tables, which are compared on their own.
func countAndChecksum(ctx context.Context, pool *pgxpool.Pool, ref TableRef) (fingerprint, error) {
	var f fingerprint
	err := pool.QueryRow(ctx, fmt.Sprintf(
		`SELECT count(*), coalesce(sum(hashtext(t::text)), 0)::bigint FROM ONLY %s t`, ref.quoted(),
	)).Scan(&f.rows, &f.checksum)
	return f, err
}

type comparison int

const (
	tableMatches comparison = iota
	tableDiffers
	tableMoving // changed on the source during every attempt
)

// compareLive compares a table while the application goes on writing to
// the source. One difference proves nothing then: the target may be a
// moment behind. Only a table that stood still and still differs is wrong.
func compareLive(ctx context.Context, c *connections, jobID string, ref TableRef) (comparison, error) {
	const attempts = 3
	stoodStill := 0
	for attempt := 0; attempt < attempts; attempt++ {
		before, err := countAndChecksum(ctx, c.source, ref)
		if err != nil {
			return tableDiffers, err
		}
		if err := waitForReplay(ctx, c, jobID, 5*time.Minute); err != nil {
			return tableDiffers, err
		}
		target, err := countAndChecksum(ctx, c.target, ref)
		if err != nil {
			return tableDiffers, err
		}
		if target == before {
			return tableMatches, nil
		}
		after, err := countAndChecksum(ctx, c.source, ref)
		if err != nil {
			return tableDiffers, err
		}
		if target == after {
			return tableMatches, nil
		}
		if before == after {
			stoodStill++
		}
	}
	if stoodStill == attempts {
		return tableDiffers, nil
	}
	return tableMoving, nil
}

// compareAll compares every table once, several at a time, and returns the
// names of those that differ. Nothing may write to the source meanwhile.
func compareAll(ctx context.Context, c *connections, refs []TableRef) ([]string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]TableValidationResult, len(refs))
	errs := make([]error, len(refs))
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, ref := range refs {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if errs[i] = ctx.Err(); errs[i] != nil {
				return
			}
			if results[i], errs[i] = ValidateTable(ctx, c.source, c.target, ref); errs[i] != nil {
				cancel()
			}
		}()
	}
	wg.Wait()
	var differing []string
	var firstErr error
	for i := range refs {
		if errs[i] != nil && (firstErr == nil || firstErr == context.Canceled) {
			firstErr = errs[i]
		}
		if errs[i] == nil && !results[i].Matched {
			differing = append(differing, refs[i].String())
		}
	}
	return differing, firstErr
}
