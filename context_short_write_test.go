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

// shortWriteFlushProbeWriter records how a flush reaches the underlying writer.
type shortWriteFlushProbeWriter struct {
	header      http.Header
	flushes     int
	flushErrors int
}

func (w *shortWriteFlushProbeWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *shortWriteFlushProbeWriter) WriteHeader(int) {}

func (w *shortWriteFlushProbeWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (w *shortWriteFlushProbeWriter) Flush() { w.flushes++ }

func (w *shortWriteFlushProbeWriter) FlushError() error {
	w.flushErrors++
	return nil
}

// flushAssertingJSONSerializer flushes through the response the way serializers
// do. The shortWriteWriter wrapper must keep c.Response() usable as an
// http.Flusher and must forward the flush to a wrapped FlushError writer.
type flushAssertingJSONSerializer struct {
	flushed bool
}

func (s *flushAssertingJSONSerializer) Serialize(c *Context, i any, indent string) error {
	f, ok := c.Response().(http.Flusher)
	if !ok {
		return errors.New("response does not implement http.Flusher")
	}
	f.Flush()
	s.flushed = true
	return (DefaultJSONSerializer{}).Serialize(c, i, indent)
}

func (s *flushAssertingJSONSerializer) Deserialize(c *Context, i any) error {
	return (DefaultJSONSerializer{}).Deserialize(c, i)
}

func TestContextJSONForwardsFlushThroughShortWriteWriter(t *testing.T) {
	e := New()
	s := &flushAssertingJSONSerializer{}
	e.JSONSerializer = s
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	w := &shortWriteFlushProbeWriter{}
	c.SetResponse(w)
	if err := c.JSON(http.StatusOK, map[string]int{"a": 1}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if !s.flushed {
		t.Error("serializer did not observe an http.Flusher")
	}
	if w.flushes == 0 && w.flushErrors == 0 {
		t.Error("flush was not forwarded to the underlying writer")
	}
}

// wrappingJSONSerializer wraps c.Response() with SetResponse and re-enters
// c.JSON once. A guard based on the concrete writer type misses this case: the
// wrapper hides *shortWriteWriter, so the nested JSON write reuses c.sww around
// itself and the writer chain loops. The swwInUse flag covers it.
type wrappingJSONSerializer struct {
	reentered bool
}

func (s *wrappingJSONSerializer) Serialize(c *Context, i any, indent string) error {
	if !s.reentered {
		s.reentered = true
		orig := c.Response()
		c.SetResponse(struct{ http.ResponseWriter }{ResponseWriter: orig})
		defer c.SetResponse(orig)
		return c.JSON(http.StatusOK, map[string]int{"inner": 2})
	}
	return (DefaultJSONSerializer{}).Serialize(c, i, indent)
}

func (s *wrappingJSONSerializer) Deserialize(c *Context, i any) error {
	return (DefaultJSONSerializer{}).Deserialize(c, i)
}

func TestContextJSONNestedSerializerWithSetResponseDoesNotCycle(t *testing.T) {
	e := New()
	e.JSONSerializer = &wrappingJSONSerializer{}
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	if err := c.JSON(http.StatusOK, map[string]int{"outer": 1}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	// The wrapping serializer replaces the outer payload with the inner one. What
	// matters here is that the nested JSON completes without looping the writer
	// chain (which a concrete-type guard on c.sww would cause).
	if got, want := rec.Body.String(), `{"inner":2}`+"\n"; got != want {
		t.Errorf("body: got %q, want %q", got, want)
	}
}
