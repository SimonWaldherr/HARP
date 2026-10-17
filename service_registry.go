package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// serviceLease is owned by one stream. Reconnection always gets a new ID.
type serviceLease struct {
	id       string
	duration time.Duration
	mu       sync.Mutex
	sequence uint64
	expires  atomic.Int64
}

func negotiateServices(reg *pb.Registration, conn *backendConn) (*pb.RegistrationResult, error) {
	result := &pb.RegistrationResult{}
	if reg.ProtocolVersion == 0 {
		if len(reg.Capabilities) > 0 || reg.LeaseSeconds != 0 || reg.Weight != 0 || reg.MaxInflight != 0 || reg.InitiallyUnready {
			return nil, status.Error(codes.InvalidArgument, "service options require protocolVersion 1")
		}
		return result, nil
	}
	if reg.ProtocolVersion != pb.ServiceProtocolVersion {
		return nil, status.Error(codes.FailedPrecondition, "unsupported service protocol version")
	}
	if legacyCompatibilityEnabled() {
		return nil, status.Error(codes.FailedPrecondition, "service protocol requires current route semantics")
	}
	seen := map[string]bool{}
	for _, route := range reg.Routes {
		if route == nil {
			return nil, status.Error(codes.InvalidArgument, "nil service route")
		}
		key := backendKey(effectiveDomain(reg, route), route.Path)
		if seen[key] {
			return nil, status.Error(codes.InvalidArgument, "duplicate service registration")
		}
		seen[key] = true
	}
	if !slices.Contains(reg.Capabilities, pb.CapabilityLeases) {
		return nil, status.Error(codes.FailedPrecondition, "leases-v1 capability required")
	}
	if reg.Weight > 1000 {
		return nil, status.Error(codes.InvalidArgument, "weight must be between 1 and 1000 (0 defaults to 1)")
	}
	if (reg.Weight != 0 || reg.MaxInflight != 0) && !slices.Contains(reg.Capabilities, pb.CapabilityBalancing) {
		return nil, status.Error(codes.InvalidArgument, "balancing-v1 capability required")
	}
	if reg.InitiallyUnready && !slices.Contains(reg.Capabilities, pb.CapabilityEndpointState) {
		return nil, status.Error(codes.InvalidArgument, "endpoint-state-v1 capability required")
	}
	seconds := reg.LeaseSeconds
	if seconds == 0 {
		seconds = 30
	}
	if seconds < 3 || seconds > 300 {
		return nil, status.Error(codes.InvalidArgument, "leaseSeconds must be between 3 and 300")
	}
	conn.protocolVersion = pb.ServiceProtocolVersion
	for _, capability := range pb.ServiceCapabilities() {
		if slices.Contains(reg.Capabilities, capability) {
			conn.capabilities = append(conn.capabilities, capability)
		}
	}
	conn.weight = reg.Weight
	conn.maxInflight = int64(reg.MaxInflight)
	conn.unready.Store(reg.InitiallyUnready)
	conn.lease = &serviceLease{id: uuid.NewString(), duration: time.Duration(seconds) * time.Second}
	conn.lease.expires.Store(time.Now().Add(conn.lease.duration).UnixNano())
	result.ProtocolVersion = conn.protocolVersion
	result.Capabilities = conn.capabilities
	result.LeaseId = conn.lease.id
	result.LeaseSeconds = seconds
	result.ExpiresAtUnixMillis = conn.lease.expires.Load() / int64(time.Millisecond)
	return result, nil
}

func (c *backendConn) renewLease(renewal *pb.LeaseRenewal, now time.Time) (*pb.LeaseResult, error) {
	if c.lease == nil {
		return nil, status.Error(codes.FailedPrecondition, "leases were not negotiated")
	}
	l := c.lease
	l.mu.Lock()
	defer l.mu.Unlock()
	if renewal.LeaseId != l.id || renewal.Sequence <= l.sequence || !now.Before(time.Unix(0, l.expires.Load())) {
		return nil, status.Error(codes.FailedPrecondition, "invalid, stale or expired lease renewal")
	}
	if slices.Contains(c.capabilities, pb.CapabilityEndpointState) {
		c.unready.Store(!renewal.Ready)
		c.draining.Store(renewal.Draining)
	} else if !renewal.Ready || renewal.Draining {
		return nil, status.Error(codes.FailedPrecondition, "endpoint state was not negotiated")
	}
	l.sequence = renewal.Sequence
	l.expires.Store(now.Add(l.duration).UnixNano())
	return &pb.LeaseResult{LeaseId: l.id, Sequence: l.sequence, ExpiresAtUnixMillis: l.expires.Load() / int64(time.Millisecond)}, nil
}

func (c *backendConn) selectable(now time.Time) bool {
	return !c.failed.Load() && !c.unready.Load() && !c.draining.Load() && (c.lease == nil || now.UnixNano() < c.lease.expires.Load()) && (c.maxInflight == 0 || c.inflight.Load() < c.maxInflight)
}

func (c *backendConn) balancingWeight() int64 {
	if c.weight == 0 {
		return 1
	}
	return int64(c.weight)
}

// Least-loaded strategies keep selection and reservation serialized so parallel
// requests cannot all choose the same observed minimum. Other strategies use
// atomic capacity claims and do not take this lock.
var leastBackendReservationMu sync.Mutex

func reserveBackend(host, path string) (*backendConn, string, routeAuthConfig) {
	if config.LoadBalancingStrategy == loadBalancingLeast || config.LoadBalancingStrategy == loadBalancingWeightedLeast {
		leastBackendReservationMu.Lock()
		defer leastBackendReservationMu.Unlock()
		conn, route, auth := matchBackend(host, path)
		if conn != nil {
			conn.inflight.Add(1)
		}
		return conn, route, auth
	}
	return matchBackendWithReservation(host, path, true)
}

// Routing holds backendsMu for reading, so pool membership stays stable until
// the reservation completes. Round-robin, first and weighted round-robin
// requests can reserve concurrently, including requests to the same pool.
func selectBackendForRequest(pool *backendPool, reserve bool) *backendConn {
	if !reserve {
		return selectBackendConnection(pool)
	}
	for {
		conn := selectBackendConnection(pool)
		if conn == nil {
			return nil
		}
		if conn.maxInflight == 0 {
			conn.inflight.Add(1)
			return conn
		}
		// A connection can serve several route pools. Claim its shared slot
		// atomically; reselect if another pool took it after the eligibility check.
		inflight := conn.inflight.Load()
		if inflight < conn.maxInflight && conn.inflight.CompareAndSwap(inflight, inflight+1) {
			return conn
		}
	}
}

func serviceDescriptor(route *pb.Route, domain string) *pb.Service {
	resolved := &pb.Route{Name: route.Name, Path: route.Path, Port: route.Port, Domain: domain}
	return &pb.Service{Id: serviceID(domain, route.Path), Version: pb.ServiceProtocolVersion, Route: resolved, Mode: "http"}
}

func (c *backendConn) leaseExpired(now time.Time) error {
	if c.lease == nil {
		return nil
	}
	c.lease.mu.Lock()
	defer c.lease.mu.Unlock()
	if now.UnixNano() >= c.lease.expires.Load() {
		return fmt.Errorf("service registration lease expired")
	}
	return nil
}

// Smooth weighted round robin spreads large weights instead of emitting bursts.
func selectWeightedBackend(pool *backendPool, now time.Time) *backendConn {
	pool.balancingMu.Lock()
	defer pool.balancingMu.Unlock()
	if pool.weightedCurrent == nil {
		pool.weightedCurrent = make(map[*backendConn]int64)
	}
	var chosen *backendConn
	var total int64
	for _, conn := range pool.conns {
		if !conn.selectable(now) {
			pool.weightedCurrent[conn] = 0
			continue
		}
		weight := conn.balancingWeight()
		total += weight
		pool.weightedCurrent[conn] += weight
		if chosen == nil || pool.weightedCurrent[conn] > pool.weightedCurrent[chosen] {
			chosen = conn
		}
	}
	if chosen != nil {
		pool.weightedCurrent[chosen] -= total
	}
	return chosen
}

// Only offline retained services can be explicitly removed by an operator.
func adminDeleteServiceHandler(w http.ResponseWriter, r *http.Request) {
	if !requireAdminAccess(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, adminPath()+"/api/services/")
	switch forgetOfflineService(id) {
	case http.StatusNoContent:
		w.WriteHeader(http.StatusNoContent)
	case http.StatusConflict:
		http.Error(w, "Service still has connected endpoints", http.StatusConflict)
	default:
		http.NotFound(w, r)
	}
}

func forgetOfflineService(id string) int {
	backendsMu.Lock()
	defer backendsMu.Unlock()
	for key, pool := range backends {
		if serviceID(pool.route.domain, pool.route.path) != id {
			continue
		}
		if len(pool.conns) > 0 {
			return http.StatusConflict
		}
		pool.managed = false
		removeBackendFromPool(key, nil)
		routeSnapshotGeneration.Add(1)
		return http.StatusNoContent
	}
	return http.StatusNotFound
}
