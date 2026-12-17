package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/pgarchihub/pgarchimigrator/internal/engines/postgresql/upgrade"
)

func TestExitCodes(t *testing.T) {
	dir := t.TempDir()
	stateDB, upgradeDB := filepath.Join(dir, "state.db"), filepath.Join(dir, "upgrade.db")
	failedDB := filepath.Join(dir, "failed.db")
	store, err := upgrade.NewSQLiteStore(failedDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateJob(context.Background(), &upgrade.Job{ID: "job", Phase: upgrade.PhaseFailed}); err != nil {
		t.Fatal(err)
	}
	store.Close()

	for _, tc := range []struct {
		want int
		args []string
	}{
		{0, []string{"version", "--json"}},
		{0, []string{"status", "--json", "--state-db", stateDB, "--upgrade-db", upgradeDB}},
		{exitAttention, []string{"status", "--json", "--state-db", stateDB, "--upgrade-db", failedDB}},
		{exitFailed, []string{"upgrade", "status", "unknown-job", "--upgrade-db", failedDB}},
		{exitWrongCall, []string{"no-such-command"}},
		{exitWrongCall, []string{"version", "--no-such-flag"}},
		{exitWrongCall, []string{"upgrade", "status"}},
		{exitWrongCall, []string{"upgrade", "start"}},
		{exitWrongCall, []string{"upgrade", "cutover", "job", "--upgrade-db", failedDB}},
	} {
		if got := run(tc.args); got != tc.want {
			t.Errorf("%v: exit code %d, want %d", tc.args, got, tc.want)
		}
	}
	if found, _ := filepath.Glob(stateDB + "*"); len(found) > 0 {
		t.Errorf("looking at the status created %v", found)
	}
}
