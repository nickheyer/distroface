package actions

import (
	"errors"
	"testing"
	"time"
)

func TestAuditStaleAttemptCannotCompleteRerun(t *testing.T) {
	h := newEmitHarness(t)
	run, _ := h.start(auditSingleJob, nil)
	runner := h.auditRunner()

	first, err := h.m.FetchTask(h.ctx, runner, time.Second)
	if err != nil || first == nil {
		t.Fatalf("attempt 1 was not claimed: %v", err)
	}
	// Runner never heartbeats here, the reaper sees it silent
	h.m.reapJobs(h.ctx)
	h.expect(run, "build", StatusCompleted, ConclusionFailure)
	if err := h.m.RerunRun(h.ctx, h.repo, h.reload(run), true); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	second, err := h.m.FetchTask(h.ctx, runner, time.Second)
	if err != nil || second == nil || second.JobId != first.JobId {
		t.Fatalf("attempt 2 was not claimed under the same job id: %v", err)
	}
	if first.ClaimId == "" || second.ClaimId == "" || first.ClaimId == second.ClaimId {
		t.Fatalf("claims must be set and differ, got %q and %q", first.ClaimId, second.ClaimId)
	}

	// Attempt 1 is still winding down on the runner
	if _, err := h.m.AppendTaskLog(h.ctx, runner, first.JobId, first.ClaimId, -1, []byte("tail of attempt 1\n")); !errors.Is(err, ErrDenied) {
		t.Errorf("log of attempt 1 was not refused as denied: %v", err)
	}
	if _, err := h.m.UpdateTask(h.ctx, runner, first.JobId, first.ClaimId, nil, "", ""); !errors.Is(err, ErrDenied) {
		t.Errorf("update of attempt 1 was not refused as denied: %v", err)
	}
	if err := h.m.CompleteTask(h.ctx, runner, first.JobId, first.ClaimId, ConclusionCancelled, nil, "", ""); err == nil {
		j := h.job(run, "build")
		t.Errorf("attempt 1 completed attempt %d, the rerun is now %s/%s", j.Attempt, j.Status, j.Conclusion)
	}

	if next, err := h.m.AppendTaskLog(h.ctx, runner, second.JobId, second.ClaimId, -1, []byte("attempt 2\n")); err != nil || next != 1 {
		t.Fatalf("attempt 2 could not append its log: next %d, %v", next, err)
	}
	if err := h.m.CompleteTask(h.ctx, runner, second.JobId, second.ClaimId, ConclusionSuccess, nil, "", ""); err != nil {
		t.Fatalf("attempt 2 could not complete: %v", err)
	}
	h.expect(run, "build", StatusCompleted, ConclusionSuccess)
}

func TestAuditFailFastCancelReachesOtherInstance(t *testing.T) {
	h := newEmitHarness(t)
	h.start(auditMatrix, nil)
	runner := h.auditRunner()
	legA, err := h.m.FetchTask(h.ctx, runner, time.Second)
	if err != nil || legA == nil {
		t.Fatalf("first leg was not claimed: %v", err)
	}
	legB, err := h.m.FetchTask(h.ctx, runner, time.Second)
	if err != nil || legB == nil {
		t.Fatalf("second leg was not claimed: %v", err)
	}
	if err := h.m.CompleteTask(h.ctx, runner, legA.JobId, legA.ClaimId, ConclusionFailure, nil, "", ""); err != nil {
		t.Fatal(err)
	}
	cancelled, err := h.m.UpdateTask(h.ctx, runner, legB.JobId, legB.ClaimId, nil, "", "")
	if err != nil || !cancelled {
		t.Fatalf("precondition, the instance that saw the failure should cancel the sibling: %v %v", cancelled, err)
	}
	// Same answer expected from a peer or after a restart
	cancelled, err = h.auditPeer().UpdateTask(h.ctx, runner, legB.JobId, legB.ClaimId, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !cancelled {
		t.Errorf("fail-fast cancel of the sibling leg is unknown to a second instance and to a restarted one")
	}
}
