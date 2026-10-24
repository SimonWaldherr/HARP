package harpserver

import (
	"context"
	"errors"
	"net/http"
	"sync"

	pb "github.com/SimonWaldherr/HARP/harp"
)

// WorkerOptions opts into a bounded request pool. Nil preserves one goroutine
// per request. Long-lived streaming and WebSocket handlers also occupy workers.
type WorkerOptions struct {
	// Count defaults to 64 when options are present.
	Count int `json:"count,omitempty"`
	// QueueSize is the additional backlog beyond Count active handlers.
	QueueSize int `json:"queueSize,omitempty"`
}

func (o *WorkerOptions) limits() (count, capacity int, err error) {
	if o == nil {
		return 0, 0, nil
	}
	count = o.Count
	if count == 0 {
		count = 64
	}
	if count < 0 || o.QueueSize < 0 || o.QueueSize > int(^uint(0)>>1)-count {
		return 0, 0, errors.New("workers.count and workers.queueSize must be nonnegative and their sum must fit in an int")
	}
	return count, count + o.QueueSize, nil
}

type requestWorkers struct {
	ctx    context.Context
	cancel context.CancelFunc
	handle func(*pb.HTTPRequest)
	jobs   chan *pb.HTTPRequest
	slots  chan struct{}
	wg     sync.WaitGroup
}

func newRequestWorkers(ctx context.Context, count, capacity int, handle func(*pb.HTTPRequest)) *requestWorkers {
	ctx, cancel := context.WithCancel(ctx)
	p := &requestWorkers{ctx: ctx, cancel: cancel, handle: handle}
	if count == 0 {
		return p
	}
	// Slots count running and queued requests together. Buffering the entire
	// capacity accepts work even before newly started workers begin receiving.
	p.jobs = make(chan *pb.HTTPRequest, capacity)
	p.slots = make(chan struct{}, capacity)
	p.wg.Add(count)
	for i := 0; i < count; i++ {
		go p.run()
	}
	return p
}

func (p *requestWorkers) run() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case req := <-p.jobs:
			if p.ctx.Err() == nil {
				p.handle(req)
			}
			<-p.slots
		}
	}
}

// dispatch and close are called by the stream receive loop. Admission never
// waits for a worker, leaving the loop available for lease and WebSocket frames.
func (p *requestWorkers) dispatch(req *pb.HTTPRequest) bool {
	if p.ctx.Err() != nil {
		return false
	}
	if p.jobs == nil {
		go p.handle(req)
		return true
	}
	select {
	case p.slots <- struct{}{}:
		p.jobs <- req
		return true
	default:
		return false
	}
}

func (p *requestWorkers) close() {
	p.cancel()
	for {
		select {
		case <-p.jobs:
			<-p.slots
		default:
			return
		}
	}
}

func rejectWorkerRequest(stream pb.HarpService_ProxyClient, req *pb.HTTPRequest, sendMu *sync.Mutex) error {
	const body = "backend request capacity exhausted\n"
	response := &pb.HTTPResponse{
		RequestId: req.RequestId, Status: http.StatusServiceUnavailable,
		Headers: map[string]string{"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store"},
		Body:    body, BodyBytes: []byte(body),
	}
	sendMu.Lock()
	defer sendMu.Unlock()
	return stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_HttpResponse{HttpResponse: response}})
}
