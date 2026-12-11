package echo

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// shortResponseWriter truncates every non-empty write by one byte and reports
// success, which is what a ResponseWriter may do when the peer goes away.
type shortResponseWriter struct {
	header http.Header
}

func (w *shortResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *shortResponseWriter) WriteHeader(int) {}

func (w *shortResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

// firstShortResponseWriter truncates only the first non-empty write. A writer
// that ignores the byte count of that first write loses data silently, because
// every later write succeeds and the handler still returns nil.
type firstShortResponseWriter struct {
	shortResponseWriter
	truncated bool
}

func (w *firstShortResponseWriter) Write(p []byte) (int, error) {
	if !w.truncated && len(p) > 0 {
		w.truncated = true
		return len(p) - 1, nil
	}
	return len(p), nil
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

func TestContextXMLBlobReportsShortWriteOfXMLHeader(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetResponse(&firstShortResponseWriter{})
	if err := c.XMLBlob(http.StatusOK, []byte("<a/>")); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("XMLBlob: got %v, want io.ErrShortWrite for the xml.Header write", err)
	}
}

func TestContextJSONPBlobReportsShortWriteOfCallback(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetResponse(&firstShortResponseWriter{})
	if err := c.JSONPBlob(http.StatusOK, "cb", []byte(`{"a":1}`)); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("JSONPBlob: got %v, want io.ErrShortWrite for the callback write", err)
	}
}

func TestContextJSONPShortWrite(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetResponse(&shortResponseWriter{})
	if err := c.JSONP(http.StatusOK, "cb", map[string]int{"a": 1}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("JSONP: got %v, want io.ErrShortWrite", err)
	}
}

// payloadShortResponseWriter truncates only the JSON payload write, so the
// callback and the jsonpOpen prefix succeed and the encoder reaches the payload.
// encoding/json discards the byte count of that write, so a writer that returns
// a nil error there used to truncate the body with no error at all.
type payloadShortResponseWriter struct {
	shortResponseWriter
	body []byte
}

func (w *payloadShortResponseWriter) Write(p []byte) (int, error) {
	if len(p) > 3 && p[0] == '{' {
		n := len(p) - 3
		w.body = append(w.body, p[:n]...)
		return n, nil
	}
	w.body = append(w.body, p...)
	return len(p), nil
}

func TestContextJSONPReportsShortWriteOfJSONPayload(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	w := &payloadShortResponseWriter{}
	c.SetResponse(w)
	if err := c.JSONP(http.StatusOK, "cb", map[string]int{"a": 1}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("JSONP: got %v, want io.ErrShortWrite for the JSON payload write", err)
	}
	// The truncated body is what reached the client, which is why the error matters.
	if got, want := string(w.body), `cb({"a":`; got != want {
		t.Errorf("JSONP body: got %q, want %q", got, want)
	}
}

func TestContextJSONReportsShortWriteOfPayload(t *testing.T) {
	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	w := &payloadShortResponseWriter{}
	c.SetResponse(w)
	if err := c.JSON(http.StatusOK, map[string]int{"a": 1}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("JSON: got %v, want io.ErrShortWrite for the JSON payload write", err)
	}
	if got, want := string(w.body), `{"a":`; got != want {
		t.Errorf("JSON body: got %q, want %q", got, want)
	}
}

func TestContextJSONLeavesResponseWriterUnwrapped(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	orig := c.Response()
	if err := c.JSON(http.StatusOK, map[string]int{"a": 1}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if c.Response() != orig {
		t.Errorf("JSON left the response wrapped in %T", c.Response())
	}
	if got, want := rec.Body.String(), `{"a":1}`+"\n"; got != want {
		t.Errorf("body: got %q, want %q", got, want)
	}
}
