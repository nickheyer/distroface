package runner

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"github.com/nickheyer/distroface/pkg/proto/distroface/v1/distrofacev1connect"
)

// Records the claim id every report carries
type claimRPC struct {
	distrofacev1connect.RunnerServiceClient
	updateErr error
	claims    map[string]string
}

func (f *claimRPC) UpdateTask(_ context.Context, req *v1.UpdateTaskRequest) (*v1.UpdateTaskResponse, error) {
	f.claims["update"] = req.ClaimId
	if f.updateErr != nil {
		return nil, f.updateErr
	}
	return &v1.UpdateTaskResponse{}, nil
}

func (f *claimRPC) AppendTaskLog(_ context.Context, req *v1.AppendTaskLogRequest) (*v1.AppendTaskLogResponse, error) {
	f.claims["log"] = req.ClaimId
	return &v1.AppendTaskLogResponse{NextIndex: req.Index + 1}, nil
}

func (f *claimRPC) CompleteTask(_ context.Context, req *v1.CompleteTaskRequest) (*v1.CompleteTaskResponse, error) {
	f.claims["complete"] = req.ClaimId
	return &v1.CompleteTaskResponse{}, nil
}

func claimJob(rpc *claimRPC, claim string) *job {
	r := &Runner{client: &Client{rpc: rpc}, out: log.New(io.Discard, "", 0)}
	j := &job{r: r, task: &v1.Task{JobId: "job1", ClaimId: claim}, log: newLogStream(r.client, "job1")}
	j.log.claimID = claim
	j.rep = newReporter(j)
	return j
}

func TestReportsEchoClaim(t *testing.T) {
	for _, claim := range []string{"claim-a", ""} {
		rpc := &claimRPC{claims: map[string]string{}}
		j := claimJob(rpc, claim)
		j.rep.sync(context.Background())
		j.log.Line("hello")
		j.log.flush(context.Background(), true)
		j.complete(context.Background(), v1.ActionsConclusion_ACTIONS_CONCLUSION_SUCCESS)
		for _, call := range []string{"update", "log", "complete"} {
			got, ok := rpc.claims[call]
			if !ok || got != claim {
				t.Errorf("%s sent claim %q (called %v), want %q", call, got, ok, claim)
			}
		}
	}
}

func TestTransientUpdateErrorKeepsJob(t *testing.T) {
	rpc := &claimRPC{claims: map[string]string{}, updateErr: connect.NewError(connect.CodeUnavailable, "down")}
	j := claimJob(rpc, "claim-a")
	stopped := false
	j.cancelAct = func() { stopped = true }
	j.rep.sync(context.Background())
	if j.cancelled.Load() || stopped {
		t.Fatal("a transient error stopped the job")
	}
	if !j.rep.dirty {
		t.Fatal("state not kept for the retry")
	}
}

func TestLostClaimStopsPushing(t *testing.T) {
	rpc := &claimRPC{claims: map[string]string{}, updateErr: connect.NewError(connect.CodePermissionDenied, "stale")}
	j := claimJob(rpc, "claim-a")
	j.cancelAct = func() {}
	j.rep.sync(context.Background())
	if !strings.Contains(j.log.buf.String(), claimLostMsg) {
		t.Fatalf("log = %q", j.log.buf.String())
	}
	delete(rpc.claims, "update")
	j.rep.sync(context.Background())
	if _, ok := rpc.claims["update"]; ok {
		t.Fatal("pushed again after the claim was lost")
	}
}

func TestAttemptsOfOneJobStayReported(t *testing.T) {
	r := &Runner{cfg: &Config{Name: "ci"}, running: map[*job]struct{}{}}
	older := newJob(r, &v1.Task{JobId: "job1", ClaimId: "claim-a"})
	newer := newJob(r, &v1.Task{JobId: "job1", ClaimId: "claim-b"})
	untrackOlder := r.track(older)
	untrackNewer := r.track(newer)
	if ids := r.runningIDs(); len(ids) != 1 || ids[0] != "job1" {
		t.Fatalf("both attempts running, ids = %v", ids)
	}
	untrackOlder()
	if ids := r.runningIDs(); len(ids) != 1 || ids[0] != "job1" {
		t.Fatalf("older attempt finished, ids = %v", ids)
	}
	untrackNewer()
	if ids := r.runningIDs(); len(ids) != 0 {
		t.Fatalf("all done, ids = %v", ids)
	}
}

func TestAttemptNamesKeepRunnerPrefix(t *testing.T) {
	r := &Runner{cfg: &Config{Name: "ci", WorkDir: t.TempDir()}}
	legacy := newJob(r, &v1.Task{JobId: "0123456789abcdef"})
	claimed := newJob(r, &v1.Task{JobId: "0123456789abcdef", ClaimId: "claim-a"})
	if !strings.HasSuffix(legacy.dir, r.jobDirPrefix()+"01234567") {
		t.Fatalf("legacy dir = %s", legacy.dir)
	}
	for _, j := range []*job{legacy, claimed} {
		if !strings.HasPrefix(j.containerPrefix(), r.containerPrefix()+"-") {
			t.Fatalf("prefix %q lacks runner prefix %q", j.containerPrefix(), r.containerPrefix())
		}
		if !strings.Contains(j.dir, r.jobDirPrefix()) {
			t.Fatalf("dir %q lacks runner prefix %q", j.dir, r.jobDirPrefix())
		}
	}
	if legacy.dir == claimed.dir || legacy.containerPrefix() == claimed.containerPrefix() {
		t.Fatal("claimed attempt reuses the legacy names")
	}
}
