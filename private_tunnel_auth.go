package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type PrivateTunnelRule struct {
	Service    string `json:"service"`
	PublishKey string `json:"publishKey"`
	ConnectKey string `json:"connectKey"`
}

type TunnelGrant struct {
	Subjects []string `json:"subjects"`
	Services []string `json:"services"`
	Actions  []string `json:"actions"`
}

type tunnelPrincipal struct {
	id    string
	hello *pb.TunnelHello
}

func validatePrivateTunnels(cfg Config) error {
	if cfg.EnablePrivateTunnels && !cfg.EnableGRPCTLS {
		return errors.New("enablePrivateTunnels requires enableGRPCTLS")
	}
	if cfg.PrivateTunnelMaxConnections < 0 {
		return errors.New("privateTunnelMaxConnections must not be negative")
	}
	seen := map[string]bool{}
	for _, rule := range cfg.PrivateTunnels {
		if !pb.ValidTunnelService(rule.Service) || seen[rule.Service] {
			return errors.New("private tunnel service names must be valid and unique")
		}
		seen[rule.Service] = true
		if rule.PublishKey == "" || rule.ConnectKey == "" {
			return fmt.Errorf("private tunnel %s requires publishKey and connectKey", rule.Service)
		}
		if rule.PublishKey == rule.ConnectKey {
			return fmt.Errorf("private tunnel %s requires separate publish and connect keys", rule.Service)
		}
	}
	return nil
}

func validateTunnelGrants(grants []TunnelGrant) error {
	for _, g := range grants {
		if len(g.Subjects) == 0 || len(g.Services) == 0 || len(g.Actions) == 0 {
			return errors.New("tunnel grants require subjects, services and actions")
		}
		for _, s := range g.Subjects {
			kind, value, ok := strings.Cut(s, ":")
			if !ok || value == "" || (kind != "node" && kind != "tag") {
				return fmt.Errorf("invalid tunnel subject %q", s)
			}
		}
		for _, s := range g.Services {
			if !pb.ValidTunnelService(s) {
				return fmt.Errorf("invalid tunnel service %q", s)
			}
		}
		for _, a := range g.Actions {
			if a != "publish" && a != "connect" {
				return fmt.Errorf("invalid tunnel action %q", a)
			}
		}
	}
	return nil
}

func tunnelAction(role pb.TunnelRole) string {
	if role == pb.TunnelRole_TUNNEL_ROLE_CONNECT {
		return "connect"
	}
	return "publish"
}

func tunnelAuthorized(hello *pb.TunnelHello) bool {
	action := tunnelAction(hello.Role)
	if hello.NodeId != "" {
		policy, err := readIdentityPolicy(config)
		if err != nil {
			return false
		}
		node, ok := policy.node(hello.NodeId, hello.PublicKey, time.Now())
		if !ok {
			return false
		}
		for _, grant := range policy.TunnelGrants {
			if !slices.Contains(grant.Services, hello.Service) || !slices.Contains(grant.Actions, action) {
				continue
			}
			if slices.Contains(grant.Subjects, "node:"+node.ID) {
				return true
			}
			for _, tag := range node.Tags {
				if slices.Contains(grant.Subjects, "tag:"+tag) {
					return true
				}
			}
		}
		return false
	}
	for _, rule := range config.PrivateTunnels {
		if rule.Service != hello.Service {
			continue
		}
		expected := rule.PublishKey
		if action == "connect" {
			expected = rule.ConnectKey
		}
		if expected != "" && subtle.ConstantTimeCompare([]byte(expected), []byte(hello.Key)) == 1 {
			return true
		}
	}
	return false
}

func authenticateTunnel(stream pb.HarpService_TunnelServer) (*tunnelPrincipal, error) {
	if !config.EnablePrivateTunnels {
		return nil, status.Error(codes.Unimplemented, "private tunnels disabled")
	}
	remote, ok := peer.FromContext(stream.Context())
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "private tunnels require TLS")
	}
	if _, ok := remote.AuthInfo.(credentials.TLSInfo); !ok {
		return nil, status.Error(codes.Unauthenticated, "private tunnels require TLS")
	}
	frame, err := receiveTunnelHandshake(stream)
	if err != nil {
		return nil, err
	}
	hello := frame.GetHello()
	if hello == nil || hello.Version != pb.TunnelVersion || !pb.ValidTunnelService(hello.Service) {
		return nil, status.Error(codes.InvalidArgument, "invalid tunnel hello")
	}
	if hello.Role != pb.TunnelRole_TUNNEL_ROLE_PUBLISH && hello.Role != pb.TunnelRole_TUNNEL_ROLE_CONNECT && hello.Role != pb.TunnelRole_TUNNEL_ROLE_ATTACH {
		return nil, status.Error(codes.InvalidArgument, "invalid tunnel role")
	}
	if hello.Weight > 1000 {
		return nil, status.Error(codes.InvalidArgument, "tunnel weight exceeds 1000")
	}
	principal := &tunnelPrincipal{hello: hello}
	if hello.NodeId != "" {
		if len(hello.PublicKey) != ed25519.PublicKeySize || hello.Key != "" {
			return nil, status.Error(codes.Unauthenticated, "invalid tunnel identity")
		}
		nonce := make([]byte, 32)
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
		if err := stream.Send(&pb.TunnelFrame{Payload: &pb.TunnelFrame_Challenge{Challenge: &pb.AuthChallenge{Nonce: nonce}}}); err != nil {
			return nil, err
		}
		frame, err = receiveTunnelHandshake(stream)
		if err != nil {
			return nil, err
		}
		proof := frame.GetHello()
		if proof == nil {
			return nil, status.Error(codes.Unauthenticated, "missing tunnel proof")
		}
		unsigned := proto.Clone(proof).(*pb.TunnelHello)
		unsigned.Signature = nil
		initial := proto.Clone(hello).(*pb.TunnelHello)
		initial.Signature = nil
		if !proto.Equal(unsigned, initial) {
			return nil, status.Error(codes.Unauthenticated, "tunnel proof changed hello")
		}
		payload, err := pb.TunnelSigningPayload(proof, nonce)
		if err != nil || !ed25519.Verify(hello.PublicKey, payload, proof.Signature) {
			return nil, status.Error(codes.Unauthenticated, "invalid tunnel signature")
		}
		principal.id = "node:" + hello.NodeId + ":" + hex.EncodeToString(hello.PublicKey)
	} else {
		if len(hello.PublicKey) != 0 || len(hello.Signature) != 0 || hello.Key == "" {
			return nil, status.Error(codes.Unauthenticated, "missing tunnel credentials")
		}
		digest := sha256.Sum256([]byte(hello.Key))
		principal.id = "key:" + hex.EncodeToString(digest[:])
	}
	if !tunnelAuthorized(hello) {
		return nil, status.Error(codes.PermissionDenied, "tunnel access denied")
	}
	return principal, nil
}

func receiveTunnelHandshake(stream pb.HarpService_TunnelServer) (*pb.TunnelFrame, error) {
	type result struct {
		frame *pb.TunnelFrame
		err   error
	}
	ch := make(chan result, 1)
	go func() { frame, err := stream.Recv(); ch <- result{frame, err} }()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.frame, r.err
	case <-stream.Context().Done():
		return nil, stream.Context().Err()
	case <-timer.C:
		return nil, status.Error(codes.DeadlineExceeded, "tunnel handshake timed out")
	}
}
