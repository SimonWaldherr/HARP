package main

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestMemoryCacheRefreshPreservesOtherEntries(t *testing.T) {
	cache := NewMemoryCache()
	cache.maxItems = 2
	cache.ttl = time.Hour
	cache.Set("old", &pb.HTTPResponse{Body: "old"})
	cache.Set("refresh", &pb.HTTPResponse{Body: "before"})
	cache.Set("refresh", &pb.HTTPResponse{Body: "after"})
	if _, ok := cache.Get("old"); !ok {
		t.Fatal("refresh evicted an unrelated entry")
	}
	if got, ok := cache.Get("refresh"); !ok || got.Body != "after" {
		t.Fatal("refresh did not replace the response")
	}
	cache.Set("new", &pb.HTTPResponse{})
	if _, ok := cache.Get("old"); ok {
		t.Fatal("expected the earliest-expiring entry to be evicted")
	}
	if _, ok := cache.Get("refresh"); !ok {
		t.Fatal("refreshed entry was evicted too soon")
	}
}

func TestMemoryCacheEvictsEmptyKey(t *testing.T) {
	cache := NewMemoryCache()
	cache.maxItems = 1
	cache.ttl = time.Hour
	cache.Set("", &pb.HTTPResponse{})
	cache.Set("replacement", &pb.HTTPResponse{})
	if cache.Size() != 1 {
		t.Fatal("empty key bypassed the cache capacity")
	}
	if _, ok := cache.Get(""); ok {
		t.Fatal("empty key was not evicted")
	}
}

func TestMemoryCacheEvictionFollowsExpiry(t *testing.T) {
	cache := NewMemoryCache()
	cache.maxItems = 3
	cache.ttl = 3 * time.Hour
	cache.Set("long", &pb.HTTPResponse{})
	cache.ttl = 2 * time.Hour
	cache.Set("medium", &pb.HTTPResponse{})
	cache.ttl = time.Hour
	cache.Set("short", &pb.HTTPResponse{})
	cache.ttl = 4 * time.Hour
	cache.Set("new", &pb.HTTPResponse{})
	if _, ok := cache.Get("short"); ok {
		t.Fatal("expected eviction by expiry, not insertion order")
	}
	// Moving an existing deadline earlier must also reorder eviction.
	cache.ttl = time.Minute
	cache.Set("long", &pb.HTTPResponse{})
	cache.ttl = time.Hour
	cache.Set("next", &pb.HTTPResponse{})
	if _, ok := cache.Get("long"); ok {
		t.Fatal("shortened expiry was not respected")
	}
}

func TestMemoryCacheMixedOperations(t *testing.T) {
	cache := NewMemoryCache()
	cache.maxItems = 8
	rng := rand.New(rand.NewPCG(1, 2))
	model := make(map[string]*pb.HTTPResponse)
	for step := 0; step < 1000; step++ {
		key := fmt.Sprintf("key-%d", rng.IntN(16))
		switch rng.IntN(20) {
		case 0:
			cache.Clear()
			clear(model)
		case 1, 2, 3:
			cache.Delete(key)
			delete(model, key)
		default:
			if _, exists := model[key]; !exists && len(model) == cache.maxItems {
				var earliest *cacheItem
				for _, item := range cache.items {
					if earliest == nil || item.expiresAt.Before(earliest.expiresAt) {
						earliest = item
					}
				}
				delete(model, earliest.key)
			}
			cache.ttl = time.Duration(1+rng.IntN(100)) * time.Hour
			response := &pb.HTTPResponse{Body: fmt.Sprint(step)}
			cache.Set(key, response)
			model[key] = response
		}
		if cache.Size() != len(model) || len(cache.expiry) != len(model) {
			t.Fatalf("step %d: cache or expiry index size differs from model", step)
		}
		for key, want := range model {
			if got, ok := cache.Get(key); !ok || got != want {
				t.Fatalf("step %d: unexpected response for %s", step, key)
			}
		}
	}
}

func TestMemoryCacheConcurrentOperations(t *testing.T) {
	cache := NewMemoryCache()
	cache.maxItems = 16
	cache.ttl = time.Nanosecond
	response := &pb.HTTPResponse{Status: 200}
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Go(func() {
			for i := 0; i < 500; i++ {
				key := fmt.Sprintf("key-%d", i%32)
				cache.Set(key, response)
				cache.Get(key)
				if i%3 == 0 {
					cache.Delete(key)
				}
				if i%97 == 0 {
					cache.Clear()
				}
			}
		})
	}
	wg.Wait()
	if cache.Size() > cache.maxItems || len(cache.expiry) != cache.Size() {
		t.Fatal("concurrent operations left inconsistent cache capacity")
	}
}
