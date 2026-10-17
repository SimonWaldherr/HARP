package main

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"
)

// serviceID survives reconnects and replica replacement and requires no
// persistent connection state. The HTTP domain/path remains the service key.
func serviceID(domain, path string) string {
	sum := sha256.Sum256([]byte(backendKey(domain, path)))
	return "svc-" + hex.EncodeToString(sum[:16])
}

type connectionSnapshot struct {
	ProtocolVersion uint32     `json:"protocolVersion"`
	Capabilities    []string   `json:"capabilities,omitempty"`
	LeaseExpiresAt  *time.Time `json:"leaseExpiresAt,omitempty"`
	Ready           bool       `json:"ready"`
	Draining        bool       `json:"draining"`
	Weight          int64      `json:"weight"`
	MaxInflight     int64      `json:"maxInflight"`
	Selectable      bool       `json:"selectable"`
	ID              string     `json:"id"`
	NodeID          string     `json:"nodeId,omitempty"`
	Name            string     `json:"name"`
	Authentication  string     `json:"authentication"`
	Transport       string     `json:"transport"`
	ConnectedAt     time.Time  `json:"connectedAt"`
	LastActivity    time.Time  `json:"lastActivity"`
	Inflight        int64      `json:"inflight"`
	BytesSent       int64      `json:"bytesSent"`
	BytesReceived   int64      `json:"bytesReceived"`
	Services        []string   `json:"services"`
}

func connectionSnapshots() []connectionSnapshot {
	backendsMu.RLock()
	defer backendsMu.RUnlock()
	index := map[*backendConn]int{}
	result := []connectionSnapshot{}
	for _, pool := range backends {
		for _, conn := range pool.conns {
			if conn.failed.Load() {
				continue
			}
			i, ok := index[conn]
			if !ok {
				i = len(result)
				index[conn] = i
				auth := "shared-key"
				if conn.nodeID != "" {
					auth = "ed25519"
				}
				result = append(result, connectionSnapshot{ID: conn.id, NodeID: conn.nodeID, Name: conn.name, Authentication: auth, Transport: "grpc-relay", ConnectedAt: conn.connectedAt, LastActivity: time.Unix(0, conn.lastActivity.Load()), Inflight: conn.inflight.Load(), BytesSent: conn.bytesSent.Load(), BytesReceived: conn.bytesReceived.Load()})
				result[i].ProtocolVersion = conn.protocolVersion
				result[i].Capabilities = conn.capabilities
				result[i].Ready = !conn.unready.Load()
				result[i].Draining = conn.draining.Load()
				result[i].Weight = conn.balancingWeight()
				result[i].MaxInflight = conn.maxInflight
				result[i].Selectable = conn.selectable(time.Now())
				if conn.lease != nil {
					expiry := time.Unix(0, conn.lease.expires.Load())
					result[i].LeaseExpiresAt = &expiry
				}
			}
			result[i].Services = append(result[i].Services, serviceID(pool.route.domain, pool.route.path))
		}
	}
	for i := range result {
		slices.Sort(result[i].Services)
	}
	slices.SortFunc(result, func(a, b connectionSnapshot) int { return strings.Compare(a.ID, b.ID) })
	return result
}

type nodeSnapshot struct {
	ID        string    `json:"id"`
	Tags      []string  `json:"tags,omitempty"`
	State     string    `json:"state"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

func nodeSnapshots() []nodeSnapshot {
	result := []nodeSnapshot{}
	p, err := readIdentityPolicy(config)
	if err != nil {
		return result
	}
	for _, n := range p.Nodes {
		state := n.State
		if state == "" {
			state = "approved"
		}
		if state == "approved" && !n.ExpiresAt.IsZero() && !time.Now().Before(n.ExpiresAt) {
			state = "expired"
		}
		result = append(result, nodeSnapshot{ID: n.ID, Tags: n.Tags, State: state, ExpiresAt: n.ExpiresAt})
	}
	return result
}
