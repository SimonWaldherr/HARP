package harp

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"

	"google.golang.org/protobuf/proto"
)

// NodeID is a stable default identity derived from a public key.
func NodeID(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return "node-" + hex.EncodeToString(sum[:16])
}

// RegistrationPayload binds the entire registration to a fresh server nonce.
func RegistrationPayload(reg *Registration, nonce []byte) ([]byte, error) {
	if len(nonce) != 32 {
		return nil, errors.New("invalid authentication challenge")
	}
	copy := proto.Clone(reg).(*Registration)
	copy.Signature = nil
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(copy)
	if err != nil {
		return nil, err
	}
	payload := append([]byte("HARP registration Ed25519 v1\x00"), nonce...)
	return append(payload, data...), nil
}

// GenerateIdentity creates a PKCS#8 Ed25519 key without overwriting a file.
func GenerateIdentity(path string) (ed25519.PublicKey, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	err = pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: der})
	closeErr := f.Close()
	if err != nil {
		return nil, err
	}
	return pub, closeErr
}

func LoadIdentity(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(data)
	if block == nil || len(rest) != 0 {
		return nil, errors.New("expected a single PKCS#8 PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("identity must be an Ed25519 private key")
	}
	return key, nil
}
