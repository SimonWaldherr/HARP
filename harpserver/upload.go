package harpserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	pb "github.com/SimonWaldherr/HARP/harp"
	"golang.org/x/net/http/httpguts"
)

// uploadManager demultiplexes frames without ever blocking the shared receiver.
// Each reader requests exactly one frame when it needs more data.
type uploadManager struct {
	mu      sync.Mutex
	readers map[string]*uploadReader
	ctx     context.Context
	send    func(*pb.HTTPUploadControl) error
}

func newUploadManager(ctx context.Context, send func(*pb.HTTPUploadControl) error) *uploadManager {
	return &uploadManager{ctx: ctx, send: send, readers: make(map[string]*uploadReader)}
}

func (m *uploadManager) register(id string) *uploadReader {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" || m.readers[id] != nil {
		return nil
	}
	r := &uploadReader{manager: m, id: id, frames: make(chan *pb.HTTPUpload, 1), done: make(chan struct{}), trailers: make(http.Header)}
	m.readers[id] = r
	return r
}

func (m *uploadManager) get(id string) *uploadReader {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readers[id]
}

func (m *uploadManager) deliver(frame *pb.HTTPUpload) {
	r := m.get(frame.RequestId)
	if r == nil {
		return
	}
	select {
	case r.frames <- frame:
	case <-r.done:
	default:
		r.stop() // A peer exceeded the one-frame credit.
	}
}

func (m *uploadManager) close() {
	m.mu.Lock()
	readers := m.readers
	m.readers = make(map[string]*uploadReader)
	m.mu.Unlock()
	for _, r := range readers {
		r.stop()
	}
}

type uploadReader struct {
	manager   *uploadManager
	id        string
	frames    chan *pb.HTTPUpload
	done      chan struct{}
	once      sync.Once
	closeOnce sync.Once
	closeErr  error
	mu        sync.Mutex
	buffer    []byte
	ended     bool
	readErr   error
	trailers  http.Header
}

func (r *uploadReader) declareTrailers(headers []*pb.HTTPHeader) {
	for _, header := range headers {
		if header == nil {
			continue
		}
		name := http.CanonicalHeaderKey(header.Name)
		if httpguts.ValidHeaderFieldName(name) && httpguts.ValidTrailerHeader(name) {
			r.trailers[name] = nil
		}
	}
}

func (r *uploadReader) stop() { r.once.Do(func() { close(r.done) }) }

func (r *uploadReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buffer) > 0 {
		n := copy(p, r.buffer)
		r.buffer = r.buffer[n:]
		return n, nil
	}
	if r.readErr != nil {
		return 0, r.readErr
	}
	if r.ended {
		return 0, io.EOF
	}
	select {
	case <-r.done:
		return 0, io.ErrClosedPipe
	default:
	}
	if err := r.manager.send(&pb.HTTPUploadControl{RequestId: r.id}); err != nil {
		r.readErr = err
		return 0, err
	}
	select {
	case frame := <-r.frames:
		if frame.Error != "" {
			r.readErr = errors.New(frame.Error)
			return 0, r.readErr
		}
		if frame.End {
			for name, values := range validTrailers(pb.HTTPHeaderFromProto(nil, frame.Trailers)) {
				r.trailers[name] = values
			}
			r.ended = true
			return 0, io.EOF
		}
		if len(frame.Data) == 0 || len(frame.Data) > 32<<10 {
			r.readErr = errors.New("invalid upload frame")
			return 0, r.readErr
		}
		n := copy(p, frame.Data)
		r.buffer = frame.Data[n:]
		return n, nil
	case <-r.done:
		return 0, io.ErrClosedPipe
	case <-r.manager.ctx.Done():
		return 0, r.manager.ctx.Err()
	}
}

func (r *uploadReader) Close() error {
	r.closeOnce.Do(func() {
		r.stop()
		r.manager.mu.Lock()
		if r.manager.readers[r.id] == r {
			delete(r.manager.readers, r.id)
		}
		r.manager.mu.Unlock()
		r.closeErr = r.manager.send(&pb.HTTPUploadControl{RequestId: r.id, Cancel: true})
	})
	return r.closeErr
}
