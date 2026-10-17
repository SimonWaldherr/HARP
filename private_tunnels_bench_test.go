package main

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/SimonWaldherr/HARP/harpserver"
)

// Real TCP sockets and verified TLS on both relay legs, not an in-memory transport.
func BenchmarkPrivateTunnel(b *testing.B) {
	for _, size := range []int{32, 32768} {
		name := "Ping32"
		if size > 32 {
			name = "Echo32KiB"
		}
		b.Run(name, func(b *testing.B) {
			target := privateTarget(b, func(c net.Conn) { io.Copy(c, c) })
			address, tlsOptions, _ := privateRelayFixture(b, Config{PrivateTunnels: []PrivateTunnelRule{{Service: "bench", PublishKey: "publish", ConnectKey: "connect"}}})
			agent := &harpserver.TunnelAgent{ProxyURL: address, TLS: tlsOptions}
			runTunnelPublisher(b, agent, harpserver.TunnelPublication{Service: "bench", Target: target, Key: "publish"})
			front := runTunnelForward(b, agent, "bench", "connect")
			c, err := net.Dial("tcp", front)
			if err != nil {
				b.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(time.Minute))
			payload, reply := make([]byte, size), make([]byte, size)
			roundtrip := func() {
				if _, err := c.Write(payload); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(c, reply); err != nil {
					b.Fatal(err)
				}
			}
			roundtrip() // Exclude connection setup from established-session latency.
			b.ReportAllocs()
			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				roundtrip()
			}
			b.StopTimer()
		})
	}
}
