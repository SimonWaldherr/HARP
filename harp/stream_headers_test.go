package harp

import "testing"

func TestStreamFormats(t *testing.T) {
	for alias, want := range map[string]string{
		"jsonl": "application/x-ndjson", "json-seq": "application/json-seq",
		"csv": "text/csv; charset=utf-8", "tsv": "text/tab-separated-values; charset=utf-8",
		"xml": "application/xml", "binary": "application/octet-stream",
		"cbor": "application/cbor", "cbor-seq": "application/cbor-seq",
		"messagepack": "application/msgpack", "protobuf": "application/protobuf",
		" APPLICATION/CBOR ": "application/cbor",
	} {
		t.Run(alias, func(t *testing.T) {
			typ, ok := ParseStreamType(alias)
			if !ok || StreamContentType(typ) != want {
				t.Fatalf("%q resolved to %q", alias, StreamContentType(typ))
			}
		})
	}
	if typ, ok := ParseStreamType("typo"); ok || typ != StreamTypeChunked {
		t.Fatal("unknown stream accepted")
	}
}
