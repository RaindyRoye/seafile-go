package protocol

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// httptestRequest sends a bodyless request with WOPI-specific headers.
func httptestRequest(t *testing.T, h *harness, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

func httptestPUT(h *harness, path string, body []byte, lock string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	if lock != "" {
		req.Header.Set("X-WOPI-Lock", lock)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

var _ = io.EOF
