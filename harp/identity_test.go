package harp

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/dynamicpb"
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

// Older peers retain unknown Protobuf fields. Registration signatures must
// remain valid when those peers re-encode the advertised capabilities.
func TestRegistrationSignatureWithOlderSchema(t *testing.T) {
	oldFile := protodesc.ToFileDescriptorProto(File_harp_harp_proto)
	for _, message := range oldFile.MessageType {
		if message.GetName() == "Registration" {
			fields := message.Field[:0]
			for _, field := range message.Field {
				if field.GetNumber() < 15 {
					fields = append(fields, field)
				}
			}
			message.Field = fields
		}
	}
	desc, err := protodesc.NewFile(oldFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{1}, 32)
	reg := &Registration{Name: "node", NodeId: NodeID(pub), PublicKey: pub, Routes: []*Route{{Path: "/api"}}, SupportsHttpTrailers: true, SupportsStreamingUploads: true}
	payload, err := RegistrationPayload(reg, nonce)
	if err != nil {
		t.Fatal(err)
	}
	reg.Signature = ed25519.Sign(key, payload)
	wire, err := proto.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	legacy := dynamicpb.NewMessage(desc.Messages().ByName("Registration"))
	if err := proto.Unmarshal(wire, legacy); err != nil {
		t.Fatal(err)
	}
	signature := bytes.Clone(legacy.Get(legacy.Descriptor().Fields().ByName("signature")).Bytes())
	legacy.Clear(legacy.Descriptor().Fields().ByName("signature"))
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacyPayload := append([]byte("HARP registration Ed25519 v1\x00"), nonce...)
	legacyPayload = append(legacyPayload, data...)
	if !ed25519.Verify(pub, legacyPayload, signature) {
		t.Fatal("older schema could not verify the registration")
	}
}
