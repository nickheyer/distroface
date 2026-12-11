package actions

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/nickheyer/distroface/internal/db"
)

func TestJobTokenDaysCoverTimeout(t *testing.T) {
	cases := []struct {
		minutes int
		want    int32
	}{
		{0, 1},
		{defaultJobTimeout, 1},
		{24*60 - jobTokenMarginMinutes, 1},
		{24*60 - jobTokenMarginMinutes + 1, 2},
		{3 * 24 * 60, 4},
		{noJobTimeoutMinutes, 366},
	}
	for _, c := range cases {
		if got := jobTokenDays(c.minutes); got != c.want {
			t.Errorf("jobTokenDays(%d) = %d, want %d", c.minutes, got, c.want)
		}
	}
	if got := jobTimeoutMinutes(&db.ActionsJob{}); got != defaultJobTimeout {
		t.Errorf("unset timeout = %d, want %d", got, defaultJobTimeout)
	}
}

const capLogWorkflow = `name: cap
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps: [{run: true}]
`

func TestAppendTaskLogLeavesOneCapMarker(t *testing.T) {
	h := newEmitHarness(t)
	run, _ := h.start(capLogWorkflow, nil)
	runners, _, err := h.m.store.ListActionsRunners(h.ctx, db.ActionsScopeSystem, "", 0, 0)
	if err != nil || len(runners) == 0 {
		t.Fatalf("no runner: %v", err)
	}
	runner := runners[0]
	task, err := h.m.FetchTask(h.ctx, runner, time.Second)
	if err != nil || task == nil {
		t.Fatalf("job was not claimed: %v", err)
	}
	if _, err := h.m.AppendTaskLog(h.ctx, runner, task.JobId, task.ClaimId, 0, []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	// Pretend the log already sits just under the cap
	if err := h.m.store.UpdateActionsJobColumns(h.ctx, task.JobId, map[string]any{"log_bytes": MaxJobLogBytes - 4}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := h.m.AppendTaskLog(h.ctx, runner, task.JobId, task.ClaimId, -1, []byte("too long\n")); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("append %d past the cap = %v, want too large", i, err)
		}
	}
	if _, err := h.m.AppendTaskLog(h.ctx, runner, task.JobId, task.ClaimId, -1, []byte("x")); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("append after the marker = %v, want too large", err)
	}
	j := h.job(run, "build")
	if !j.LogTruncated || j.LogChunks != 2 {
		t.Fatalf("job = truncated %v, %d chunks, want marked with 2", j.LogTruncated, j.LogChunks)
	}
	if err := h.m.CompleteTask(h.ctx, runner, task.JobId, task.ClaimId, ConclusionSuccess, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	log, err := h.m.JobLog(h.ctx, h.job(run, "build"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(log, append([]byte("first\n"), logTruncatedMarker...)) {
		t.Fatalf("log = %q", log)
	}
	if bytes.Count(log, []byte("##[warning]")) != 1 {
		t.Fatalf("marker count in %q", log)
	}
}
