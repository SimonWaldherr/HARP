package harp

import (
	"bytes"
	"fmt"
	"net/http"
	"reflect"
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

func TestHTTPHeaderFromProtoMergesNamesAndResetsEmptyValues(t *testing.T) {
	values := []*HTTPHeader{
		nil,
		{Name: "", Values: []string{"ignored"}},
		{Name: "set-cookie", Values: []string{"a=1", "b=2"}},
		{Name: "Set-Cookie", Values: []string{"c=3"}},
		{Name: "x-reset", Values: []string{"discarded"}},
		{Name: "X-Reset"},
		{Name: "x-reset", Values: []string{"retained"}},
		{Name: "X-Empty", Values: []string{}},
		{Name: "x-raw-empty"},
		{Name: "X-Adjacent", Values: []string{"unchanged"}},
	}
	got := HTTPHeaderFromProto(map[string]string{"X-Legacy": "ignored"}, values)
	want := http.Header{
		"Set-Cookie": {"a=1", "b=2", "c=3"},
		"X-Reset":    {"retained"}, "X-Empty": nil, "X-Adjacent": {"unchanged"},
		"x-raw-empty": nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded headers = %#v, want %#v", got, want)
	}
	values[2].Values[0] = "changed source"
	if got.Get("Set-Cookie") != "a=1" {
		t.Fatal("source mutation changed the decoded headers")
	}
	got["Set-Cookie"][1] = "changed result"
	if values[2].Values[1] != "b=2" {
		t.Fatal("decoded header mutation changed the wire message")
	}
	got["X-Empty"] = append(got["X-Empty"], "new")
	got["X-Reset"] = append(got["X-Reset"], "extra")
	if got.Get("X-Adjacent") != "unchanged" {
		t.Fatal("append overwrote an adjacent header")
	}
	if empty := HTTPHeaderFromProto(nil, nil); empty == nil || len(empty) != 0 {
		t.Fatal("empty wire headers must decode to a writable header map")
	}
}

func TestHTTPHeaderFromProtoManyEntries(t *testing.T) {
	values := make([]*HTTPHeader, 10000)
	for i := range values {
		values[i] = &HTTPHeader{Name: "X-Empty"}
	}
	for i := 0; i < 128; i++ {
		values = append(values, &HTTPHeader{Name: fmt.Sprintf("X-Value-%d", i), Values: []string{fmt.Sprint(i)}})
	}
	got := HTTPHeaderFromProto(nil, values)
	if len(got) != 129 || got["X-Empty"] != nil {
		t.Fatalf("unexpected decoded headers: %d entries", len(got))
	}
	for i := 0; i < 128; i++ {
		if got.Get(fmt.Sprintf("X-Value-%d", i)) != fmt.Sprint(i) {
			t.Fatalf("missing header %d", i)
		}
	}
}

var benchmarkHTTPHeaders http.Header

func BenchmarkHTTPHeaderFromProto(b *testing.B) {
	for _, count := range []int{0, 8, 32} {
		for _, repeated := range []bool{false, true} {
			b.Run(fmt.Sprintf("Headers%d/Repeated%v", count, repeated), func(b *testing.B) {
				legacy := make(map[string]string, count)
				var values []*HTTPHeader
				for i := 0; i < count; i++ {
					name := fmt.Sprintf("X-Header-%d", i)
					legacy[name] = "first"
					if repeated {
						values = append(values, &HTTPHeader{Name: name, Values: []string{"first", "second"}})
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					benchmarkHTTPHeaders = HTTPHeaderFromProto(legacy, values)
				}
			})
		}
	}
}

func BenchmarkHTTPHeaderFromProtoDuplicateEmpty(b *testing.B) {
	values := make([]*HTTPHeader, 10000)
	for i := range values {
		values[i] = &HTTPHeader{Name: "X-Empty"}
	}
	b.ReportAllocs()
	for b.Loop() {
		benchmarkHTTPHeaders = HTTPHeaderFromProto(nil, values)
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
