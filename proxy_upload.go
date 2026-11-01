package main

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type pendingUpload struct {
	credits      chan struct{}
	done         chan struct{}
	result       chan error
	body         io.ReadCloser
	conn         *backendConn
	once         sync.Once
	finishedRead atomic.Bool
	interrupt    func() error
}

func (u *pendingUpload) cancel() {
	u.once.Do(func() {
		close(u.done)
		if !u.finishedRead.Load() && u.interrupt != nil {
			_ = u.interrupt()
		}
		// Closing a server request body unblocks a concurrent Read. Do not make
		// the shared backend receiver wait on a slow client connection.
		go u.body.Close()
	})
}

func (u *pendingUpload) credit() {
	select {
	case u.credits <- struct{}{}:
	case <-u.done:
	default:
		u.cancel()
	}
}

func (u *pendingUpload) run(conn *backendConn, req *http.Request, id string, max int64) {
	var total int64
	var result error
	defer func() { u.result <- result }()
	declared := make(map[string]struct{}, len(req.Trailer))
	for name := range req.Trailer {
		declared[http.CanonicalHeaderKey(name)] = struct{}{}
	}
	buf := make([]byte, 32<<10)
	for {
		select {
		case <-u.credits:
		case <-u.done:
			return
		}
		n, err := u.body.Read(buf)
		select {
		case <-u.done:
			return
		default:
		}
		if n > 0 {
			total += int64(n)
		}
		if max > 0 && total > max {
			result = errRequestBodyTooLarge
			_ = sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, Error: "request body too large"}}})
			return
		}
		if err != nil && (!errors.Is(err, io.EOF) || (req.ContentLength >= 0 && total != req.ContentLength)) {
			result = err
			if errors.Is(err, io.EOF) {
				result = io.ErrUnexpectedEOF
			}
			_ = sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, Error: "request body read failed"}}})
			return
		}
		if n > 0 {
			if sendErr := sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, Data: buf[:n]}}}); sendErr != nil {
				result = sendErr
				return
			}
			// Readers are permitted to return data and EOF together. The next
			// credit carries the terminal frame, preserving one frame per credit.
			if err == nil {
				continue
			}
			select {
			case <-u.credits:
			case <-u.done:
				return
			}
		}
		select {
		case <-u.done:
			return
		default:
		}
		if errors.Is(err, io.EOF) && (req.ContentLength < 0 || total == req.ContentLength) {
			for name := range req.Trailer {
				if _, ok := declared[http.CanonicalHeaderKey(name)]; !ok {
					result = errors.New("undeclared request trailer on streamed upload")
					_ = sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, Error: result.Error()}}})
					return
				}
			}
			u.finishedRead.Store(true)
			err = sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, End: true, Trailers: pb.HeaderValuesFromHTTP(req.Trailer)}}})
		} else {
			if err == nil {
				err = io.ErrNoProgress
			}
			_ = sendBackendMessage(conn, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpUpload{HttpUpload: &pb.HTTPUpload{RequestId: id, Error: "request body read failed"}}})
		}
		result = err
		return
	}
}

func streamingUploadDeadline(w http.ResponseWriter, timeout time.Duration) (func() error, bool) {
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, false
	}
	return func() error { return controller.SetReadDeadline(time.Now()) }, true
}
