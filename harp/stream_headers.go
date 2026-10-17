package harp

import "strings"

const (
	// StreamHeader marks a response as part of a streamed/chunked sequence.
	StreamHeader = "X-Harp-Stream"
	// StreamEndHeader marks the final chunk of a streamed/chunked response.
	StreamEndHeader = "X-Harp-Stream-End"
	// StreamTypeHeader identifies the kind of streamed response.
	StreamTypeHeader = "X-Harp-Stream-Type"
)

const (
	// StreamTypeChunked is the default raw chunked transfer mode.
	StreamTypeChunked = "chunked"
	// StreamTypeSSE applies Server-Sent Events response defaults.
	StreamTypeSSE = "sse"
	// StreamTypeNDJSON applies newline-delimited JSON response defaults.
	StreamTypeNDJSON = "ndjson"
	// StreamTypeText applies plain text streaming response defaults.
	StreamTypeText        = "text"
	StreamTypeJSONSeq     = "json-seq"
	StreamTypeCSV         = "csv"
	StreamTypeTSV         = "tsv"
	StreamTypeXML         = "xml"
	StreamTypeBinary      = "binary"
	StreamTypeCBOR        = "cbor"
	StreamTypeCBORSeq     = "cbor-seq"
	StreamTypeMessagePack = "msgpack"
	StreamTypeProtobuf    = "protobuf"
)

// ParseStreamType resolves a stream preset or MIME type. Presets only supply
// response metadata; HARP never decodes, converts, or frames the payload.
func ParseStreamType(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", StreamTypeChunked:
		return StreamTypeChunked, true
	case StreamTypeSSE, "text/event-stream":
		return StreamTypeSSE, true
	case StreamTypeNDJSON, "jsonl", "application/x-ndjson":
		return StreamTypeNDJSON, true
	case StreamTypeText, "text/plain":
		return StreamTypeText, true
	case StreamTypeJSONSeq, "application/json-seq":
		return StreamTypeJSONSeq, true
	case StreamTypeCSV, "text/csv":
		return StreamTypeCSV, true
	case StreamTypeTSV, "text/tab-separated-values":
		return StreamTypeTSV, true
	case StreamTypeXML, "application/xml", "text/xml":
		return StreamTypeXML, true
	case StreamTypeBinary, "application/octet-stream":
		return StreamTypeBinary, true
	case StreamTypeCBOR, "application/cbor":
		return StreamTypeCBOR, true
	case StreamTypeCBORSeq, "application/cbor-seq":
		return StreamTypeCBORSeq, true
	case StreamTypeMessagePack, "messagepack", "application/msgpack", "application/x-msgpack":
		return StreamTypeMessagePack, true
	case StreamTypeProtobuf, "application/protobuf", "application/x-protobuf":
		return StreamTypeProtobuf, true
	default:
		return StreamTypeChunked, false
	}
}

// NormalizeStreamType keeps the historical chunked fallback for unknown types.
func NormalizeStreamType(value string) string {
	typ, _ := ParseStreamType(value)
	return typ
}

// StreamContentType returns the default MIME type, or empty for raw chunking.
func StreamContentType(value string) string {
	switch NormalizeStreamType(value) {
	case StreamTypeSSE:
		return "text/event-stream"
	case StreamTypeNDJSON:
		return "application/x-ndjson"
	case StreamTypeText:
		return "text/plain; charset=utf-8"
	case StreamTypeJSONSeq:
		return "application/json-seq"
	case StreamTypeCSV:
		return "text/csv; charset=utf-8"
	case StreamTypeTSV:
		return "text/tab-separated-values; charset=utf-8"
	case StreamTypeXML:
		return "application/xml"
	case StreamTypeBinary:
		return "application/octet-stream"
	case StreamTypeCBOR:
		return "application/cbor"
	case StreamTypeCBORSeq:
		return "application/cbor-seq"
	case StreamTypeMessagePack:
		return "application/msgpack"
	case StreamTypeProtobuf:
		return "application/protobuf"
	default:
		return ""
	}
}
