package harp

import (
	"errors"
	"regexp"

	"google.golang.org/protobuf/proto"
)

const TunnelVersion uint32 = 1

const TunnelChunkSize = 32 * 1024
const TunnelMaxChunkSize = 64 * 1024

var tunnelServicePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func ValidTunnelService(service string) bool { return tunnelServicePattern.MatchString(service) }

func TunnelSigningPayload(hello *TunnelHello, nonce []byte) ([]byte, error) {
	if hello == nil || len(nonce) != 32 {
		return nil, errors.New("invalid tunnel authentication challenge")
	}
	copy := proto.Clone(hello).(*TunnelHello)
	copy.Signature = nil
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(copy)
	if err != nil {
		return nil, err
	}
	payload := append([]byte("HARP private tunnel Ed25519 v1\x00"), nonce...)
	return append(payload, data...), nil
}

func TunnelReadyFrame() *TunnelFrame {
	return &TunnelFrame{Payload: &TunnelFrame_Ready{Ready: &TunnelReady{Version: TunnelVersion}}}
}
