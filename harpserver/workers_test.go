package harpserver

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func waitForWorkers(t *testing.T, workers *requestWorkers) {
	t.Helper()
	done := make(chan struct{})
	go func() { workers.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("workers did not stop")
	}
}

func TestWorkerOptions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		options         *WorkerOptions
		count, capacity int
		invalid         bool
	}{
		{name: "legacy"},
		{name: "defaults", options: &WorkerOptions{}, count: 64, capacity: 64},
		{name: "bounded", options: &WorkerOptions{Count: 2, QueueSize: 3}, count: 2, capacity: 5},
		{name: "negative workers", options: &WorkerOptions{Count: -1}, invalid: true},
		{name: "negative queue", options: &WorkerOptions{QueueSize: -1}, invalid: true},
		{name: "overflow", options: &WorkerOptions{Count: int(^uint(0) >> 1), QueueSize: 1}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, capacity, err := tc.options.limits()
			if (err != nil) != tc.invalid || (err == nil && (count != tc.count || capacity != tc.capacity)) {
				t.Fatalf("got (%d, %d, %v), want (%d, %d), invalid=%v", count, capacity, err, tc.count, tc.capacity, tc.invalid)
			}
		})
	}
}

func TestWorkerCapacityAndReuse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	started := make(chan string, 3)
	finished := make(chan string, 3)
	var active atomic.Int64
	workers := newRequestWorkers(ctx, 2, 3, func(req *pb.HTTPRequest) {
		if got := active.Add(1); got > 2 {
			t.Errorf("active handlers exceeded worker limit: %d", got)
		}
		started <- req.RequestId
		<-release
		active.Add(-1)
		finished <- req.RequestId
	})
	t.Cleanup(func() { cancel(); unblock(); workers.close(); waitForWorkers(t, workers) })
	for _, id := range []string{"first", "second"} {
		if !workers.dispatch(&pb.HTTPRequest{RequestId: id}) {
			t.Fatal("available capacity rejected")
		}
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not start")
		}
	}
	if !workers.dispatch(&pb.HTTPRequest{RequestId: "queued"}) {
		t.Fatal("available queue slot rejected")
	}
	if workers.dispatch(&pb.HTTPRequest{RequestId: "excess"}) {
		t.Fatal("accepted request beyond the combined worker and queue limit")
	}
	unblock()
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		select {
		case id := <-finished:
			seen[id] = true
		case <-time.After(5 * time.Second):
			t.Fatal("accepted request did not finish")
		}
	}
	if len(seen) != 3 || seen["excess"] {
		t.Fatalf("unexpected completed requests: %v", seen)
	}
}

func TestWorkersDropQueueOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 3)
	var handled atomic.Int64
	workers := newRequestWorkers(ctx, 1, 3, func(*pb.HTTPRequest) {
		handled.Add(1)
		started <- struct{}{}
		<-ctx.Done()
	})
	t.Cleanup(func() { cancel(); workers.close(); waitForWorkers(t, workers) })
	if !workers.dispatch(&pb.HTTPRequest{}) {
		t.Fatal("first request rejected")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not start")
	}
	for i := 0; i < 2; i++ {
		if !workers.dispatch(&pb.HTTPRequest{BodyBytes: make([]byte, 1024)}) {
			t.Fatal("queue slot rejected")
		}
	}
	cancel()
	workers.close()
	waitForWorkers(t, workers)
	if handled.Load() != 1 || len(workers.jobs) != 0 || len(workers.slots) != 0 {
		t.Fatalf("cancelled work retained or executed: handled=%d queued=%d slots=%d", handled.Load(), len(workers.jobs), len(workers.slots))
	}
	if workers.dispatch(&pb.HTTPRequest{}) {
		t.Fatal("cancelled pool accepted more work")
	}
}

func TestWorkerOverloadResponse(t *testing.T) {
	stream := &stubProxyClient{}
	if err := rejectWorkerRequest(stream, &pb.HTTPRequest{RequestId: "overload"}, &sync.Mutex{}); err != nil {
		t.Fatal(err)
	}
	response := stream.sent.GetHttpResponse()
	if response.RequestId != "overload" || response.Status != http.StatusServiceUnavailable || response.Headers["Cache-Control"] != "no-store" {
		t.Fatalf("unexpected overload response: %v", response)
	}
}
