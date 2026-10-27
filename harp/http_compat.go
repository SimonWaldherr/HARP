package harp

import (
	"net/http"
	"unicode/utf8"
)

// HeaderValuesFromHTTP preserves all values from an http.Header for the
// protocol's binary-safe, repeated-header representation.
func HeaderValuesFromHTTP(h http.Header) []*HTTPHeader {
	if len(h) == 0 {
		return []*HTTPHeader{}
	}
	// Batch the message and value storage to avoid two allocations per header.
	// Each value slice has its own capacity so appending cannot overwrite a
	// neighbouring header. All values remain independent of the input slices.
	valueCount := 0
	for _, values := range h {
		valueCount += len(values)
	}
	storage := make([]HTTPHeader, len(h))
	valueStorage := make([]string, valueCount)
	out := make([]*HTTPHeader, len(h))
	i := 0
	for name, values := range h {
		header := &storage[i]
		header.Name = name
		if n := len(values); n > 0 {
			copy(valueStorage, values)
			header.Values = valueStorage[:n:n]
			valueStorage = valueStorage[n:]
		}
		out[i] = header
		i++
	}
	return out
}

// HeaderMapFromHTTP returns the legacy single-value header map used by older
// HARP clients. New code should also populate HeaderValuesFromHTTP.
func HeaderMapFromHTTP(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for name, values := range h {
		if len(values) > 0 {
			out[name] = values[0]
		}
	}
	return out
}

// HTTPHeaderFromProto reconstructs a full http.Header from the new repeated
// representation, falling back to the legacy map when needed.
// The returned map and value slices are independent of both wire formats.
func HTTPHeaderFromProto(legacy map[string]string, values []*HTTPHeader) http.Header {
	// Repeated wire entries may all name the same header. Avoid allocating a
	// large map for duplicates; maps can grow normally for distinct headers.
	const maxInitialHeaders = 64
	if len(values) > 0 {
		headerCount, valueCount := 0, 0
		for _, header := range values {
			if header != nil && header.Name != "" {
				headerCount++
				valueCount += len(header.Values)
			}
		}
		out := make(http.Header, min(headerCount, maxInitialHeaders))
		storage := make([]string, valueCount)
		for _, header := range values {
			if header == nil || header.Name == "" {
				continue
			}
			if len(header.Values) == 0 {
				out[header.Name] = nil
				continue
			}
			name := http.CanonicalHeaderKey(header.Name)
			if previous := out[name]; len(previous) > 0 {
				out[name] = append(previous, header.Values...)
				continue
			}
			n := copy(storage, header.Values)
			out[name] = storage[:n:n]
			storage = storage[n:]
		}
		return out
	}
	// Each result owns its values; capped slices also isolate later appends.
	out := make(http.Header, min(len(legacy), maxInitialHeaders))
	storage := make([]string, len(legacy))
	i := 0
	for name, value := range legacy {
		storage[i] = value
		out[http.CanonicalHeaderKey(name)] = storage[i : i+1 : i+1]
		i++
	}
	return out
}

// BodyBytesFromProto returns the binary-safe body field, falling back to the
// legacy string body for older senders.
func BodyBytesFromProto(legacy string, bodyBytes []byte) []byte {
	if bodyBytes != nil {
		return bodyBytes
	}
	return []byte(legacy)
}

// BodyStringForLegacy mirrors bytes into the old string field for compatibility
// with older HARP peers when the payload is valid UTF-8. Binary payloads must
// use BodyBytes: protobuf rejects invalid UTF-8 in string fields.
func BodyStringForLegacy(body []byte) string {
	if !utf8.Valid(body) {
		return ""
	}
	return string(body)
}
