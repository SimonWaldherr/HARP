package main

import (
	"fmt"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func BenchmarkMemoryCache(b *testing.B) {
	for _, capacity := range []int{100, 1000, 10000} {
		for _, workload := range []string{"Evict", "Update", "HitParallel"} {
			b.Run(fmt.Sprintf("%s/%d", workload, capacity), func(b *testing.B) {
				cache := NewMemoryCache()
				cache.maxItems = capacity
				cache.ttl = time.Hour
				response := &pb.HTTPResponse{Status: 200, Body: "cached response"}
				keys := make([]string, capacity+1)
				for i := range keys {
					keys[i] = fmt.Sprintf("key-%d", i)
					if i < capacity {
						cache.Set(keys[i], response)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				if workload == "HitParallel" {
					b.RunParallel(func(p *testing.PB) {
						for p.Next() {
							if _, ok := cache.Get(keys[0]); !ok {
								b.Error("expected cache hit")
							}
						}
					})
					return
				}
				for i := 0; i < b.N; i++ {
					key := keys[0]
					if workload == "Evict" {
						key = keys[(i+capacity)%len(keys)]
					}
					cache.Set(key, response)
				}
			})
		}
	}
}
