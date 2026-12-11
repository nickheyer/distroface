package runner

import (
	"context"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"github.com/nickheyer/distroface/pkg/proto/distroface/v1/distrofacev1connect"
)

// Server double that hands out work only after the stop
type drainRPC struct {
	distrofacev1connect.RunnerServiceClient
	fetches   atomic.Int32
	afterStop atomic.Int32
	completed atomic.Int32
	once      sync.Once
	first     chan struct{}
	release   chan struct{}
}

func (f *drainRPC) Heartbeat(context.Context, *v1.HeartbeatRequest) (*v1.HeartbeatResponse, error) {
	return &v1.HeartbeatResponse{}, nil
}

func (f *drainRPC) FetchTask(context.Context, *v1.FetchTaskRequest) (*v1.FetchTaskResponse, error) {
	if f.fetches.Add(1) == 1 {
		f.once.Do(func() { close(f.first) })
		<-f.release
		return &v1.FetchTaskResponse{}, nil
	}
	f.afterStop.Add(1)
	return &v1.FetchTaskResponse{Task: &v1.Task{JobId: uuid.New().String(), JobName: "late", RepoFullName: "acme/app"}}, nil
}

func (f *drainRPC) UpdateTask(context.Context, *v1.UpdateTaskRequest) (*v1.UpdateTaskResponse, error) {
	return &v1.UpdateTaskResponse{}, nil
}

func (f *drainRPC) AppendTaskLog(_ context.Context, req *v1.AppendTaskLogRequest) (*v1.AppendTaskLogResponse, error) {
	return &v1.AppendTaskLogResponse{NextIndex: req.Index + 1}, nil
}

func (f *drainRPC) CompleteTask(context.Context, *v1.CompleteTaskRequest) (*v1.CompleteTaskResponse, error) {
	f.completed.Add(1)
	return &v1.CompleteTaskResponse{}, nil
}

func auditRunner(t *testing.T, rpc distrofacev1connect.RunnerServiceClient) *Runner {
	t.Helper()
	cfg := &Config{
		Server: "http://audit.invalid", Token: "dfrt_audit", Name: "audit-" + uuid.New().String()[:8],
		Concurrency: 1, WorkDir: t.TempDir(), DockerHost: "unix:///nonexistent/audit-docker.sock",
	}
	r, err := New(cfg, "audit", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.client = &Client{rpc: rpc}
	r.out = log.New(io.Discard, "", 0)
	r.DisableSignals()
	return r
}

func TestAuditDrainStopsFetching(t *testing.T) {
	const trials = 40
	polled, ran := 0, 0
	for range trials {
		rpc := &drainRPC{first: make(chan struct{}), release: make(chan struct{})}
		r := auditRunner(t, rpc)
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		<-rpc.first
		stop()
		<-r.drain
		close(rpc.release)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("runner never returned after the stop")
		}
		if rpc.afterStop.Load() > 0 {
			polled++
		}
		if rpc.completed.Load() > 0 {
			ran++
		}
	}
	if polled > 0 {
		t.Errorf("%d of %d stopped runners polled for work again, %d of them claimed and ran a new job", polled, trials, ran)
	}
}

type refuseRPC struct {
	distrofacev1connect.RunnerServiceClient
	err error
}

func (f *refuseRPC) UpdateTask(context.Context, *v1.UpdateTaskRequest) (*v1.UpdateTaskResponse, error) {
	return nil, f.err
}

func TestAuditOwnershipLossStopsJob(t *testing.T) {
	cases := []struct {
		name string
		code connect.Code
	}{
		{"job handed to another claim", connect.CodePermissionDenied},
		{"job row deleted by a full rerun", connect.CodeNotFound},
		{"runner deleted on the server", connect.CodeUnauthenticated},
	}
	for _, c := range cases {
		rpc := &refuseRPC{err: connect.NewError(c.code, "refused")}
		r := &Runner{client: &Client{rpc: rpc}, out: log.New(io.Discard, "", 0)}
		j := &job{r: r, task: &v1.Task{JobId: "job1"}, log: newLogStream(nil, "job1")}
		stopped := false
		j.cancelAct = func() { stopped = true }
		j.rep = newReporter(j)
		j.rep.sync(context.Background())
		if !j.cancelled.Load() || !stopped {
			t.Errorf("%s (%s): the runner keeps executing the job", c.name, c.code)
		}
	}
}

func TestAuditAttemptsShareWorkspace(t *testing.T) {
	r := auditRunner(t, &drainRPC{})
	id := uuid.New().String()
	first := newJob(r, &v1.Task{JobId: id, ClaimId: uuid.New().String()})
	second := newJob(r, &v1.Task{JobId: id, ClaimId: uuid.New().String()})
	if first.dir == second.dir {
		t.Errorf("attempt 1 and attempt 2 share the job directory %s", first.dir)
	}
	if first.containerPrefix() == second.containerPrefix() {
		t.Errorf("attempt 1 and attempt 2 share the container name prefix %s", first.containerPrefix())
	}
}

func TestAuditMaskSurvivesTimedFlush(t *testing.T) {
	const secret = "s3cr3t-token-value"
	l := newLogStream(nil, "job1")
	l.AddMask(secret)
	_, _ = l.Write([]byte("export TOKEN=s3cr3t-to"))
	shipped := string(l.take(true))
	_, _ = l.Write([]byte("ken-value\n"))
	shipped += string(l.take(true))
	if strings.Contains(shipped, secret) {
		t.Errorf("secret split by the one second flush reached the server unmasked: %q", shipped)
	}
}
