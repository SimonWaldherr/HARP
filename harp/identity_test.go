package harp

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestIdentityFilesAndSignedRegistration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "node.pem")
	pub, err := GenerateIdentity(file)
	if err != nil {
		t.Fatal(err)
	}
	key, err := LoadIdentity(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key.Public().(ed25519.PublicKey), pub) {
		t.Fatal("wrong persisted key")
	}
	info, _ := os.Stat(file)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("private key permissions %v", info.Mode())
	}
	if _, err := GenerateIdentity(file); err == nil {
		t.Fatal("overwrote identity")
	}
	nonce := make([]byte, 32)
	rand.Read(nonce)
	reg := &Registration{Name: "backend", NodeId: NodeID(pub), PublicKey: pub, Routes: []*Route{{Path: "/api", Domain: "example.com"}}}
	payload, err := RegistrationPayload(reg, nonce)
	if err != nil {
		t.Fatal(err)
	}
	reg.Signature = ed25519.Sign(key, payload)
	check, _ := RegistrationPayload(reg, nonce)
	if !ed25519.Verify(pub, check, reg.Signature) {
		t.Fatal("signature round trip failed")
	}
	reg.Routes[0].Path = "/admin"
	check, _ = RegistrationPayload(reg, nonce)
	if ed25519.Verify(pub, check, reg.Signature) {
		t.Fatal("route tampering accepted")
	}
	reg.Routes[0].Path = "/api"
	nonce[0] ^= 1
	check, _ = RegistrationPayload(reg, nonce)
	if ed25519.Verify(pub, check, reg.Signature) {
		t.Fatal("replayed challenge accepted")
	}
}
