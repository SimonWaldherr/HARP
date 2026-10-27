//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

// A FIFO pauses the old read while Set atomically replaces its pathname.
func TestDiskCacheKeepsReplacementAfterStaleRead(t *testing.T) {
	for name, stale := range map[string]string{
		"expired": `{"resp":{},"expiresAt":"2000-01-01T00:00:00Z"}`,
		"invalid": `not valid JSON`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			filename := filepath.Join(dir, "key.json")
			if err := syscall.Mkfifo(filename, 0600); err != nil {
				t.Fatal(err)
			}
			cache := &DiskCache{dir: dir, ttl: time.Hour}
			result := make(chan bool, 1)
			go func() { _, ok := cache.Get("key"); result <- ok }()
			writer, err := os.OpenFile(filename, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			cache.Set("key", &pb.HTTPResponse{Body: "fresh"})
			_, writeErr := writer.WriteString(stale)
			closeErr := writer.Close()
			if writeErr != nil || closeErr != nil {
				t.Fatalf("writing stale response: %v / %v", writeErr, closeErr)
			}
			select {
			case hit := <-result:
				if hit {
					t.Fatal("stale response was accepted")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stale read did not finish")
			}
			if response, ok := cache.Get("key"); !ok || response.Body != "fresh" {
				t.Fatal("a stale read removed the replacement")
			}
		})
	}
}

func TestDiskCacheDoesNotRereadInvalidFIFO(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "key.json")
	if err := syscall.Mkfifo(filename, 0600); err != nil {
		t.Fatal(err)
	}
	cache := &DiskCache{dir: dir, ttl: time.Hour}
	result := make(chan bool, 1)
	go func() { _, ok := cache.Get("key"); result <- ok }()
	writer, err := os.OpenFile(filename, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := writer.WriteString("invalid JSON")
	closeErr := writer.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("writing response: %v / %v", writeErr, closeErr)
	}
	select {
	case hit := <-result:
		if hit {
			t.Fatal("invalid response was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup blocked while rereading a FIFO")
	}
}
