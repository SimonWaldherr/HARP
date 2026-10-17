package harpserver

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
)

type leaseTestServer struct {
	pb.UnimplementedHarpServiceServer
	done           chan struct{}
	ignoreRenewals bool
}

func (s *leaseTestServer) Proxy(stream pb.HarpService_ProxyServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if hello := msg.GetServiceHello(); hello != nil {
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_ServiceHello{ServiceHello: hello}}); err != nil {
			return err
		}
		msg, err = stream.Recv()
		if err != nil {
			return err
		}
	}
	reg := msg.GetRegistration()
	if reg == nil || reg.ProtocolVersion != 1 {
		return nil
	}
	result := &pb.RegistrationResult{Routes: reg.Routes, ProtocolVersion: 1, Capabilities: pb.ServiceCapabilities(), LeaseId: "lease-test", LeaseSeconds: 3, Services: []*pb.Service{{Id: "svc-test", Version: 1, Route: reg.Routes[0], Mode: "http"}}}
	if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_RegistrationResult{RegistrationResult: result}}); err != nil {
		return err
	}
	for n := 0; ; {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if renewal := msg.GetLeaseRenewal(); renewal != nil {
			if s.ignoreRenewals {
				continue
			}
			if renewal.LeaseId != "lease-test" || renewal.Sequence != uint64(n+1) || !renewal.Ready {
				return nil
			}
			err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_LeaseResult{LeaseResult: &pb.LeaseResult{LeaseId: renewal.LeaseId, Sequence: renewal.Sequence, ExpiresAtUnixMillis: time.Now().Add(3 * time.Second).UnixMilli()}}})
			if err != nil {
				return err
			}
			n++
			if n == 2 {
				close(s.done)
				<-stream.Context().Done()
				return nil
			}
		}
	}
}

func TestSDKServiceLeaseRenewals(t *testing.T) {
	for _, kind := range []string{"helper", "handler", "missing-ack"} {
		t.Run(kind, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer(grpc.WaitForHandlers(true))
			defer srv.Stop()
			fixture := &leaseTestServer{done: make(chan struct{}), ignoreRenewals: kind == "missing-ack"}
			pb.RegisterHarpServiceServer(srv, fixture)
			go srv.Serve(lis)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			conn, err := newHarpClientConn(lis.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			options := &RegistrationOptions{LeaseSeconds: 3}
			var serve func(context.Context, *grpc.ClientConn) (time.Duration, error)
			if kind == "handler" {
				backend := &BackendServer{Route: "/api", Registration: options, Handler: http.NotFoundHandler()}
				serve = backend.serveConnection
			} else {
				h := &RemoteHelper{Registration: options}
				h.Register("/api", "api", func(*http.Request) (int, map[string]string, string) { return 200, nil, "ok" })
				serve = h.serveConnection
			}
			finished := make(chan error, 1)
			go func() { _, err := serve(ctx, conn); finished <- err }()
			if kind == "missing-ack" {
				select {
				case err := <-finished:
					if err == nil || ctx.Err() != nil {
						t.Fatalf("watchdog failed: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("lease watchdog did not cancel stream")
				}
			} else {
				select {
				case <-fixture.done:
					cancel()
					<-finished
				case err := <-finished:
					t.Fatalf("stream ended before renewals: %v", err)
				case <-ctx.Done():
					t.Fatal("renewals timed out")
				}
			}
		})
	}
}

func TestServiceProtocolNeverSilentlyDowngrades(t *testing.T) {
	if err := validateServiceResult(&pb.RegistrationResult{Routes: []*pb.Route{{Path: "/api"}}}, &RegistrationOptions{}); err == nil {
		t.Fatal("accepted legacy acknowledgement")
	}
	options := &RegistrationOptions{DrainFile: filepath.Join(t.TempDir(), "drain")}
	if !options.state().Ready || options.state().Draining {
		t.Fatal("unexpected initial state")
	}
	if err := os.WriteFile(options.DrainFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if !options.state().Draining {
		t.Fatal("drain file ignored")
	}
}

func TestServiceResultRejectsMissingDescriptors(t *testing.T) {
	options := &RegistrationOptions{}
	if err := validateServiceResult(nil, options); err == nil {
		t.Fatal("accepted missing registration result")
	}
	result := &pb.RegistrationResult{
		ProtocolVersion: pb.ServiceProtocolVersion, Capabilities: pb.ServiceCapabilities(),
		LeaseId: "lease-test", LeaseSeconds: 30,
		Routes: []*pb.Route{{Path: "/api"}}, Services: []*pb.Service{nil},
	}
	if err := validateServiceResult(result, options); err == nil {
		t.Fatal("accepted nil service descriptor")
	}
	result.Services[0] = &pb.Service{Id: "svc-test", Version: pb.ServiceProtocolVersion, Mode: "http"}
	if err := validateServiceResult(result, options); err == nil {
		t.Fatal("accepted service descriptor without a route")
	}
}
