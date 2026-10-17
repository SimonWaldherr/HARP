package main

import (
	"fmt"
	"regexp"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBackendRegistryReadersAndWriters(t *testing.T) {
	var mu backendRegistryMutex
	var first, second int
	var wg sync.WaitGroup
	for writer := 0; writer < 2; writer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				mu.Lock()
				first++
				runtime.Gosched()
				second = first
				mu.Unlock()
			}
		}()
	}
	for reader := 0; reader < 16; reader++ {
		wg.Add(1)
		go func(monitoring bool) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				var unlock func()
				if monitoring {
					mu.RLock()
					unlock = mu.RUnlock
				} else {
					readMu := mu.readLock()
					unlock = readMu.RUnlock
				}
				if first != second {
					t.Errorf("reader observed partial registry update: %d != %d", first, second)
				}
				unlock()
			}
		}(reader%2 == 0)
	}
	wg.Wait()
	if first != 200 || second != 200 {
		t.Fatalf("lost registry updates: %d, %d", first, second)
	}
}

func BenchmarkBackendReservationParallel(b *testing.B) {
	for _, strategy := range []string{loadBalancingRoundRobin, loadBalancingLeast} {
		for _, routeCount := range []int{1, 32} {
			b.Run(fmt.Sprintf("%s/Routes%d", strategy, routeCount), func(b *testing.B) {
				isolateServiceRegistry(b)
				originalConfig := config
				config = Config{LoadBalancingStrategy: strategy}
				b.Cleanup(func() { config = originalConfig })
				paths := make([]string, routeCount)
				backendsMu.Lock()
				for i := range paths {
					paths[i] = fmt.Sprintf("/service/%d", i)
					route := registeredRoute{path: paths[i], domain: "test", domainPattern: regexp.MustCompile("^test$")}
					for replica := 0; replica < 4; replica++ {
						addBackendToPool(backendKey(route.domain, route.path), route, &backendConn{})
					}
				}
				backendsMu.Unlock()
				var workers atomic.Uint64
				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(p *testing.PB) {
					path := paths[(workers.Add(1)-1)%uint64(len(paths))]
					for p.Next() {
						conn, _, _ := reserveBackend("test", path)
						if conn == nil {
							b.Error("no backend reserved")
							return
						}
						conn.inflight.Add(-1)
					}
				})
			})
		}
	}
}

func TestReservationsAcrossRoutesRespectSharedCapacity(t *testing.T) {
	for _, strategy := range []string{loadBalancingRoundRobin, loadBalancingFirst, loadBalancingLeast, loadBalancingWeighted, loadBalancingWeightedLeast} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%v", strategy, legacy), func(t *testing.T) {
				isolateServiceRegistry(t)
				originalConfig := config
				config = Config{LoadBalancingStrategy: strategy}
				t.Cleanup(func() { config = originalConfig })
				conn := &backendConn{maxInflight: 7, protocolVersion: 1}
				paths := make([]string, 8)
				backendsMu.Lock()
				for i := range paths {
					paths[i] = fmt.Sprintf("/shared/%d", i)
					route := registeredRoute{path: paths[i], domain: "test", domainPattern: regexp.MustCompile("^test$")}
					if legacy {
						route.pattern = regexp.MustCompile("^test" + regexp.QuoteMeta(paths[i]) + "$")
						route.domainPattern = nil
					}
					addBackendToPool(backendKey(route.domain, route.path), route, conn)
				}
				backendsMu.Unlock()
				var wg sync.WaitGroup
				var reserved atomic.Int64
				start := make(chan struct{})
				for i := 0; i < 256; i++ {
					wg.Add(1)
					go func(path string) {
						defer wg.Done()
						<-start
						if chosen, _, _ := reserveBackend("test", path); chosen != nil {
							reserved.Add(1)
						}
					}(paths[i%len(paths)])
				}
				close(start)
				wg.Wait()
				if got := reserved.Load(); got != conn.maxInflight || conn.inflight.Load() != conn.maxInflight {
					t.Fatalf("reserved %d requests, inflight %d, limit %d", got, conn.inflight.Load(), conn.maxInflight)
				}
				conn.inflight.Add(-1)
				if chosen, _, _ := reserveBackend("test", paths[0]); chosen != conn {
					t.Fatal("released shared capacity was not reused")
				}
			})
		}
	}
}

func TestConcurrentLeastLoadedReservations(t *testing.T) {
	for _, strategy := range []string{loadBalancingLeast, loadBalancingWeightedLeast} {
		t.Run(strategy, func(t *testing.T) {
			isolateServiceRegistry(t)
			originalConfig := config
			config = Config{LoadBalancingStrategy: strategy}
			t.Cleanup(func() { config = originalConfig })
			route := registeredRoute{path: "/balanced", domain: "test", domainPattern: regexp.MustCompile("^test$")}
			conns := make([]*backendConn, 3)
			backendsMu.Lock()
			for i := range conns {
				weight := uint32(1)
				if strategy == loadBalancingWeightedLeast {
					weight = uint32(i + 1)
				}
				conns[i] = &backendConn{weight: weight}
				addBackendToPool(backendKey(route.domain, route.path), route, conns[i])
			}
			backendsMu.Unlock()
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < 120; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if chosen, _, _ := reserveBackend("test", route.path); chosen == nil {
						t.Error("no backend reserved")
					}
				}()
			}
			close(start)
			wg.Wait()
			for i, conn := range conns {
				want := int64(40)
				if strategy == loadBalancingWeightedLeast {
					want = 20 * int64(i+1)
				}
				if got := conn.inflight.Load(); got != want {
					t.Errorf("replica %d reserved %d requests, want %d", i, got, want)
				}
			}
		})
	}
}

func TestReservationsWithConcurrentReleaseAndPoolUpdates(t *testing.T) {
	for _, strategy := range []string{loadBalancingRoundRobin, loadBalancingFirst, loadBalancingLeast, loadBalancingWeighted, loadBalancingWeightedLeast} {
		t.Run(strategy, func(t *testing.T) {
			isolateServiceRegistry(t)
			originalConfig := config
			config = Config{LoadBalancingStrategy: strategy}
			t.Cleanup(func() { config = originalConfig })
			primary := &backendConn{maxInflight: 3, protocolVersion: 1}
			joining := &backendConn{maxInflight: 2, protocolVersion: 1}
			routes := make([]registeredRoute, 4)
			backendsMu.Lock()
			for i := range routes {
				routes[i] = registeredRoute{path: fmt.Sprintf("/churn/%d", i), domain: "test", domainPattern: regexp.MustCompile("^test$")}
				addBackendToPool(backendKey("test", routes[i].path), routes[i], primary)
			}
			backendsMu.Unlock()
			var wg sync.WaitGroup
			var successes atomic.Int64
			start := make(chan struct{})
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 100; i++ {
					route := routes[i%len(routes)]
					key := backendKey("test", route.path)
					backendsMu.Lock()
					addBackendToPool(key, route, joining)
					backendsMu.Unlock()
					backendsMu.Lock()
					removeBackendFromPool(key, joining)
					backendsMu.Unlock()
				}
			}()
			for i := 0; i < 32; i++ {
				wg.Add(1)
				go func(path string) {
					defer wg.Done()
					<-start
					for j := 0; j < 100; j++ {
						conn, _, _ := reserveBackend("test", path)
						if conn == nil {
							continue // all shared slots may be in use
						}
						if got := conn.inflight.Load(); got > conn.maxInflight {
							t.Errorf("capacity exceeded: %d > %d", got, conn.maxInflight)
						}
						if got := conn.inflight.Add(-1); got < 0 {
							t.Errorf("negative inflight count: %d", got)
						}
						successes.Add(1)
					}
				}(routes[i%len(routes)].path)
			}
			close(start)
			wg.Wait()
			if successes.Load() == 0 || primary.inflight.Load() != 0 || joining.inflight.Load() != 0 {
				t.Fatalf("no progress or leaked reservations: successes=%d, primary=%d, joining=%d", successes.Load(), primary.inflight.Load(), joining.inflight.Load())
			}
		})
	}
}
