package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tunnelProvider struct {
	principal *tunnelPrincipal
	load      *backendConn
	ctx       context.Context
	out       chan *pb.TunnelFrame
}

type tunnelService struct {
	pool      backendPool
	providers map[*backendConn]*tunnelProvider
}

type tunnelAttachment struct{ stream pb.HarpService_TunnelServer }

type privateSession struct {
	ticket   string
	service  string
	provider *tunnelProvider
	ctx      context.Context
	cancel   context.CancelFunc
	attached chan *tunnelAttachment
	rejected chan struct{}
	done     chan struct{}
}

type privateTunnelHub struct {
	mu         sync.Mutex
	services   map[string]*tunnelService
	pending    map[string]*privateSession
	active     int
	publishers int
	bytes      atomic.Int64
}

func newPrivateTunnelHub() *privateTunnelHub {
	return &privateTunnelHub{services: map[string]*tunnelService{}, pending: map[string]*privateSession{}}
}

var privateTunnels = newPrivateTunnelHub()

func privateTunnelLimit() int {
	if config.PrivateTunnelMaxConnections > 0 {
		return config.PrivateTunnelMaxConnections
	}
	return 1024
}

func (h *privateTunnelHub) add(p *tunnelProvider) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.publishers >= privateTunnelLimit() {
		return status.Error(codes.ResourceExhausted, "private tunnel publisher limit reached")
	}
	name := p.principal.hello.Service
	s := h.services[name]
	if s == nil {
		s = &tunnelService{providers: map[*backendConn]*tunnelProvider{}}
		h.services[name] = s
	}
	s.providers[p.load] = p
	s.pool.conns = append(s.pool.conns, p.load)
	h.publishers++
	return nil
}

func (h *privateTunnelHub) remove(p *tunnelProvider) {
	p.load.failed.Store(true)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.services[p.principal.hello.Service]
	if s == nil {
		return
	}
	if _, ok := s.providers[p.load]; !ok {
		return
	}
	delete(s.providers, p.load)
	h.publishers--
	for i, c := range s.pool.conns {
		if c == p.load {
			s.pool.conns = append(s.pool.conns[:i], s.pool.conns[i+1:]...)
			break
		}
	}
	delete(s.pool.weightedCurrent, p.load)
	if len(s.providers) == 0 {
		delete(h.services, p.principal.hello.Service)
	}
}

func (h *privateTunnelHub) reserve(ctx context.Context, service string) (*privateSession, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active >= privateTunnelLimit() {
		return nil, status.Error(codes.ResourceExhausted, "private tunnel connection limit reached")
	}
	s := h.services[service]
	if s == nil {
		return nil, status.Error(codes.Unavailable, "private service offline")
	}
	load := selectBackendConnection(&s.pool)
	if load == nil {
		return nil, status.Error(codes.Unavailable, "private service has no available capacity")
	}
	p := s.providers[load]
	ctx, cancel := context.WithCancel(ctx)
	session := &privateSession{ticket: base64.RawURLEncoding.EncodeToString(raw), service: service, provider: p, ctx: ctx, cancel: cancel, attached: make(chan *tunnelAttachment, 1), rejected: make(chan struct{}, 1), done: make(chan struct{})}
	load.inflight.Add(1)
	h.active++
	h.pending[session.ticket] = session
	return session, nil
}

func (h *privateTunnelHub) release(s *privateSession) {
	s.cancel()
	close(s.done)
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pending, s.ticket)
	s.provider.load.inflight.Add(-1)
	h.active--
}

func (h *privateTunnelHub) claim(p *tunnelPrincipal) (*privateSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.pending[p.hello.Ticket]
	if s == nil || s.service != p.hello.Service || s.provider.principal.id != p.id || s.ctx.Err() != nil || s.provider.ctx.Err() != nil {
		return nil, status.Error(codes.PermissionDenied, "tunnel attachment unavailable")
	}
	delete(h.pending, p.hello.Ticket)
	return s, nil
}

func (h *privateTunnelHub) reject(p *tunnelProvider, ticket string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.pending[ticket]; s != nil && s.provider == p {
		select {
		case s.rejected <- struct{}{}:
		default:
		}
	}
}

func (s *harpService) Tunnel(stream pb.HarpService_TunnelServer) error {
	principal, err := authenticateTunnel(stream)
	if err != nil {
		return err
	}
	hub := privateTunnels
	switch principal.hello.Role {
	case pb.TunnelRole_TUNNEL_ROLE_PUBLISH:
		return hub.publish(stream, principal)
	case pb.TunnelRole_TUNNEL_ROLE_CONNECT:
		return hub.connect(stream, principal)
	case pb.TunnelRole_TUNNEL_ROLE_ATTACH:
		return hub.attach(stream, principal)
	default:
		return status.Error(codes.InvalidArgument, "invalid tunnel role")
	}
}

func (h *privateTunnelHub) publish(stream pb.HarpService_TunnelServer, principal *tunnelPrincipal) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	limit := int64(principal.hello.MaxConnections)
	if limit == 0 {
		limit = 100
	}
	if limit > int64(privateTunnelLimit()) {
		limit = int64(privateTunnelLimit())
	}
	p := &tunnelProvider{principal: principal, ctx: ctx, out: make(chan *pb.TunnelFrame, 16), load: &backendConn{weight: principal.hello.Weight, maxInflight: limit, connectedAt: time.Now()}}
	p.load.failed.Store(true)
	if err := h.add(p); err != nil {
		return err
	}
	defer h.remove(p)
	if err := stream.Send(pb.TunnelReadyFrame()); err != nil {
		return err
	}
	p.load.failed.Store(false)
	errors := make(chan error, 2)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-p.out:
				if err := stream.Send(frame); err != nil {
					errors <- err
					return
				}
			}
		}
	}()
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				errors <- err
				return
			}
			rejection := frame.GetOpen()
			if rejection == nil || rejection.Error == "" {
				errors <- status.Error(codes.InvalidArgument, "unexpected publisher control frame")
				return
			}
			h.reject(p, rejection.Ticket)
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errors:
			return err
		case <-ticker.C:
			if !tunnelAuthorized(principal.hello) {
				return status.Error(codes.PermissionDenied, "private publisher authorization revoked")
			}
		}
	}
}

func (h *privateTunnelHub) connect(stream pb.HarpService_TunnelServer, principal *tunnelPrincipal) error {
	s, err := h.reserve(stream.Context(), principal.hello.Service)
	if err != nil {
		return err
	}
	defer h.release(s)
	open := &pb.TunnelFrame{Payload: &pb.TunnelFrame_Open{Open: &pb.TunnelOpen{Ticket: s.ticket}}}
	select {
	case s.provider.out <- open:
	default:
		return status.Error(codes.ResourceExhausted, "publisher busy")
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	var attachment *tunnelAttachment
	select {
	case attachment = <-s.attached:
	case <-s.rejected:
		return status.Error(codes.Unavailable, "private target unavailable")
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.provider.ctx.Done():
		return status.Error(codes.Unavailable, "publisher disconnected")
	case <-timer.C:
		return status.Error(codes.DeadlineExceeded, "private target did not attach")
	}
	if err := stream.Send(pb.TunnelReadyFrame()); err != nil {
		return err
	}
	if err := attachment.stream.Send(pb.TunnelReadyFrame()); err != nil {
		return err
	}
	finished := make(chan error, 2)
	go func() { finished <- h.copyFrames(stream, attachment.stream) }()
	go func() { finished <- h.copyFrames(attachment.stream, stream) }()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for completed := 0; completed < 2; {
		select {
		case err := <-finished:
			if err != nil {
				return err
			}
			completed++
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-s.provider.ctx.Done():
			return status.Error(codes.Unavailable, "publisher disconnected")
		case <-ticker.C:
			if !tunnelAuthorized(principal.hello) {
				return status.Error(codes.PermissionDenied, "private client authorization revoked")
			}
		}
	}
	return nil
}

func (h *privateTunnelHub) attach(stream pb.HarpService_TunnelServer, principal *tunnelPrincipal) error {
	s, err := h.claim(principal)
	if err != nil {
		return err
	}
	s.attached <- &tunnelAttachment{stream: stream}
	select {
	case <-s.done:
		return nil
	case <-stream.Context().Done():
		s.cancel()
		return stream.Context().Err()
	}
}

func (h *privateTunnelHub) copyFrames(source, destination pb.HarpService_TunnelServer) error {
	for {
		frame, err := source.Recv()
		if err != nil {
			return err
		}
		switch payload := frame.Payload.(type) {
		case *pb.TunnelFrame_Data:
			if len(payload.Data) > pb.TunnelMaxChunkSize {
				return status.Error(codes.ResourceExhausted, "tunnel frame too large")
			}
			if err := destination.Send(frame); err != nil {
				return err
			}
			h.bytes.Add(int64(len(payload.Data)))
		case *pb.TunnelFrame_End:
			return destination.Send(frame)
		default:
			return status.Error(codes.InvalidArgument, "unexpected tunnel data frame")
		}
	}
}
