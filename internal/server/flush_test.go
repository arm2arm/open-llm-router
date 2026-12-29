package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type failingFlusher struct{ *httptest.ResponseRecorder }

func (f failingFlusher) FlushError() error { return io.ErrClosedPipe }

func TestRecorderPropagatesFlushError(t *testing.T) {
	w := &recorder{ResponseWriter: failingFlusher{httptest.NewRecorder()}}
	if err := http.NewResponseController(w).Flush(); err != io.ErrClosedPipe {
		t.Fatalf("flush returned %v", err)
	}
}
