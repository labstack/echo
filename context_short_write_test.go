package echo

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type shortResponseWriter struct {
	header http.Header
}

func (w *shortResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *shortResponseWriter) WriteHeader(int)          {}
func (w *shortResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

func TestContextBlobShortWrite(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetResponse(&shortResponseWriter{})
	if err := c.Blob(http.StatusOK, MIMEApplicationJSON, []byte("payload")); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("Blob: got %v, want io.ErrShortWrite", err)
	}
}

func TestContextXMLBlobShortWrite(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetResponse(&shortResponseWriter{})
	if err := c.XMLBlob(http.StatusOK, []byte("<a/>")); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("XMLBlob: got %v, want io.ErrShortWrite", err)
	}
}
