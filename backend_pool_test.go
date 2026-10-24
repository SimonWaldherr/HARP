package main

import (
	"context"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func assertNoRemovedConnections(t *testing.T, conns []*backendConn) {
	t.Helper()
	for i, conn := range conns[len(conns):cap(conns)] {
		if conn != nil {
			t.Fatalf("pool backing storage still retains a removed connection at slot %d", len(conns)+i)
		}
	}
}

func TestBackendPoolReleasesRemovedConnections(t *testing.T) {
	isolateServiceRegistry(t)
	route := registeredRoute{domain: "test", path: "/retained"}
	key := backendKey(route.domain, route.path)
	conns := []*backendConn{{protocolVersion: 1}, {protocolVersion: 1}, {protocolVersion: 1}}
	backendsMu.Lock()
	defer backendsMu.Unlock()
	for _, conn := range conns {
		if !addBackendToPool(key, route, conn) {
			t.Fatal("registration failed")
		}
	}
	pool := backends[key]
	for _, conn := range conns {
		removeBackendFromPool(key, conn)
		assertNoRemovedConnections(t, pool.conns)
	}
	if backends[key] != pool || len(pool.conns) != 0 {
		t.Fatal("offline service resource was not retained")
	}
}

func TestPrivatePoolReleasesRemovedConnections(t *testing.T) {
	hub := newPrivateTunnelHub()
	first := &tunnelProvider{principal: &tunnelPrincipal{hello: &pb.TunnelHello{Service: "test"}}, ctx: context.Background(), load: &backendConn{}}
	second := &tunnelProvider{principal: first.principal, ctx: context.Background(), load: &backendConn{}}
	for _, provider := range []*tunnelProvider{first, second} {
		if err := hub.add(provider); err != nil {
			t.Fatal(err)
		}
	}
	pool := &hub.services["test"].pool
	hub.remove(first)
	assertNoRemovedConnections(t, pool.conns)
	hub.remove(second)
	assertNoRemovedConnections(t, pool.conns)
}
