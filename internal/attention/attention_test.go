package attention

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/pgarchihub/pgarchimigrator/internal/engines/postgresql/upgrade"
	"github.com/pgarchihub/pgarchimigrator/internal/state"
)

func TestReport(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	day := 24 * time.Hour
	source := "postgresql://u:hidden@old/db"

	doc := Report(now, []*state.Job{
		{ID: "replaced", TableName: "orders", Phase: state.PhaseFailed, CreatedAt: ago(2 * day)},
		{ID: "good", TableName: "orders", Phase: state.PhaseCompleted, CreatedAt: ago(day)},
		{ID: "bad", TableName: "customers", Phase: state.PhaseFailed, CreatedAt: ago(day)},
	}, []*upgrade.Job{
		{ID: "first-try", Phase: upgrade.PhaseFailed, SourceConnectionRef: source, CreatedAt: ago(3 * day), UpdatedAt: ago(3 * day)},
		{ID: "waiting", Phase: upgrade.PhaseReady, SourceConnectionRef: source, CreatedAt: ago(9 * day), UpdatedAt: ago(8 * day)},
		{ID: "fresh", Phase: upgrade.PhaseReady, SourceConnectionRef: source, CreatedAt: ago(day), UpdatedAt: ago(day)},
		{ID: "stuck", Phase: upgrade.PhaseCuttingOver, UpdatedAt: ago(2 * time.Hour)},
		{ID: "running", Phase: upgrade.PhaseCuttingOver, UpdatedAt: ago(time.Minute)},
		{ID: "undone", Phase: upgrade.PhaseReady, LastError: "rows differ at 10.0.0.1", UpdatedAt: now},
		{ID: "dead", Phase: upgrade.PhaseFailed, TargetConnectionRef: "elsewhere", UpdatedAt: now},
	})
	var got []string
	for _, p := range doc.Problems {
		got = append(got, p.Code)
	}
	want := "SCHEMA_CHANGE_FAILED DATABASE_MIGRATION_WAITING CUTOVER_UNFINISHED CUTOVER_FAILED DATABASE_MIGRATION_FAILED"
	if strings.Join(got, " ") != want {
		t.Errorf("got  %v\nwant %s", got, want)
	}
	text, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(text), "hidden") || strings.Contains(string(text), "10.0.0.1") {
		t.Errorf("the document shows a password or an address: %s", text)
	}
}

func TestReport_NothingWrong(t *testing.T) {
	text, _ := json.Marshal(Report(time.Now(), nil, nil))
	if !strings.Contains(string(text), `"problems":[]`) {
		t.Errorf("problems has to be an empty list: %s", text)
	}
}
