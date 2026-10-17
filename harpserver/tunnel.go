package harpserver

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

type TunnelPublication struct {
	Service        string `json:"service"`
	Target         string `json:"target"`
	Key            string `json:"key,omitempty"`
	Weight         uint32 `json:"weight,omitempty"`
	MaxConnections uint32 `json:"maxConnections,omitempty"`
}

type TunnelForward struct {
	Service            string `json:"service"`
	Listen             string `json:"listen"`
	Key                string `json:"key,omitempty"`
	MaxConnections     uint32 `json:"maxConnections,omitempty"`
	AllowRemoteClients bool   `json:"allowRemoteClients,omitempty"`
}

// TunnelAgent bridges fixed local TCP targets through a public HARP relay.
// Relay TLS is mandatory; application TLS/SSH can run unchanged inside the tunnel.
type TunnelAgent struct {
	ProxyURL          string              `json:"proxyURL"`
	ProxyURLs         []string            `json:"proxyURLs,omitempty"`
	TLS               *TLSOptions         `json:"tls"`
	Identity          *IdentityOptions    `json:"identity,omitempty"`
	PublishServices   []TunnelPublication `json:"publish,omitempty"`
	ConnectServices   []TunnelForward     `json:"connect,omitempty"`
	ReconnectInterval time.Duration       `json:"-"`
}

func (a *TunnelAgent) validate() error {
	if a.ProxyURL == "" {
		return errors.New("proxyURL is required")
	}
	if a.TLS == nil {
		return errors.New("private tunnels require verified TLS (set tls to an empty object for system roots)")
	}
	if a.Identity != nil {
		if a.Identity.EnrollmentTokenFile != "" {
			return errors.New("approve the tunnel node public key before connecting; enrollment is not supported on this RPC")
		}
		if _, err := pb.LoadIdentity(a.Identity.PrivateKeyFile); err != nil {
			return err
		}
	}
	return nil
}

func validatePublication(p TunnelPublication) error {
	if !pb.ValidTunnelService(p.Service) {
		return errors.New("invalid private service name")
	}
	if _, _, err := net.SplitHostPort(p.Target); err != nil {
		return fmt.Errorf("invalid tunnel target: %w", err)
	}
	if p.Weight > 1000 || p.MaxConnections > 10000 {
		return errors.New("tunnel publication exceeds weight/connection bounds")
	}
	return nil
}

func validateForward(f TunnelForward) error {
	if !pb.ValidTunnelService(f.Service) || f.MaxConnections > 10000 {
		return errors.New("invalid tunnel forward")
	}
	host, _, err := net.SplitHostPort(f.Listen)
	if err != nil {
		return err
	}
	ip, _ := netip.ParseAddr(host)
	if !f.AllowRemoteClients && host != "localhost" && !ip.IsLoopback() {
		return errors.New("forward listeners must be loopback unless allowRemoteClients is explicitly enabled")
	}
	return nil
}

// Serve runs all configured publications and local forwarding listeners.
func (a *TunnelAgent) Serve(ctx context.Context) error {
	if err := a.validate(); err != nil {
		return err
	}
	if len(a.PublishServices)+len(a.ConnectServices) == 0 {
		return errors.New("configure at least one publish or connect service")
	}
	for _, p := range a.PublishServices {
		if err := validatePublication(p); err != nil {
			return err
		}
		if a.Identity == nil && p.Key == "" {
			return errors.New("publisher key or identity required")
		}
	}
	for _, f := range a.ConnectServices {
		if err := validateForward(f); err != nil {
			return err
		}
		if a.Identity == nil && f.Key == "" {
			return errors.New("connector key or identity required")
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listeners := []net.Listener{}
	defer func() {
		for _, lis := range listeners {
			lis.Close()
		}
	}()
	for _, f := range a.ConnectServices {
		lis, err := net.Listen("tcp", f.Listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, lis)
		log.Printf("Private service %s listening on %s", f.Service, lis.Addr())
	}
	done := make(chan error, len(a.PublishServices)+len(a.ConnectServices))
	var wg sync.WaitGroup
	launch := func(fn func() error) { wg.Add(1); go func() { defer wg.Done(); done <- fn() }() }
	for _, p := range a.PublishServices {
		launch(func() error { return a.Publish(ctx, p) })
	}
	for i, f := range a.ConnectServices {
		lis := listeners[i]
		launch(func() error { return a.Forward(ctx, lis, f) })
	}
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	cancel()
	for _, lis := range listeners {
		lis.Close()
	}
	wg.Wait()
	return err
}

func (a *TunnelAgent) Publish(ctx context.Context, p TunnelPublication) error {
	if err := a.validate(); err != nil {
		return err
	}
	if err := validatePublication(p); err != nil {
		return err
	}
	if a.Identity == nil && p.Key == "" {
		return errors.New("publisher key or identity required")
	}
	return serveWithFailover(ctx, a.ProxyURL, a.ProxyURLs, a.TLS, a.Identity, a.ReconnectInterval, true, func(ctx context.Context, conn *grpc.ClientConn) (time.Duration, error) {
		return a.servePublisher(ctx, conn, p)
	})
}

func (a *TunnelAgent) servePublisher(ctx context.Context, conn *grpc.ClientConn, p TunnelPublication) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	hello := &pb.TunnelHello{Version: pb.TunnelVersion, Role: pb.TunnelRole_TUNNEL_ROLE_PUBLISH, Service: p.Service, Key: p.Key, Weight: p.Weight, MaxConnections: p.MaxConnections}
	stream, closeStream, err := a.openTunnel(ctx, conn, hello)
	if err != nil {
		return 0, err
	}
	defer closeStream()
	started := time.Now()
	log.Printf("Private service %s published", p.Service)
	var sendMu sync.Mutex
	var workers sync.WaitGroup
	defer func() { cancel(); closeStream(); workers.Wait() }()
	limit := p.MaxConnections
	if limit == 0 {
		limit = 100
	}
	slots := make(chan struct{}, int(limit))
	reject := func(ticket string) {
		sendMu.Lock()
		defer sendMu.Unlock()
		_ = stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Open{Open: &pb.TunnelOpen{Ticket: ticket, Error: "target unavailable"}}})
	}
	for {
		frame, err := stream.Recv()
		if err != nil {
			return time.Since(started), err
		}
		open := frame.GetOpen()
		if open == nil || open.Ticket == "" || open.Error != "" {
			return time.Since(started), errors.New("unexpected publisher control message")
		}
		select {
		case slots <- struct{}{}:
		default:
			reject(open.Ticket)
			continue
		}
		workers.Add(1)
		go func(ticket string) {
			defer workers.Done()
			defer func() { <-slots }()
			if err := a.attachTarget(ctx, conn, p, ticket); err != nil {
				reject(ticket)
			}
		}(open.Ticket)
	}
}

func (a *TunnelAgent) attachTarget(ctx context.Context, conn *grpc.ClientConn, p TunnelPublication, ticket string) error {
	target, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", p.Target)
	if err != nil {
		return err
	}
	defer target.Close()
	hello := &pb.TunnelHello{Version: pb.TunnelVersion, Role: pb.TunnelRole_TUNNEL_ROLE_ATTACH, Service: p.Service, Key: p.Key, Ticket: ticket}
	stream, closeStream, err := a.openTunnel(ctx, conn, hello)
	if err != nil {
		return err
	}
	defer closeStream()
	return bridgeTunnelSocket(ctx, target, stream)
}

// Forward owns the listener and closes it and active tunnels when ctx ends.
func (a *TunnelAgent) Forward(ctx context.Context, listener net.Listener, f TunnelForward) error {
	defer listener.Close()
	if err := a.validate(); err != nil {
		return err
	}
	f.Listen = listener.Addr().String()
	if err := validateForward(f); err != nil {
		return err
	}
	if a.Identity == nil && f.Key == "" {
		return errors.New("connector key or identity required")
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	connections := []*grpc.ClientConn{}
	defer func() {
		cancel()
		listener.Close()
		for _, conn := range connections {
			conn.Close()
		}
		workers.Wait()
	}()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	for _, target := range append([]string{a.ProxyURL}, a.ProxyURLs...) {
		conn, err := newHarpClientConn(target, a.ReconnectInterval, a.TLS)
		if err != nil {
			return err
		}
		connections = append(connections, conn)
		// Warm transport/TLS before the first local accept, including fallbacks.
		// This sends no tunnel credentials or application bytes.
		conn.Connect()
	}
	limit := f.MaxConnections
	if limit == 0 {
		limit = 100
	}
	slots := make(chan struct{}, int(limit))
	for {
		local, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			local.Close()
			return ctx.Err()
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer local.Close()
			defer func() { <-slots }()
			for _, conn := range readyTunnelConnectionsFirst(connections) {
				hello := &pb.TunnelHello{Version: pb.TunnelVersion, Role: pb.TunnelRole_TUNNEL_ROLE_CONNECT, Service: f.Service, Key: f.Key}
				stream, closeStream, err := a.openTunnel(ctx, conn, hello)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				_ = bridgeTunnelSocket(ctx, local, stream)
				closeStream()
				return // Never replay application bytes on another relay.
			}
			log.Printf("Private service %s could not be reached", f.Service)
		}()
	}
}

// Preserve configured order within each group. An already established fallback
// should not wait behind an unreachable primary's 30-second tunnel handshake.
// This only selects transports: application streams are still tried sequentially.
func readyTunnelConnectionsFirst(conns []*grpc.ClientConn) []*grpc.ClientConn {
	ordered := make([]*grpc.ClientConn, 0, len(conns))
	var waiting []*grpc.ClientConn
	for _, conn := range conns {
		if conn.GetState() == connectivity.Ready {
			ordered = append(ordered, conn)
		} else {
			waiting = append(waiting, conn)
		}
	}
	return append(ordered, waiting...)
}

func (a *TunnelAgent) openTunnel(ctx context.Context, conn *grpc.ClientConn, hello *pb.TunnelHello) (pb.HarpService_TunnelClient, context.CancelFunc, error) {
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(30*time.Second, cancel)
	defer timer.Stop()
	success := false
	defer func() {
		if !success {
			cancel()
		}
	}()
	stream, err := pb.NewHarpServiceClient(conn).Tunnel(ctx, grpc.WaitForReady(true))
	if err != nil {
		return nil, nil, err
	}
	var key ed25519.PrivateKey
	if a.Identity != nil {
		key, err = pb.LoadIdentity(a.Identity.PrivateKeyFile)
		if err != nil {
			return nil, nil, err
		}
		hello.Key = ""
		hello.PublicKey = key.Public().(ed25519.PublicKey)
		hello.NodeId = a.Identity.NodeID
		if hello.NodeId == "" {
			hello.NodeId = pb.NodeID(hello.PublicKey)
		}
	}
	if err := stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Hello{Hello: hello}}); err != nil {
		return nil, nil, err
	}
	frame, err := stream.Recv()
	if err != nil {
		return nil, nil, err
	}
	if key != nil {
		challenge := frame.GetChallenge()
		if challenge == nil {
			return nil, nil, errors.New("missing private tunnel challenge")
		}
		payload, err := pb.TunnelSigningPayload(hello, challenge.Nonce)
		if err != nil {
			return nil, nil, err
		}
		hello.Signature = ed25519.Sign(key, payload)
		if err := stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Hello{Hello: hello}}); err != nil {
			return nil, nil, err
		}
		frame, err = stream.Recv()
		if err != nil {
			return nil, nil, err
		}
	}
	if frame.GetReady().GetVersion() != pb.TunnelVersion {
		return nil, nil, errors.New("relay did not acknowledge private tunnel")
	}
	success = true
	return stream, cancel, nil
}

// One gRPC stream per TCP socket provides independent flow control and half-close.
func bridgeTunnelSocket(ctx context.Context, socket net.Conn, stream pb.HarpService_TunnelClient) error {
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	defer socket.Close()
	finished := make(chan error, 2)
	go func() {
		buf := make([]byte, pb.TunnelChunkSize)
		for {
			n, err := socket.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Data{Data: append([]byte(nil), buf[:n]...)}}); sendErr != nil {
					finished <- sendErr
					return
				}
			}
			if err == io.EOF {
				err = stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_End{End: &pb.TunnelEnd{}}})
				if err == nil {
					err = stream.CloseSend()
				}
				finished <- err
				return
			}
			if err != nil {
				finished <- err
				return
			}
		}
	}()
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				finished <- err
				return
			}
			switch payload := frame.Payload.(type) {
			case *pb.TunnelFrame_Data:
				if len(payload.Data) > pb.TunnelMaxChunkSize {
					finished <- errors.New("oversized tunnel frame")
					return
				}
				if _, err := socket.Write(payload.Data); err != nil {
					finished <- err
					return
				}
			case *pb.TunnelFrame_End:
				if half, ok := socket.(interface{ CloseWrite() error }); ok {
					finished <- half.CloseWrite()
				} else {
					finished <- errors.New("TCP half-close unavailable")
				}
				return
			default:
				finished <- errors.New("unexpected tunnel data frame")
				return
			}
		}
	}()
	for completed := 0; completed < 2; {
		select {
		case err := <-finished:
			if err != nil {
				return err
			}
			completed++
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Send only queues data in gRPC. Wait for the relay to finish both
	// directions before canceling this RPC, otherwise buffered bytes are lost.
	_, err := stream.Recv()
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return errors.New("unexpected frame after tunnel half-close")
	}
	return err
}
