package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func identityFixture(t *testing.T) (IdentityPolicy, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return IdentityPolicy{Nodes: []NodeIdentity{{ID: "home", PublicKeys: []string{base64.StdEncoding.EncodeToString(pub)}, Tags: []string{"home"}}}, Grants: []PublishGrant{{Subjects: []string{"tag:home"}, Domains: []string{`home\.example`}, Paths: []string{"/api"}, Methods: []string{"GET", "HEAD"}, Username: "reader", Password: "secret"}}}, key
}

func TestIdentityPolicyBoundaries(t *testing.T) {
	p, key := identityFixture(t)
	if err := validateIdentityPolicy(p); err != nil {
		t.Fatal(err)
	}
	n, ok := p.node("home", key.Public().(ed25519.PublicKey), time.Now())
	if !ok {
		t.Fatal("known node rejected")
	}
	for _, tc := range []struct {
		domain, path string
		allowed      bool
	}{
		{`home\.example`, "/api", true}, {`home\.example`, "/api/users", true},
		{".*", "/api", false}, {`home\.example`, "/", false}, {`home\.example`, "/apix", false},
		{`home\.example`, "/api/../admin", false}, {`home\.example`, "/api/%2e%2e/admin", false},
	} {
		_, allowed := p.authorize(n, tc.domain, tc.path)
		if allowed != tc.allowed {
			t.Errorf("%s %s: %v", tc.domain, tc.path, allowed)
		}
	}
	for _, state := range []string{"pending", "revoked"} {
		p.Nodes[0].State = state
		if _, ok := p.node("home", key.Public().(ed25519.PublicKey), time.Now()); ok {
			t.Fatalf("accepted %s", state)
		}
	}
	p.Nodes[0].State = "approved"
	p.Nodes[0].ExpiresAt = time.Now().Add(-time.Second)
	if _, ok := p.node("home", key.Public().(ed25519.PublicKey), time.Now()); ok {
		t.Fatal("accepted expired node")
	}
}

func startIdentityProxy(t *testing.T, cfg Config) *grpc.ClientConn {
	t.Helper()
	oldConfig, oldMetrics, oldRules := config, metrics, allowedRegistrationRules
	config, metrics, allowedRegistrationRules = cfg, newTestMetrics(), nil
	t.Cleanup(func() { config, metrics, allowedRegistrationRules = oldConfig, oldMetrics, oldRules })
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.WaitForHandlers(true))
	pb.RegisterHarpServiceServer(srv, &harpService{})
	go srv.Serve(lis)
	conn, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(); srv.Stop(); lis.Close() })
	return conn
}

func signedStream(t *testing.T, conn *grpc.ClientConn, key ed25519.PrivateKey, modify ...func(*pb.Registration)) (pb.HarpService_ProxyClient, *pb.Registration, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	stream, err := pb.NewHarpServiceClient(conn).Proxy(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_AuthHello{AuthHello: &pb.AuthHello{NodeId: "home"}}}); err != nil {
		cancel()
		t.Fatal(err)
	}
	msg, err := stream.Recv()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	reg := &pb.Registration{Name: "test", NodeId: "home", PublicKey: key.Public().(ed25519.PublicKey), Domain: `home\.example`, Routes: []*pb.Route{{Path: "/api"}}}
	for _, fn := range modify {
		fn(reg)
	}
	payload, err := pb.RegistrationPayload(reg, msg.GetAuthChallenge().GetNonce())
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	reg.Signature = ed25519.Sign(key, payload)
	return stream, reg, cancel
}

func TestIdentityGRPCRegistrationAndReplay(t *testing.T) {
	p, key := identityFixture(t)
	conn := startIdentityProxy(t, Config{IdentityPolicy: p})
	stream, reg, cancel := signedStream(t, conn, key)
	defer cancel()
	if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}}); err != nil {
		t.Fatal(err)
	}
	msg, err := stream.Recv()
	if err != nil || len(msg.GetRegistrationResult().GetRoutes()) != 1 {
		t.Fatalf("registration failed: %v %v", msg, err)
	}
	// Wait for server-side publication after the acknowledgement send completes.
	deadline := time.Now().Add(time.Second)
	for {
		c, _, auth := matchBackend("home.example", "/api/users")
		if c != nil {
			if c.nodeID != "home" || auth.password != "secret" || len(auth.methods) != 2 {
				t.Fatal("identity policy not attached")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("route not published")
		}
		time.Sleep(time.Millisecond)
	}
	oldLimiter := rateLimiter
	rateLimiter = NewRateLimiter(100)
	defer func() { rateLimiter = oldLimiter }()
	request := httptest.NewRequest(http.MethodPost, "http://home.example/api", nil)
	recorder := httptest.NewRecorder()
	httpHandler(recorder, request)
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("method restriction not enforced: %d", recorder.Code)
	}
	replay, _, stop := signedStream(t, conn, key)
	defer stop()
	replay.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}})
	if _, err := replay.Recv(); err == nil {
		t.Fatal("replayed proof accepted")
	}
	stream.CloseSend()
	if _, err := stream.Recv(); err == nil {
		t.Fatal("half-close did not terminate stream")
	}
}

func TestLegacyGRPCStillRegistersWithoutHandshake(t *testing.T) {
	conn := startIdentityProxy(t, Config{AllowedRegistration: []AllowedRegistrationRule{{Route: "^/legacy", Key: "old-key"}}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := pb.NewHarpServiceClient(conn).Proxy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: &pb.Registration{Name: "old", Domain: "legacy", Key: "old-key", Routes: []*pb.Route{{Path: "/legacy"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		c, _, _ := matchBackend("legacy", "/legacy")
		if c != nil {
			if c.nodeID != "" {
				t.Fatal("legacy assigned verified identity")
			}
			if err := sendBackendMessage(c, &pb.ServerMessage{Payload: &pb.ServerMessage_HttpRequest{HttpRequest: &pb.HTTPRequest{Method: "GET", Url: "/legacy"}}}); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("legacy registration stalled")
		}
		time.Sleep(time.Millisecond)
	}
	msg, err := stream.Recv()
	if err != nil || msg.GetHttpRequest() == nil {
		t.Fatalf("legacy received unsolicited handshake: %v %v", msg, err)
	}
	stream.CloseSend()
	stream.Recv()
}

func TestIdentityPoolRejectsConflictingAccess(t *testing.T) {
	backendsMu.Lock()
	defer backendsMu.Unlock()
	key := backendKey("policy-test", "/policy-test")
	first := &backendConn{nodeID: "first"}
	route := registeredRoute{domain: "policy-test", path: "/policy-test", password: "secret", methods: []string{"GET"}}
	if !addBackendToPool(key, route, first) {
		t.Fatal("first replica rejected")
	}
	defer removeBackendFromPool(key, first)
	weak := route
	weak.password = ""
	if addBackendToPool(key, weak, &backendConn{}) {
		t.Fatal("legacy replica weakened identity pool")
	}
}

func TestIdentityLiveRevocation(t *testing.T) {
	p, key := identityFixture(t)
	file := filepath.Join(t.TempDir(), "policy.json")
	write := func() {
		data, _ := json.Marshal(p)
		tmp := file + ".new"
		if err := os.WriteFile(tmp, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	}
	write()
	conn := startIdentityProxy(t, Config{IdentityPolicyFile: file})
	stream, reg, cancel := signedStream(t, conn, key)
	defer cancel()
	stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}})
	if _, err := stream.Recv(); err != nil {
		t.Fatal(err)
	}
	p.Nodes[0].State = "revoked"
	write()
	if _, err := stream.Recv(); err == nil {
		t.Fatal("revoked stream remained active")
	}
	if c, _, _ := matchBackend("home.example", "/api"); c != nil {
		t.Fatal("revoked backend still selectable")
	}
}

func TestEnrollmentConsumptionPersists(t *testing.T) {
	p, key := identityFixture(t)
	token := "test-token-with-sufficient-randomness-in-production"
	digest := sha256.Sum256([]byte(token))
	p.Nodes = nil
	p.Enrollments = []Enrollment{{NodeID: "home", TokenHash: hex.EncodeToString(digest[:]), Tags: []string{"home"}, ExpiresAt: time.Now().Add(time.Hour)}}
	file := filepath.Join(t.TempDir(), "policy.json")
	data, _ := json.Marshal(p)
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	old := config
	config = Config{IdentityPolicyFile: file}
	defer func() { config = old }()
	reg := &pb.Registration{NodeId: "home", PublicKey: key.Public().(ed25519.PublicKey), EnrollmentToken: token}
	if _, err := enrollIdentity(reg); err != nil {
		t.Fatal(err)
	}
	persisted, err := readIdentityPolicy(config)
	if err != nil || len(persisted.Enrollments) != 0 || len(persisted.Nodes) != 1 {
		t.Fatalf("enrollment not persisted: %+v %v", persisted, err)
	}
	if _, err := enrollIdentity(reg); err == nil {
		t.Fatal("token reused")
	}
}

func TestEnrollmentRejectsDuplicateDigest(t *testing.T) {
	digest := strings.Repeat("ab", sha256.Size)
	expires := time.Now().Add(time.Hour)
	policy := IdentityPolicy{Enrollments: []Enrollment{
		{NodeID: "first", TokenHash: digest, ExpiresAt: expires},
		{NodeID: "second", TokenHash: strings.ToUpper(digest), ExpiresAt: expires},
	}}
	if err := validateIdentityPolicy(policy); err == nil {
		t.Fatal("accepted duplicate enrollment digest with different hex casing")
	}
	policy.Enrollments = policy.Enrollments[1:]
	if err := validateIdentityPolicy(policy); err != nil {
		t.Fatalf("valid uppercase digest rejected: %v", err)
	}
}
