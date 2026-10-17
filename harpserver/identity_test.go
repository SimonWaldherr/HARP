package harpserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type identityTestServer struct {
	pb.UnimplementedHarpServiceServer
	result chan error
	legacy bool
}

func (s *identityTestServer) Proxy(stream pb.HarpService_ProxyServer) error {
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if s.legacy {
		if reg := msg.GetRegistration(); reg == nil || reg.Key != "legacy-key" {
			return errors.New("legacy registration changed")
		}
	} else {
		if msg.GetAuthHello() == nil {
			return errors.New("missing hello")
		}
		nonce := make([]byte, 32)
		rand.Read(nonce)
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_AuthChallenge{AuthChallenge: &pb.AuthChallenge{Nonce: nonce}}}); err != nil {
			return err
		}
		msg, err = stream.Recv()
		if err != nil {
			return err
		}
		reg := msg.GetRegistration()
		payload, err := pb.RegistrationPayload(reg, nonce)
		if err != nil || !ed25519.Verify(reg.PublicKey, payload, reg.Signature) || reg.Key != "" {
			return errors.New("invalid SDK signature")
		}
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_RegistrationResult{RegistrationResult: &pb.RegistrationResult{Routes: reg.Routes}}}); err != nil {
			return err
		}
	}
	if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_HttpRequest{HttpRequest: &pb.HTTPRequest{Method: "GET", Url: "/api", RequestId: "test", Timestamp: time.Now().UnixNano()}}}); err != nil {
		return err
	}
	msg, err = stream.Recv()
	if err == nil && (msg.GetHttpResponse() == nil || msg.GetHttpResponse().Status != 201) {
		err = errors.New("wrong forwarded response")
	}
	s.result <- err
	return err
}

func TestHelperTLSIdentityAndLegacy(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "identity", true: "legacy"}[legacy], func(t *testing.T) {
			dir := t.TempDir()
			keyFile := filepath.Join(dir, "node.pem")
			if _, err := pb.GenerateIdentity(keyFile); err != nil {
				t.Fatal(err)
			}
			pub, private, _ := ed25519.GenerateKey(rand.Reader)
			template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"relay.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
			der, err := x509.CreateCertificate(rand.Reader, template, template, pub, private)
			if err != nil {
				t.Fatal(err)
			}
			caFile := filepath.Join(dir, "ca.pem")
			if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
				t.Fatal(err)
			}
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}})))
			fixture := &identityTestServer{result: make(chan error, 1), legacy: legacy}
			pb.RegisterHarpServiceServer(srv, fixture)
			go srv.Serve(lis)
			defer srv.Stop()
			h := &RemoteHelper{ProxyURL: lis.Addr().String(), Key: "legacy-key", TLS: &TLSOptions{CAFile: caFile, ServerName: "relay.test"}}
			if !legacy {
				h.Identity = &IdentityOptions{PrivateKeyFile: keyFile}
			}
			h.Register("/api", "test", func(*http.Request) (int, map[string]string, string) { return 201, nil, "ok" })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := newHarpClientConn(h.ProxyURL, time.Second, h.TLS)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			done := make(chan struct{})
			go func() { h.serveConnection(ctx, conn); close(done) }()
			select {
			case err := <-fixture.result:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("forwarding timed out")
			}
			cancel()
			<-done
			// A different expected server identity must fail TLS validation.
			wrong, err := newHarpClientConn(h.ProxyURL, time.Second, &TLSOptions{CAFile: caFile, ServerName: "wrong.test"})
			if err != nil {
				t.Fatal(err)
			}
			defer wrong.Close()
			badCtx, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer stop()
			if _, err := h.serveConnection(badCtx, wrong); err == nil {
				t.Fatal("accepted wrong TLS hostname")
			}
		})
	}
}

func TestRelayFailoverAndConnectionReuse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var visited []string
	var first *grpc.ClientConn
	err := serveWithFailover(ctx, "first.invalid:443", []string{"second.invalid:443"}, nil, nil, time.Millisecond, true, func(_ context.Context, c *grpc.ClientConn) (time.Duration, error) {
		visited = append(visited, c.Target())
		if len(visited) == 1 {
			first = c
		}
		if len(visited) == 3 {
			if c != first {
				t.Error("connection not reused")
			}
			cancel()
		}
		return 0, errors.New("disconnected")
	})
	if !errors.Is(err, context.Canceled) || len(visited) != 3 || visited[0] != visited[2] || visited[0] == visited[1] {
		t.Fatalf("failover: %v %v", visited, err)
	}
}
