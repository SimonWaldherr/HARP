package harpserver

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"strings"

	pb "github.com/SimonWaldherr/HARP/harp"
)

// IdentityOptions enables challenge-response authentication; no shared-key
// fallback is attempted if authentication fails. Keys are PKCS#8 PEM files.
type IdentityOptions struct {
	// EnrollmentTokenFile is optional and only used for first-time enrollment.
	EnrollmentTokenFile string `json:"enrollmentTokenFile,omitempty"`
	NodeID              string `json:"nodeId"`
	PrivateKeyFile      string `json:"privateKeyFile"`
}

func registerBackend(stream pb.HarpService_ProxyClient, reg *pb.Registration, identity *IdentityOptions) error {
	_, err := registerServices(stream, reg, identity, nil)
	return err
}

func registerServices(stream pb.HarpService_ProxyClient, reg *pb.Registration, identity *IdentityOptions, options *RegistrationOptions) (*pb.RegistrationResult, error) {
	if err := configureRegistration(reg, options); err != nil {
		return nil, err
	}
	if options != nil {
		if err := negotiateServiceProtocol(stream); err != nil {
			return nil, err
		}
	}
	if identity == nil {
		if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}}); err != nil {
			return nil, err
		}
		if options == nil {
			return nil, nil
		}
		return receiveRegistrationResult(stream, reg, options)
	}
	key, err := pb.LoadIdentity(identity.PrivateKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load identity: %w", err)
	}
	reg.PublicKey = key.Public().(ed25519.PublicKey)
	reg.NodeId = identity.NodeID
	if reg.NodeId == "" {
		reg.NodeId = pb.NodeID(reg.PublicKey)
	}
	reg.Key = ""
	if identity.EnrollmentTokenFile != "" {
		data, err := os.ReadFile(identity.EnrollmentTokenFile)
		if err != nil {
			return nil, fmt.Errorf("load enrollment token: %w", err)
		}
		reg.EnrollmentToken = strings.TrimSpace(string(data))
	}
	if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_AuthHello{AuthHello: &pb.AuthHello{NodeId: reg.NodeId}}}); err != nil {
		return nil, err
	}
	msg, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	challenge := msg.GetAuthChallenge()
	if challenge == nil {
		return nil, errors.New("proxy does not support public-key authentication")
	}
	payload, err := pb.RegistrationPayload(reg, challenge.Nonce)
	if err != nil {
		return nil, err
	}
	reg.Signature = ed25519.Sign(key, payload)
	if err := stream.Send(&pb.ClientMessage{Payload: &pb.ClientMessage_Registration{Registration: reg}}); err != nil {
		return nil, err
	}
	return receiveRegistrationResult(stream, reg, options)
}

func receiveRegistrationResult(stream pb.HarpService_ProxyClient, reg *pb.Registration, options *RegistrationOptions) (*pb.RegistrationResult, error) {
	msg, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	result := msg.GetRegistrationResult()
	if result == nil || len(result.Routes) == 0 {
		return nil, errors.New("proxy did not acknowledge registration")
	}
	if err := validateServiceResult(result, options); err != nil {
		return nil, err
	}
	reg.Routes = result.Routes
	return result, nil
}
