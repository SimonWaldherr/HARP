package harpserver

import (
	"net/http"
	"strings"

	"golang.org/x/net/http/httpguts"
)

func validTrailers(header http.Header) http.Header {
	result := make(http.Header)
	for name, values := range header {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) {
			continue
		}
		for _, value := range values {
			if httpguts.ValidHeaderFieldValue(value) {
				result.Add(name, value)
			}
		}
	}
	return result
}

// bufferedResponseHeaders may borrow the recorder's headers until the response
// has been encoded. Only trailer-bearing responses need a separate map.
func bufferedResponseHeaders(header http.Header) (http.Header, http.Header) {
	for name := range header {
		if strings.EqualFold(name, "Trailer") || strings.HasPrefix(name, http.TrailerPrefix) {
			return responseHeadersAndTrailers(header)
		}
	}
	return header, nil
}

// responseHeadersAndTrailers separates declared and late-bound trailer fields
// from ordinary headers, matching net/http's ResponseWriter conventions.
func responseHeadersAndTrailers(header http.Header) (http.Header, http.Header) {
	headers := header.Clone()
	trailers := make(http.Header)
	add := func(name string, values []string) {
		name = http.CanonicalHeaderKey(strings.TrimSpace(name))
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) {
			return
		}
		for _, value := range values {
			if httpguts.ValidHeaderFieldValue(value) {
				trailers.Add(name, value)
			}
		}
	}
	for _, declaration := range header.Values("Trailer") {
		for _, name := range strings.Split(declaration, ",") {
			name = http.CanonicalHeaderKey(strings.TrimSpace(name))
			if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidTrailerHeader(name) {
				continue
			}
			add(name, header.Values(name))
			headers.Del(name)
		}
	}
	for name, values := range header {
		if strings.HasPrefix(name, http.TrailerPrefix) {
			add(strings.TrimPrefix(name, http.TrailerPrefix), values)
			delete(headers, name)
		}
	}
	return headers, trailers
}
