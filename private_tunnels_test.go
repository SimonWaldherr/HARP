package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/SimonWaldherr/HARP/harpserver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

func privateRelayFixture(t testing.TB, cfg Config) (string, *harpserver.TLSOptions, *grpc.ClientConn) {
	t.Helper()
	oldConfig, oldHub := config, privateTunnels
	config = cfg
	config.EnablePrivateTunnels = true
	privateTunnels = newPrivateTunnelHub()
	t.Cleanup(func() { config, privateTunnels = oldConfig, oldHub })
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"relay.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "relay.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})), grpc.WaitForHandlers(true))
	pb.RegisterHarpServiceServer(srv, &harpService{})
	go srv.Serve(lis)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, ServerName: "relay.test", MinVersion: tls.VersionTLS12})))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); srv.Stop(); lis.Close() })
	return lis.Addr().String(), &harpserver.TLSOptions{CAFile: caFile, ServerName: "relay.test"}, conn
}

func privateTarget(t testing.TB, handler func(net.Conn)) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	connections := map[net.Conn]bool{}
	stopped := false
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if stopped {
				mu.Unlock()
				c.Close()
				return
			}
			connections[c] = true
			wg.Add(1)
			mu.Unlock()
			go func() {
				defer wg.Done()
				defer c.Close()
				defer func() { mu.Lock(); delete(connections, c); mu.Unlock() }()
				handler(c)
			}()
		}
	}()
	t.Cleanup(func() {
		lis.Close()
		mu.Lock()
		stopped = true
		for c := range connections {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return lis.Addr().String()
}

func runTunnelPublisher(t testing.TB, a *harpserver.TunnelAgent, p harpserver.TunnelPublication) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Publish(ctx, p) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("publisher did not stop")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		privateTunnels.mu.Lock()
		svc := privateTunnels.services[p.Service]
		ready := false
		if svc != nil {
			for _, c := range svc.pool.conns {
				ready = ready || c.selectable(time.Now())
			}
		}
		privateTunnels.mu.Unlock()
		if ready {
			return cancel
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("publisher failed: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("publisher did not become ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func runTunnelForward(t testing.TB, a *harpserver.TunnelAgent, service, key string) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Forward(ctx, lis, harpserver.TunnelForward{Service: service, Key: key}) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("forwarder did not stop")
		}
	})
	return lis.Addr().String()
}

func TestPrivateTunnelBinaryHalfCloseAndConcurrentStreams(t *testing.T) {
	target := privateTarget(t, func(c net.Conn) {
		c.Write([]byte("hello\n"))
		data, err := io.ReadAll(c)
		if err == nil {
			c.Write(data)
		}
	})
	address, tlsOptions, _ := privateRelayFixture(t, Config{PrivateTunnels: []PrivateTunnelRule{{Service: "private-echo", PublishKey: "publish-secret", ConnectKey: "connect-secret"}}})
	provider := &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions}
	runTunnelPublisher(t, provider, harpserver.TunnelPublication{Service: "private-echo", Target: target, Key: "publish-secret"})
	local := runTunnelForward(t, &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions}, "private-echo", "connect-secret")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := net.Dial("tcp", local)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(10 * time.Second))
			banner := make([]byte, 6)
			if _, err := io.ReadFull(c, banner); err != nil || string(banner) != "hello\n" {
				t.Errorf("server-first banner: %q %v", banner, err)
				return
			}
			payload := bytes.Repeat([]byte{0, byte(i), 255, 128, 13, 10}, 128*1024)
			if _, err := c.Write(payload); err != nil {
				t.Error(err)
				return
			}
			if err := c.(*net.TCPConn).CloseWrite(); err != nil {
				t.Error(err)
				return
			}
			response, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(payload, response) {
				t.Errorf("binary half-close response: %d/%d bytes, %v", len(response), len(payload), err)
			}
		}(i)
	}
	wg.Wait()
}

func TestPrivateTunnelRequiresTLSAndOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "plaintext"}[enabled], func(t *testing.T) {
			conn := startIdentityProxy(t, Config{EnablePrivateTunnels: enabled})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			stream, err := pb.NewHarpServiceClient(conn).Tunnel(ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, err = stream.Recv()
			want := codes.Unimplemented
			if enabled {
				want = codes.Unauthenticated
			}
			if status.Code(err) != want {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

func TestPrivateTunnelPublisherDisconnectClosesActiveSocket(t *testing.T) {
	target := privateTarget(t, func(c net.Conn) { io.Copy(c, c) })
	address, tlsOptions, _ := privateRelayFixture(t, Config{PrivateTunnels: []PrivateTunnelRule{{Service: "echo", PublishKey: "publisher", ConnectKey: "consumer"}}})
	a := &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions}
	cancel := runTunnelPublisher(t, a, harpserver.TunnelPublication{Service: "echo", Target: target, Key: "publisher"})
	front := runTunnelForward(t, a, "echo", "consumer")
	c, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte{42}); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := io.ReadFull(c, one[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := c.Read(one[:]); err == nil {
		t.Fatal("socket survived publisher disconnect")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("disconnect did not propagate")
	}
}

func TestPrivateTunnelTicketsCapacityAndBalancing(t *testing.T) {
	old := config
	config = Config{LoadBalancingStrategy: loadBalancingWeighted, PrivateTunnelMaxConnections: 4}
	defer func() { config = old }()
	h := newPrivateTunnelHub()
	makeProvider := func(id string, weight uint32) *tunnelProvider {
		p := &tunnelProvider{principal: &tunnelPrincipal{id: id, hello: &pb.TunnelHello{Service: "echo"}}, ctx: context.Background(), load: &backendConn{weight: weight, maxInflight: 4}}
		if err := h.add(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := makeProvider("a", 1), makeProvider("b", 3)
	counts := map[*tunnelProvider]int{}
	for i := 0; i < 40; i++ {
		s, err := h.reserve(context.Background(), "echo")
		if err != nil {
			t.Fatal(err)
		}
		counts[s.provider]++
		for _, principal := range []*tunnelPrincipal{
			{id: "intruder", hello: &pb.TunnelHello{Service: "echo", Ticket: s.ticket}},
			{id: s.provider.principal.id, hello: &pb.TunnelHello{Service: "other", Ticket: s.ticket}},
		} {
			if _, err := h.claim(principal); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("cross-principal/service attachment: %v", err)
			}
		}
		proof := &tunnelPrincipal{id: s.provider.principal.id, hello: &pb.TunnelHello{Service: "echo", Ticket: s.ticket}}
		if _, err := h.claim(proof); err != nil {
			t.Fatal(err)
		}
		if _, err := h.claim(proof); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("replayed ticket: %v", err)
		}
		h.release(s)
	}
	if counts[a] != 10 || counts[b] != 30 {
		t.Fatalf("unexpected weights: %v", counts)
	}
	var sessions []*privateSession
	for i := 0; i < 4; i++ {
		s, err := h.reserve(context.Background(), "echo")
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, s)
	}
	if _, err := h.reserve(context.Background(), "echo"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("capacity: %v", err)
	}
	for _, s := range sessions {
		h.release(s)
	}
	h.remove(a)
	h.remove(b)
	if len(h.pending) != 0 || h.active != 0 || h.publishers != 0 {
		t.Fatal("resources leaked")
	}
	if _, err := h.reserve(context.Background(), "echo"); status.Code(err) != codes.Unavailable {
		t.Fatalf("offline: %v", err)
	}
}

func TestPrivateTunnelAuthorizationAndTLS(t *testing.T) {
	_, _, conn := privateRelayFixture(t, Config{PrivateTunnels: []PrivateTunnelRule{{Service: "private-ssh", PublishKey: "publisher", ConnectKey: "consumer"}}})
	for _, tc := range []struct {
		service, key string
		role         pb.TunnelRole
	}{
		{"private-ssh", "publisher", pb.TunnelRole_TUNNEL_ROLE_CONNECT},
		{"private-ssh", "consumer", pb.TunnelRole_TUNNEL_ROLE_PUBLISH},
		{"other-service", "consumer", pb.TunnelRole_TUNNEL_ROLE_CONNECT},
		{"private-ssh", "", pb.TunnelRole_TUNNEL_ROLE_CONNECT},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		s, err := pb.NewHarpServiceClient(conn).Tunnel(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Hello{Hello: &pb.TunnelHello{Version: 1, Role: tc.role, Service: tc.service, Key: tc.key}}})
		_, err = s.Recv()
		cancel()
		if status.Code(err) != codes.PermissionDenied && status.Code(err) != codes.Unauthenticated {
			t.Fatalf("wrong authorization result: %v", err)
		}
	}
	if err := (&harpserver.TunnelAgent{ProxyURL: "relay.example:443"}).Publish(context.Background(), harpserver.TunnelPublication{Service: "test", Target: "127.0.0.1:22", Key: "secret"}); err == nil {
		t.Fatal("agent accepted plaintext relay")
	}
}

func TestPrivateTunnelPublicKeysAndLiveRevocation(t *testing.T) {
	dir := t.TempDir()
	providerFile := filepath.Join(dir, "provider.pem")
	consumerFile := filepath.Join(dir, "consumer.pem")
	providerKey, err := pb.GenerateIdentity(providerFile)
	if err != nil {
		t.Fatal(err)
	}
	consumerKey, err := pb.GenerateIdentity(consumerFile)
	if err != nil {
		t.Fatal(err)
	}
	policy := IdentityPolicy{Nodes: []NodeIdentity{{ID: "provider", PublicKeys: []string{base64.StdEncoding.EncodeToString(providerKey)}}, {ID: "consumer", PublicKeys: []string{base64.StdEncoding.EncodeToString(consumerKey)}}}, TunnelGrants: []TunnelGrant{{Subjects: []string{"node:provider"}, Services: []string{"echo"}, Actions: []string{"publish"}}, {Subjects: []string{"node:consumer"}, Services: []string{"echo"}, Actions: []string{"connect"}}}}
	policyFile := filepath.Join(dir, "policy.json")
	write := func() {
		data, _ := json.Marshal(policy)
		if err := os.WriteFile(policyFile+".new", data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(policyFile+".new", policyFile); err != nil {
			t.Fatal(err)
		}
	}
	write()
	target := privateTarget(t, func(c net.Conn) { io.Copy(c, c) })
	address, tlsOptions, _ := privateRelayFixture(t, Config{IdentityPolicyFile: policyFile})
	runTunnelPublisher(t, &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions, Identity: &harpserver.IdentityOptions{NodeID: "provider", PrivateKeyFile: providerFile}}, harpserver.TunnelPublication{Service: "echo", Target: target})
	local := runTunnelForward(t, &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions, Identity: &harpserver.IdentityOptions{NodeID: "consumer", PrivateKeyFile: consumerFile}}, "echo", "")
	c, err := net.Dial("tcp", local)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("test"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "test" {
		t.Fatalf("signed tunnel failed: %q %v", buf, err)
	}
	policy.Nodes[1].State = "revoked"
	write()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = c.Read(buf)
	if err == nil {
		t.Fatal("revoked consumer remained connected")
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("revocation did not terminate active tunnel")
	}
}
