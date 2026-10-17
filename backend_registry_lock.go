package main

import (
	"math/rand/v2"
	"sync"
)

// backendRegistryMutex spreads the hot routing reader count across locks.
// Monitoring readers can use RLock/RUnlock as before. Writers take that lock
// first, then all routing shards, and therefore exclude both kinds of readers.
// A routing operation must hold only one shard and must not acquire another
// registry lock while holding it.
type backendRegistryMutex struct {
	monitoring sync.RWMutex
	readers    [32]backendRegistryReadShard
}

type backendRegistryReadShard struct {
	sync.RWMutex
	_ [128]byte // keep neighbouring reader counters on separate cache lines
}

// readLock returns the already-locked routing shard, which the caller unlocks.
func (m *backendRegistryMutex) readLock() *sync.RWMutex {
	mu := &m.readers[rand.Uint64()%uint64(len(m.readers))].RWMutex
	mu.RLock()
	return mu
}

func (m *backendRegistryMutex) Lock() {
	m.monitoring.Lock()
	for i := range m.readers {
		m.readers[i].Lock()
	}
}

func (m *backendRegistryMutex) Unlock() {
	for i := len(m.readers) - 1; i >= 0; i-- {
		m.readers[i].Unlock()
	}
	m.monitoring.Unlock()
}

func (m *backendRegistryMutex) RLock()   { m.monitoring.RLock() }
func (m *backendRegistryMutex) RUnlock() { m.monitoring.RUnlock() }
