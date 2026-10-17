package harpserver

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func TestTunnelReadyFallbackPreferred(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	go server.Serve(lis)
	defer server.Stop()
	defer lis.Close()
	ready, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	idle, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	ready.Connect()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for state := ready.GetState(); state != connectivity.Ready; state = ready.GetState() {
		if !ready.WaitForStateChange(ctx, state) {
			t.Fatal("transport not ready")
		}
	}
	input := []*grpc.ClientConn{idle, ready}
	got := readyTunnelConnectionsFirst(input)
	if got[0] != ready || got[1] != idle || input[0] != idle {
		t.Fatal("fallback order or input mutated")
	}
}

func TestTunnelForwardWarmsTransportBeforeLocalConnection(t *testing.T) {
	relay, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	local, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	agent := &TunnelAgent{ProxyURL: relay.Addr().String(), TLS: &TLSOptions{}}
	go func() { done <- agent.Forward(ctx, local, TunnelForward{Service: "test", Key: "test"}) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("forwarder did not stop")
		}
	}()
	connection, err := relay.Accept()
	if err != nil {
		t.Fatalf("no proactive relay connection: %v", err)
	}
	connection.Close()
}

func TestPrivateForwardListenerSafety(t *testing.T) {
	for _, listen := range []string{"127.0.0.1:2222", "[::1]:2222", "localhost:2222"} {
		if err := validateForward(TunnelForward{Service: "ssh", Listen: listen}); err != nil {
			t.Fatal(err)
		}
	}
	for _, listen := range []string{":2222", "0.0.0.0:2222", "[::]:2222", "192.168.1.5:2222", "example.com:2222"} {
		if err := validateForward(TunnelForward{Service: "ssh", Listen: listen}); err == nil {
			t.Fatalf("accepted remote listener %s", listen)
		}
		if err := validateForward(TunnelForward{Service: "ssh", Listen: listen, AllowRemoteClients: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := validatePublication(TunnelPublication{Service: "../invalid", Target: "127.0.0.1:22"}); err == nil {
		t.Fatal("accepted invalid service")
	}
}
