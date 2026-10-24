package harpserver

import (
	"bytes"
	"net/http"
	"sync"
)

const maxPooledResponseCapacity = 64 << 10
const maxPooledResponseHeaders = 64

var responseRecorders = sync.Pool{New: func() any { return newResponseRecorder() }}

func acquireResponseRecorder() *ResponseRecorder {
	return responseRecorders.Get().(*ResponseRecorder)
}

func releaseResponseRecorder(recorder *ResponseRecorder) {
	resetResponseRecorder(recorder)
	responseRecorders.Put(recorder)
}

func resetResponseRecorder(recorder *ResponseRecorder) {
	if len(recorder.HeaderMap) > maxPooledResponseHeaders {
		recorder.HeaderMap = make(http.Header)
	} else {
		clear(recorder.HeaderMap)
	}
	if recorder.Body.Cap() > maxPooledResponseCapacity {
		recorder.Body = new(bytes.Buffer)
	} else {
		recorder.Body.Reset()
	}
	recorder.code = http.StatusOK
}
