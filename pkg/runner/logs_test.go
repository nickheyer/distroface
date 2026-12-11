package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"github.com/nickheyer/distroface/pkg/proto/distroface/v1/distrofacev1connect"
)

// Append only fake, the embedded interface answers nothing else
type fakeLogRPC struct {
	distrofacev1connect.RunnerServiceClient
	fail  error
	got   []string
	index int
}

func (f *fakeLogRPC) AppendTaskLog(_ context.Context, req *v1.AppendTaskLogRequest) (*v1.AppendTaskLogResponse, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	if int(req.Index) != f.index {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "bad index")
	}
	f.got = append(f.got, string(req.Data))
	f.index++
	return &v1.AppendTaskLogResponse{NextIndex: int32(f.index)}, nil
}

func TestLogStreamKeepsChunkAfterTransientFailure(t *testing.T) {
	rpc := &fakeLogRPC{fail: connect.NewError(connect.CodeUnavailable, errors.New("down").Error())}
	l := newLogStream(&Client{rpc: rpc}, "job1")
	l.Line("first line")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	l.flush(cancelled, true)
	if l.failed == nil || l.dead {
		t.Fatalf("failed = %v dead = %v", l.failed, l.dead)
	}
	l.Line("second line")
	rpc.fail = nil
	l.flush(context.Background(), true)
	if strings.Join(rpc.got, "") != "first line\nsecond line\n" {
		t.Fatalf("server got %q", rpc.got)
	}
	if l.buf.Len() != 0 {
		t.Fatalf("buffer still holds %q", l.buf.String())
	}
}

func TestLogStreamDropsAfterPermanentFailure(t *testing.T) {
	rpc := &fakeLogRPC{fail: connect.NewError(connect.CodePermissionDenied, "no")}
	l := newLogStream(&Client{rpc: rpc}, "job1")
	l.Line("gone")
	l.flush(context.Background(), true)
	if !l.dead || l.buf.Len() != 0 {
		t.Fatalf("dead = %v buffered = %q", l.dead, l.buf.String())
	}
}

func TestLogStreamShipsProgressLive(t *testing.T) {
	l := newLogStream(nil, "job1")
	l.AddMask("s3cr3t-token-value")
	_, _ = l.Write([]byte("downloading 10%"))
	if got := string(l.take(true)); got != "downloading 10%" {
		t.Fatalf("shipped %q", got)
	}
	_, _ = l.Write([]byte(" then s3c"))
	if got := string(l.take(true)); got != " then " {
		t.Fatalf("shipped %q", got)
	}
	if string(l.partial) != "s3c" {
		t.Fatalf("held %q", l.partial)
	}
}

func TestLogStreamCutAvoidsWholeMask(t *testing.T) {
	l := newLogStream(nil, "job1")
	l.AddMask("abcdef")
	l.AddMask("efgh")
	_, _ = l.Write([]byte("xabcdefg"))
	shipped := string(l.take(true))
	_, _ = l.Write([]byte("h\n"))
	shipped += string(l.take(true))
	if shipped != "x***gh\n" {
		t.Fatalf("shipped %q", shipped)
	}
}

func TestLogStreamMasksEncodedSplit(t *testing.T) {
	const secret = "pa ss/word"
	l := newLogStream(nil, "job1")
	l.AddMask(secret)
	enc := uriEscape(secret)
	_, _ = l.Write([]byte("url " + enc[:5]))
	shipped := string(l.take(true))
	_, _ = l.Write([]byte(enc[5:] + "\n"))
	shipped += string(l.take(true))
	if strings.Contains(shipped, enc[:5]) || shipped != "url ***\n" {
		t.Fatalf("shipped %q", shipped)
	}
}

func TestLogStreamBoundsPartialLine(t *testing.T) {
	l := newLogStream(nil, "job1")
	l.AddMask("s3cr3t-token-value")
	_, _ = l.Write([]byte(strings.Repeat("x", logFlushBytes) + "s3cr3t"))
	if len(l.partial) != len("s3cr3t") || l.buf.Len() != logFlushBytes {
		t.Fatalf("held %d buffered %d", len(l.partial), l.buf.Len())
	}
}

func TestLogStreamCloseShipsHeldTail(t *testing.T) {
	rpc := &fakeLogRPC{}
	l := newLogStream(&Client{rpc: rpc}, "job1")
	l.AddMask("s3cr3t-token-value")
	l.Start(context.Background())
	_, _ = l.Write([]byte("end s3c"))
	if err := l.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(rpc.got, "") != "end s3c" {
		t.Fatalf("server got %q", rpc.got)
	}
}
