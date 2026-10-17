package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func serviceRegistration() *pb.Registration {
	return &pb.Registration{Name: "replica", Key: "service-key", Domain: "service.example", Routes: []*pb.Route{{Path: "/service"}}, ProtocolVersion: 1, Capabilities: pb.ServiceCapabilities(), LeaseSeconds: 3, Weight: 3, MaxInflight: 4}
}

func isolateServiceRegistry(t testing.TB) {
	t.Helper()
	backendsMu.Lock()
	old, idx, paths, count := backends, backendIndex, backendPathIndex, backendIndexedPools
	backends = make(map[string]*backendPool)
	backendIndex = nil
	backendPathIndex = make(map[string][]*backendPool)
	backendIndexedPools = 0
	routeSnapshotGeneration.Add(1)
	backendsMu.Unlock()
	t.Cleanup(func() {
		backendsMu.Lock()
		backends, backendIndex, backendPathIndex, backendIndexedPools = old, idx, paths, count
		routeSnapshotGeneration.Add(1)
		backendsMu.Unlock()
	})
}

func TestServiceNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*pb.Registration)
		want   codes.Code
	}{
		{"supported", func(r *pb.Registration) { r.Capabilities = append(r.Capabilities, "future-optional") }, codes.OK},
		{"unknown version", func(r *pb.Registration) { r.ProtocolVersion = 99 }, codes.FailedPrecondition},
		{"missing leases", func(r *pb.Registration) { r.Capabilities = nil }, codes.FailedPrecondition},
		{"short lease", func(r *pb.Registration) { r.LeaseSeconds = 1 }, codes.InvalidArgument},
		{"weight overflow", func(r *pb.Registration) { r.Weight = 1001 }, codes.InvalidArgument},
		{"legacy options", func(r *pb.Registration) { r.ProtocolVersion = 0 }, codes.InvalidArgument},
		{"duplicate", func(r *pb.Registration) { r.Routes = append(r.Routes, r.Routes[0]) }, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := serviceRegistration()
			tc.mutate(r)
			c := &backendConn{}
			result, err := negotiateServices(r, c)
			if status.Code(err) != tc.want {
				t.Fatalf("%v, want %v", err, tc.want)
			}
			if err == nil && (result.LeaseId == "" || len(result.Capabilities) != 3 || result.ProtocolVersion != 1) {
				t.Fatalf("bad negotiation: %v", result)
			}
		})
	}
}

func TestLeaseSequenceExpiryAndReadiness(t *testing.T) {
	c := &backendConn{}
	r, err := negotiateServices(serviceRegistration(), c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 1, Ready: false}, now); err != nil {
		t.Fatal(err)
	}
	if c.selectable(now) {
		t.Fatal("unready replica selected")
	}
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 1, Ready: true}, now); err == nil {
		t.Fatal("replayed renewal")
	}
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: "other-stream", Sequence: 2, Ready: true}, now); err == nil {
		t.Fatal("wrong lease accepted")
	}
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 2, Ready: true, Draining: true}, now); err != nil {
		t.Fatal(err)
	}
	if c.selectable(now) {
		t.Fatal("draining replica selected")
	}
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 3, Ready: true}, now); err != nil {
		t.Fatal(err)
	}
	if !c.selectable(now) {
		t.Fatal("ready replica not selected")
	}
	expired := now.Add(4 * time.Second)
	if c.selectable(expired) {
		t.Fatal("expired replica selected")
	}
	if _, err := c.renewLease(&pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 4, Ready: true}, expired); err == nil {
		t.Fatal("expired lease revived")
	}
}

func TestWeightedBalancing(t *testing.T) {
	old := config.LoadBalancingStrategy
	defer func() { config.LoadBalancingStrategy = old }()
	config.LoadBalancingStrategy = loadBalancingWeighted
	a, b := &backendConn{weight: 1}, &backendConn{weight: 3}
	pool := &backendPool{conns: []*backendConn{a, b}}
	counts := map[*backendConn]int{}
	for i := 0; i < 400; i++ {
		counts[selectBackendConnection(pool)]++
	}
	if counts[a] != 100 || counts[b] != 300 {
		t.Fatalf("wrong weighted distribution: %v", counts)
	}
	for _, strategy := range []string{loadBalancingRoundRobin, loadBalancingFirst, loadBalancingLeast, loadBalancingWeighted, loadBalancingWeightedLeast} {
		config.LoadBalancingStrategy = strategy
		b.draining.Store(true)
		if selectBackendConnection(pool) != a {
			t.Fatalf("%s selected draining replica", strategy)
		}
		b.draining.Store(false)
	}
	config.LoadBalancingStrategy = loadBalancingWeightedLeast
	a.inflight.Store(2)
	b.inflight.Store(3)
	if selectBackendConnection(pool) != b {
		t.Fatal("weighted least connections ignored capacity")
	}
	b.maxInflight = 3
	if selectBackendConnection(pool) != a {
		t.Fatal("saturated replica selected")
	}
}

func TestConcurrentReservationsRespectCapacity(t *testing.T) {
	isolateServiceRegistry(t)
	c := &backendConn{maxInflight: 4, protocolVersion: 1}
	route := registeredRoute{path: "/capacity", domain: "test", domainPattern: regexp.MustCompile("^test$")}
	backendsMu.Lock()
	addBackendToPool(backendKey("test", "/capacity"), route, c)
	backendsMu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); reserveBackend("test", "/capacity") }()
	}
	wg.Wait()
	if got := c.inflight.Load(); got != 4 {
		t.Fatalf("reserved %d requests, want exactly 4", got)
	}
	c.inflight.Add(-1)
	if got, _, _ := reserveBackend("test", "/capacity"); got != c {
		t.Fatal("released capacity not reused")
	}
}

func registerServiceStream(t *testing.T, conn *grpc.ClientConn) (pb.HarpService_ProxyClient, *pb.RegistrationResult, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	s, err := pb.NewHarpServiceClient(conn).Proxy(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := s.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_ServiceHello{ServiceHello: &pb.ServiceHello{ProtocolVersion: 1, Capabilities: pb.ServiceCapabilities()}}}); err != nil {
		cancel()
		t.Fatal(err)
	}
	hello, err := s.Recv()
	if err != nil || hello.GetServiceHello().GetProtocolVersion() != 1 {
		cancel()
		t.Fatalf("hello failed: %v %v", hello, err)
	}
	if err := s.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: serviceRegistration()}}); err != nil {
		cancel()
		t.Fatal(err)
	}
	msg, err := s.Recv()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	r := msg.GetRegistrationResult()
	if r == nil || r.ProtocolVersion != 1 || len(r.Services) != 1 || r.Services[0].Id != serviceID("service.example", "/service") {
		cancel()
		t.Fatalf("invalid ack: %v", msg)
	}
	return s, r, cancel
}

func TestServiceGRPCLeasesExpireAndRetainResource(t *testing.T) {
	isolateServiceRegistry(t)
	conn := startIdentityProxy(t, Config{AllowedRegistration: []AllowedRegistrationRule{{Route: "^/", Key: "service-key"}}})
	s, r, cancel := registerServiceStream(t, conn)
	defer cancel()
	if err := s.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_LeaseRenewal{LeaseRenewal: &pb.LeaseRenewal{LeaseId: r.LeaseId, Sequence: 1, Ready: true, Draining: true}}}); err != nil {
		t.Fatal(err)
	}
	msg, err := s.Recv()
	if err != nil || msg.GetLeaseResult() == nil {
		t.Fatalf("renewal: %v %v", msg, err)
	}
	if c, path, _ := matchBackend("service.example", "/service"); c != nil || path != "/service" {
		t.Fatal("draining service not retained")
	}
	// No more renewals: expiry terminates the stream without HTTP traffic.
	_, err = s.Recv()
	if err == nil || status.Code(err) == codes.DeadlineExceeded {
		t.Fatalf("server did not expire lease: %v", err)
	}
	if c, path, _ := matchBackend("service.example", "/service"); c != nil || path != "/service" {
		t.Fatal("expired service lost its identity")
	}
	oldLimiter := rateLimiter
	rateLimiter = NewRateLimiter(100)
	defer func() { rateLimiter = oldLimiter }()
	response := httptest.NewRecorder()
	httpHandler(response, httptest.NewRequest(http.MethodGet, "http://service.example/service", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("offline service returned %d", response.Code)
	}
	s2, r2, stop := registerServiceStream(t, conn)
	defer stop()
	if r2.LeaseId == r.LeaseId || r2.Services[0].Id != r.Services[0].Id {
		t.Fatal("lease or service identity incorrect after reconnect")
	}
	s2.CloseSend()
	s2.Recv()
}

func TestSignedServiceRegistration(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid", true: "tampered-options"}[tamper], func(t *testing.T) {
			isolateServiceRegistry(t)
			policy, key := identityFixture(t)
			conn := startIdentityProxy(t, Config{IdentityPolicy: policy})
			s, reg, cancel := signedStream(t, conn, key, func(r *pb.Registration) {
				r.ProtocolVersion = 1
				r.Capabilities = pb.ServiceCapabilities()
				r.LeaseSeconds = 3
			})
			defer cancel()
			if tamper {
				reg.Weight = 100
			}
			s.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}})
			msg, err := s.Recv()
			if tamper {
				if status.Code(err) != codes.Unauthenticated {
					t.Fatalf("tampered options accepted: %v", err)
				}
				return
			}
			if err != nil || msg.GetRegistrationResult().GetProtocolVersion() != 1 {
				t.Fatalf("signed service registration: %v %v", msg, err)
			}
			s.CloseSend()
			s.Recv()
		})
	}
}

func TestForgetServiceRequiresAdminAndOfflineState(t *testing.T) {
	isolateServiceRegistry(t)
	old := config
	config = Config{AdminPassword: "secret"}
	defer func() { config = old }()
	c := &backendConn{protocolVersion: 1}
	route := registeredRoute{domain: "test", path: "/forget"}
	key := backendKey(route.domain, route.path)
	backendsMu.Lock()
	addBackendToPool(key, route, c)
	backendsMu.Unlock()
	call := func(auth bool) int {
		req := httptest.NewRequest(http.MethodDelete, "/admin/api/services/"+serviceID(route.domain, route.path), nil)
		if auth {
			req.SetBasicAuth("admin", "secret")
		}
		w := httptest.NewRecorder()
		adminDeleteServiceHandler(w, req)
		return w.Code
	}
	if code := call(false); code != 401 {
		t.Fatalf("unauthenticated deletion returned %d", code)
	}
	if code := call(true); code != 409 {
		t.Fatalf("active service deletion returned %d", code)
	}
	backendsMu.Lock()
	removeBackendFromPool(key, c)
	backendsMu.Unlock()
	if code := call(true); code != 204 {
		t.Fatalf("offline deletion returned %d", code)
	}
	backendsMu.RLock()
	_, exists := backends[key]
	backendsMu.RUnlock()
	if exists {
		t.Fatal("service not removed")
	}
}
