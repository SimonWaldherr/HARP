package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestDiskCacheSizeCountsJSONEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache[1]")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d.json", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{".hidden.json", "other.JSON", "data.json.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "directory.json"), 0755); err != nil {
		t.Fatal(err)
	}
	cache := &DiskCache{dir: dir}
	if got := cache.Size(); got != 302 {
		t.Fatalf("size = %d, want 302", got)
	}
	cache.Clear()
	if got := cache.Size(); got != 0 {
		t.Fatalf("size after clear = %d, want 0", got)
	}
	for _, name := range []string{"other.JSON", "data.json.tmp"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("clear removed non-cache entry %q: %v", name, err)
		}
	}
	if got := (&DiskCache{dir: filepath.Join(dir, "missing")}).Size(); got != 0 {
		t.Fatalf("missing directory size = %d, want 0", got)
	}
}

func TestDiskCacheRemovesInvalidAndExpiredEntries(t *testing.T) {
	for name, data := range map[string]string{
		"invalid":          `not valid JSON`,
		"expired":          `{"resp":{},"expiresAt":"2000-01-01T00:00:00Z"}`,
		"missing response": `{"expiresAt":"2100-01-01T00:00:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "key.json")
			if err := os.WriteFile(filename, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			cache := &DiskCache{dir: dir}
			if response, ok := cache.Get("key"); ok || response != nil {
				t.Fatal("invalid cache entry was accepted")
			}
			if _, err := os.Stat(filename); !os.IsNotExist(err) {
				t.Fatalf("invalid cache entry was not removed: %v", err)
			}
		})
	}
}

func BenchmarkDiskCacheSize(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("Entries%d", count), func(b *testing.B) {
			dir := b.TempDir()
			for i := 0; i < count; i++ {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%06d.json", i)), nil, 0600); err != nil {
					b.Fatal(err)
				}
			}
			cache := &DiskCache{dir: dir}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if size := cache.Size(); size != count {
					b.Fatalf("size = %d, want %d", size, count)
				}
			}
		})
	}
}

func BenchmarkDiskCacheSetParallel(b *testing.B) {
	for _, shared := range []bool{false, true} {
		b.Run(fmt.Sprintf("SharedKey%v", shared), func(b *testing.B) {
			cache := &DiskCache{dir: b.TempDir(), ttl: time.Hour}
			response := &pb.HTTPResponse{Status: 200, Body: strings.Repeat("x", 1024)}
			var workers atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(p *testing.PB) {
				key := "shared"
				if !shared {
					key = fmt.Sprintf("key-%d", workers.Add(1))
				}
				for p.Next() {
					cache.Set(key, response)
				}
			})
		})
	}
}
