// Package attention answers one question: does anything here need a person?
// The command line and the HTTP API give the same answer, in the status
// document that all Archi products share.
package attention

import (
	"fmt"
	"time"

	"github.com/pgarchihub/pgarchimigrator/internal/engines/postgresql/upgrade"
	"github.com/pgarchihub/pgarchimigrator/internal/state"
	"github.com/pgarchihub/pgarchimigrator/internal/version"
)

// Document is archi.io/status/v1.
type Document struct {
	SchemaVersion string    `json:"schemaVersion"`
	Product       string    `json:"product"`
	CheckedAt     time.Time `json:"checkedAt"`
	Problems      []Problem `json:"problems"`
}

// Problem is one thing that needs attention. Code is stable and meant for
// programs, Message is for people. Messages name jobs, never addresses.
type Problem struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

const (
	warning  = "warning"
	critical = "critical"
)

// How long a finished copy may wait for its cutover, and how long a
// cutover may run, before a person should look.
const (
	waitingLimit = 7 * 24 * time.Hour
	cutoverLimit = time.Hour
)

// Report looks through every known job.
func Report(now time.Time, jobs []*state.Job, upgrades []*upgrade.Job) Document {
	doc := Document{SchemaVersion: "archi.io/status/v1", Product: version.Product, CheckedAt: now.UTC().Truncate(time.Second), Problems: []Problem{}}
	add := func(code, severity, format string, args ...any) {
		doc.Problems = append(doc.Problems, Problem{code, severity, fmt.Sprintf(format, args...)})
	}

	// A failure counts until a later job for the same table replaced it.
	latest := map[string]*state.Job{}
	for _, job := range jobs {
		table := job.SchemaName + "." + job.TableName
		if seen := latest[table]; seen == nil || job.CreatedAt.After(seen.CreatedAt) {
			latest[table] = job
		}
	}
	for _, job := range jobs {
		if table := job.SchemaName + "." + job.TableName; latest[table] == job && job.Phase == state.PhaseFailed {
			add("SCHEMA_CHANGE_FAILED", warning, "The last schema change of %s failed (job %s).", table, job.ID)
		}
	}

	newest := map[string]*upgrade.Job{}
	for _, job := range upgrades {
		route := job.SourceConnectionRef + "\n" + job.TargetConnectionRef
		if seen := newest[route]; seen == nil || job.CreatedAt.After(seen.CreatedAt) {
			newest[route] = job
		}
	}
	for _, job := range upgrades {
		age := now.Sub(job.UpdatedAt)
		switch {
		case job.Phase == upgrade.PhaseCuttingOver && age > cutoverLimit:
			add("CUTOVER_UNFINISHED", critical, "The cutover of database migration %s did not finish; the source may not take writes. Repeat the cutover or abort the migration.", job.ID)
		case job.Phase == upgrade.PhaseReady && job.LastError != "":
			add("CUTOVER_FAILED", warning, "The cutover of database migration %s was undone; the source is still in use.", job.ID)
		case job.Phase == upgrade.PhaseReady && age > waitingLimit:
			add("DATABASE_MIGRATION_WAITING", warning, "Database migration %s has waited for its cutover for %d days.", job.ID, int(age.Hours()/24))
		case job.Phase == upgrade.PhaseFailed && newest[job.SourceConnectionRef+"\n"+job.TargetConnectionRef] == job:
			add("DATABASE_MIGRATION_FAILED", warning, "Database migration %s failed.", job.ID)
		}
	}
	return doc
}
