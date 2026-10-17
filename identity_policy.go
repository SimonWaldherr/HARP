package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// IdentityPolicy is separate from the traffic path. A policy file can be
// atomically replaced to approve/revoke nodes or rotate keys without restarting.
type IdentityPolicy struct {
	TunnelGrants []TunnelGrant  `json:"tunnelGrants,omitempty"`
	Enrollments  []Enrollment   `json:"enrollments,omitempty"`
	Nodes        []NodeIdentity `json:"nodes"`
	Grants       []PublishGrant `json:"grants"`
}

// Enrollment authorizes exactly one new public key for an operator-chosen node.
// Only the SHA-256 token digest is stored on the proxy.
type Enrollment struct {
	TokenHash     string    `json:"tokenHash"`
	NodeID        string    `json:"nodeId"`
	Tags          []string  `json:"tags,omitempty"`
	ExpiresAt     time.Time `json:"expiresAt"`
	NodeExpiresAt time.Time `json:"nodeExpiresAt,omitempty"`
}

var enrollmentMu sync.Mutex

type NodeIdentity struct {
	ID         string   `json:"id"`
	PublicKeys []string `json:"publicKeys"`
	Tags       []string `json:"tags,omitempty"`
	// An explicitly configured node is approved by default.
	State     string    `json:"state,omitempty"`
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
}

// Domains contains exact *registration selectors*, not regexes matched against
// another regex. Thus example\.com cannot authorize a backend claiming .*
type PublishGrant struct {
	Subjects []string `json:"subjects"` // node:<id> or tag:<tag>
	Domains  []string `json:"domains"`
	Paths    []string `json:"paths"` // literal path prefixes, segment boundaries
	Methods  []string `json:"methods,omitempty"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
}

func readIdentityPolicy(cfg Config) (IdentityPolicy, error) {
	p := cfg.IdentityPolicy
	if cfg.IdentityPolicyFile != "" {
		p = IdentityPolicy{}
		data, err := os.ReadFile(cfg.IdentityPolicyFile)
		if err != nil {
			return p, err
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&p); err != nil {
			return p, err
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return p, errors.New("identity policy must contain one JSON object")
		}
	}
	return p, validateIdentityPolicy(p)
}

func validateIdentityPolicy(p IdentityPolicy) error {
	if err := validateTunnelGrants(p.TunnelGrants); err != nil {
		return err
	}
	seen := make(map[string]bool)
	keyOwners := make(map[string]string)
	for _, node := range p.Nodes {
		if node.ID == "" || seen[node.ID] {
			return errors.New("node IDs must be nonempty and unique")
		}
		seen[node.ID] = true
		if node.State != "" && node.State != "approved" && node.State != "pending" && node.State != "revoked" {
			return fmt.Errorf("invalid state for node %s", node.ID)
		}
		if len(node.PublicKeys) == 0 {
			return fmt.Errorf("node %s has no public keys", node.ID)
		}
		for _, encoded := range node.PublicKeys {
			key, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil || len(key) != ed25519.PublicKeySize {
				return fmt.Errorf("invalid Ed25519 public key for %s", node.ID)
			}
			if owner, ok := keyOwners[string(key)]; ok && owner != node.ID {
				return errors.New("a public key cannot belong to multiple nodes")
			}
			keyOwners[string(key)] = node.ID
		}
	}
	tokens := make(map[string]bool)
	for _, e := range p.Enrollments {
		digest, err := hex.DecodeString(e.TokenHash)
		if err != nil || len(digest) != sha256.Size || e.NodeID == "" || e.ExpiresAt.IsZero() || seen[e.NodeID] || tokens[string(digest)] {
			return errors.New("invalid or duplicate enrollment")
		}
		seen[e.NodeID] = true
		tokens[string(digest)] = true
	}
	for _, grant := range p.Grants {
		if len(grant.Subjects) == 0 || len(grant.Domains) == 0 || len(grant.Paths) == 0 {
			return errors.New("grants require subjects, domains and paths")
		}
		for _, s := range grant.Subjects {
			if (!strings.HasPrefix(s, "node:") && !strings.HasPrefix(s, "tag:")) || strings.HasSuffix(s, ":") {
				return fmt.Errorf("invalid grant subject %q", s)
			}
		}
		for _, d := range grant.Domains {
			if _, err := regexp.Compile("^(?:" + d + ")$"); err != nil {
				return fmt.Errorf("invalid grant domain: %w", err)
			}
		}
		for _, p := range grant.Paths {
			if !canonicalPublishPath(p) {
				return fmt.Errorf("invalid literal grant path %q", p)
			}
		}
		for _, m := range grant.Methods {
			if m == "" || strings.IndexFunc(m, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
				return fmt.Errorf("invalid method %q", m)
			}
		}
	}
	return nil
}

func canonicalPublishPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "\\%?#") && (p == "/" || path.Clean(p) == strings.TrimSuffix(p, "/"))
}

func (p IdentityPolicy) node(id string, key []byte, now time.Time) (NodeIdentity, bool) {
	encoded := base64.StdEncoding.EncodeToString(key)
	for _, n := range p.Nodes {
		if n.ID == id && (n.State == "" || n.State == "approved") && (n.ExpiresAt.IsZero() || now.Before(n.ExpiresAt)) && slices.Contains(n.PublicKeys, encoded) {
			return n, true
		}
	}
	return NodeIdentity{}, false
}

func (p IdentityPolicy) authorize(n NodeIdentity, domain, route string) (compiledAllowedRegistrationRule, bool) {
	if !canonicalPublishPath(route) {
		return compiledAllowedRegistrationRule{}, false
	}
	// Most-specific path wins; ties use file order. No implicit union can
	// accidentally remove authentication or broaden an HTTP method restriction.
	best := -1
	var result compiledAllowedRegistrationRule
	for _, g := range p.Grants {
		matches := slices.Contains(g.Subjects, "node:"+n.ID)
		for _, tag := range n.Tags {
			matches = matches || slices.Contains(g.Subjects, "tag:"+tag)
		}
		if !matches || !slices.Contains(g.Domains, domain) {
			continue
		}
		for _, prefix := range g.Paths {
			if matchesRegisteredRoute(route, prefix) && len(prefix) > best {
				best = len(prefix)
				result = compiledAllowedRegistrationRule{username: g.Username, password: g.Password, methods: g.Methods}
			}
		}
	}
	return result, best >= 0
}

func authenticateRegistration(stream pb.HarpService_ProxyServer) (*pb.Registration, *NodeIdentity, IdentityPolicy, error) {
	msg, err := stream.Recv()
	if err != nil {
		return nil, nil, IdentityPolicy{}, err
	}
	if hello := msg.GetServiceHello(); hello != nil {
		if hello.ProtocolVersion != pb.ServiceProtocolVersion || !slices.Contains(hello.Capabilities, pb.CapabilityLeases) {
			return nil, nil, IdentityPolicy{}, status.Error(codes.FailedPrecondition, "unsupported service protocol")
		}
		response := &pb.ServiceHello{ProtocolVersion: pb.ServiceProtocolVersion}
		for _, capability := range pb.ServiceCapabilities() {
			if slices.Contains(hello.Capabilities, capability) {
				response.Capabilities = append(response.Capabilities, capability)
			}
		}
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_ServiceHello{ServiceHello: response}}); err != nil {
			return nil, nil, IdentityPolicy{}, err
		}
		msg, err = receiveIdentityProof(stream)
		if err != nil {
			return nil, nil, IdentityPolicy{}, err
		}
	}
	if hello := msg.GetAuthHello(); hello != nil {
		if legacyCompatibilityEnabled() {
			return nil, nil, IdentityPolicy{}, status.Error(codes.FailedPrecondition, "identity requires current route semantics")
		}
		nonce := make([]byte, 32)
		if _, err := rand.Read(nonce); err != nil {
			return nil, nil, IdentityPolicy{}, err
		}
		if err := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_AuthChallenge{AuthChallenge: &pb.AuthChallenge{Nonce: nonce}}}); err != nil {
			return nil, nil, IdentityPolicy{}, err
		}
		msg, err = receiveIdentityProof(stream)
		if err != nil {
			return nil, nil, IdentityPolicy{}, err
		}
		reg := msg.GetRegistration()
		if reg == nil || reg.NodeId != hello.NodeId || len(reg.PublicKey) != ed25519.PublicKeySize {
			return nil, nil, IdentityPolicy{}, status.Error(codes.Unauthenticated, "invalid identity registration")
		}
		payload, err := pb.RegistrationPayload(reg, nonce)
		if err != nil || !ed25519.Verify(reg.PublicKey, payload, reg.Signature) {
			return nil, nil, IdentityPolicy{}, status.Error(codes.Unauthenticated, "invalid registration signature")
		}
		policy, err := readIdentityPolicy(config)
		if err != nil {
			return nil, nil, policy, status.Error(codes.Unavailable, "identity policy unavailable")
		}
		node, ok := policy.node(reg.NodeId, reg.PublicKey, time.Now())
		if !ok && reg.EnrollmentToken != "" {
			remote, hasPeer := peer.FromContext(stream.Context())
			if !hasPeer {
				return nil, nil, policy, status.Error(codes.Unauthenticated, "enrollment requires TLS")
			}
			if _, tls := remote.AuthInfo.(credentials.TLSInfo); !tls {
				return nil, nil, policy, status.Error(codes.Unauthenticated, "enrollment requires TLS")
			}
			policy, err = enrollIdentity(reg)
			if err == nil {
				node, ok = policy.node(reg.NodeId, reg.PublicKey, time.Now())
			}
		}
		if !ok {
			return nil, nil, policy, status.Error(codes.PermissionDenied, "node not approved, expired or key not authorized")
		}
		return reg, &node, policy, nil
	}
	reg := msg.GetRegistration()
	if reg == nil {
		return nil, nil, IdentityPolicy{}, status.Error(codes.InvalidArgument, "expected registration")
	}
	if reg.NodeId != "" || len(reg.PublicKey) != 0 || len(reg.Signature) != 0 {
		return nil, nil, IdentityPolicy{}, status.Error(codes.Unauthenticated, "identity requires challenge-response")
	}
	return reg, nil, IdentityPolicy{}, nil
}

func receiveIdentityProof(stream pb.HarpService_ProxyServer) (*pb.ClientMessage, error) {
	type result struct {
		msg *pb.ClientMessage
		err error
	}
	ch := make(chan result, 1)
	go func() { msg, err := stream.Recv(); ch <- result{msg, err} }()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.msg, r.err
	case <-stream.Context().Done():
		return nil, stream.Context().Err()
	case <-timer.C:
		return nil, status.Error(codes.DeadlineExceeded, "identity challenge expired")
	}
}

func enrollIdentity(reg *pb.Registration) (IdentityPolicy, error) {
	enrollmentMu.Lock()
	defer enrollmentMu.Unlock()
	p, err := readIdentityPolicy(config)
	if err != nil {
		return p, err
	}
	if config.IdentityPolicyFile == "" {
		return p, errors.New("enrollment requires a persistent identityPolicyFile")
	}
	// A consumed token must never replace an existing node, including revoked nodes.
	for _, n := range p.Nodes {
		if n.ID == reg.NodeId {
			return p, errors.New("node already exists")
		}
	}
	digest := sha256.Sum256([]byte(reg.EnrollmentToken))
	for i, e := range p.Enrollments {
		expected, _ := hex.DecodeString(e.TokenHash)
		if e.NodeID != reg.NodeId || !time.Now().Before(e.ExpiresAt) || subtle.ConstantTimeCompare(digest[:], expected) != 1 {
			continue
		}
		p.Nodes = append(p.Nodes, NodeIdentity{ID: e.NodeID, PublicKeys: []string{base64.StdEncoding.EncodeToString(reg.PublicKey)}, Tags: e.Tags, State: "approved", ExpiresAt: e.NodeExpiresAt})
		p.Enrollments = append(p.Enrollments[:i], p.Enrollments[i+1:]...)
		if err := validateIdentityPolicy(p); err != nil {
			return p, err
		}
		data, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return p, err
		}
		// Same-directory rename commits token consumption and the public key together.
		f, err := os.CreateTemp(filepath.Dir(config.IdentityPolicyFile), ".harp-policy-*")
		if err != nil {
			return p, err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(append(data, '\n'))
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return p, err
		}
		if closeErr != nil {
			return p, closeErr
		}
		if err := os.Rename(f.Name(), config.IdentityPolicyFile); err != nil {
			return p, err
		}
		return p, nil
	}
	return p, errors.New("invalid or expired enrollment token")
}

func effectiveDomain(reg *pb.Registration, route *pb.Route) string {
	if route.Domain != "" {
		return route.Domain
	}
	return reg.Domain
}
