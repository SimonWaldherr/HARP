package harp

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"
)

func TestHeaderValuesFromHTTPIndependentStorage(t *testing.T) {
	headers := http.Header{
		"Accept":  {"application/json", "text/plain"},
		"X-Trace": {"trace"},
		"X-Empty": {},
		"X-Nil":   nil,
	}
	converted := HeaderValuesFromHTTP(headers)
	byName := make(map[string]*HTTPHeader, len(converted))
	for _, header := range converted {
		byName[header.Name] = header
	}
	headers["Accept"][0] = "changed source"
	if got := byName["Accept"].Values[0]; got != "application/json" {
		t.Fatalf("source mutation changed converted values: %q", got)
	}
	byName["Accept"].Values[1] = "changed result"
	if got := headers["Accept"][1]; got != "text/plain" {
		t.Fatalf("result mutation changed source values: %q", got)
	}
	byName["Accept"].Values = append(byName["Accept"].Values, "extra")
	if got := byName["X-Trace"].Values[0]; got != "trace" {
		t.Fatalf("append overwrote another header: %q", got)
	}
	byName["X-Trace"].Values = append(byName["X-Trace"].Values, "extra trace")
	if got := byName["Accept"].Values[0]; got != "application/json" {
		t.Fatalf("append overwrote another header: %q", got)
	}
	for _, name := range []string{"X-Empty", "X-Nil"} {
		if byName[name] == nil || byName[name].Values != nil {
			t.Fatalf("empty header %q was not preserved with nil values", name)
		}
	}
}

var benchmarkHeaderValues []*HTTPHeader

func BenchmarkHeaderValuesFromHTTP(b *testing.B) {
	for _, count := range []int{0, 8, 32} {
		b.Run(fmt.Sprintf("Headers%d", count), func(b *testing.B) {
			headers := make(http.Header, count)
			for i := 0; i < count; i++ {
				headers[fmt.Sprintf("X-Header-%d", i)] = []string{"first", "second"}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				benchmarkHeaderValues = HeaderValuesFromHTTP(headers)
			}
		})
	}
}

func TestHTTPHeaderFromProtoPreservesRepeatedHeaders(t *testing.T) {
	values := []*HTTPHeader{{
		Name:   "Set-Cookie",
		Values: []string{"a=1", "b=2"},
	}}

	headers := HTTPHeaderFromProto(map[string]string{"Set-Cookie": "legacy=1"}, values)
	got := headers.Values("Set-Cookie")
	if len(got) != 2 || got[0] != "a=1" || got[1] != "b=2" {
		t.Fatalf("expected repeated Set-Cookie values to be preserved, got %#v", got)
	}
}

func TestHeaderValuesFromHTTPRoundTrip(t *testing.T) {
	headers := http.Header{}
	headers.Add("Accept", "application/json")
	headers.Add("Accept", "text/event-stream")

	roundTrip := HTTPHeaderFromProto(nil, HeaderValuesFromHTTP(headers))
	got := roundTrip.Values("Accept")
	if len(got) != 2 || got[0] != "application/json" || got[1] != "text/event-stream" {
		t.Fatalf("expected repeated Accept values to round trip, got %#v", got)
	}
}

func TestBodyBytesFromProtoPrefersBinaryBody(t *testing.T) {
	got := BodyBytesFromProto("legacy", []byte{0, 1, 2})
	if !bytes.Equal(got, []byte{0, 1, 2}) {
		t.Fatalf("expected binary body to win, got %#v", got)
	}
}
