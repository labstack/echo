// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"bytes"
	stdContext "context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
)

type Template struct {
	templates *template.Template
}

var testUser = user{ID: 1, Name: "Jon Snow"}

func BenchmarkAllocJSONP(b *testing.B) {
	e := New()
	e.Logger = slog.New(slog.DiscardHandler)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		c.JSONP(http.StatusOK, "callback", testUser)
	}
}

func BenchmarkAllocJSON(b *testing.B) {
	e := New()
	e.Logger = slog.New(slog.DiscardHandler)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		c.JSON(http.StatusOK, testUser)
	}
}

func BenchmarkAllocXML(b *testing.B) {
	e := New()
	e.Logger = slog.New(slog.DiscardHandler)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	b.ResetTimer()
	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		c.XML(http.StatusOK, testUser)
	}
}

func BenchmarkRealIPForHeaderXForwardFor(b *testing.B) {
	c := Context{request: &http.Request{
		Header: http.Header{HeaderXForwardedFor: []string{"127.0.0.1, 127.0.1.1, "}},
	}}
	for i := 0; i < b.N; i++ {
		c.RealIP()
	}
}

func (t *Template) Render(c *Context, w io.Writer, name string, data any) error {
	return t.templates.ExecuteTemplate(w, name, data)
}

func TestContextEcho(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()

	c := e.NewContext(req, rec)

	assert.Equal(t, e, c.Echo())
}

func TestContextRequest(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()

	c := e.NewContext(req, rec)

	assert.NotNil(t, c.Request())
	assert.Equal(t, req, c.Request())
}

func TestContextResponse(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()

	c := e.NewContext(req, rec)

	assert.NotNil(t, c.Response())
}

func TestContextRenderTemplate(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()

	c := e.NewContext(req, rec)

	tmpl := &Template{
		templates: template.Must(template.New("hello").Parse("Hello, {{.}}!")),
	}
	c.Echo().Renderer = tmpl
	err := c.Render(http.StatusOK, "hello", "Jon Snow")
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "Hello, Jon Snow!", rec.Body.String())
	}
}

func TestContextRenderTemplateError(t *testing.T) {
	// we test that when template rendering fails, no response is sent to the client yet, so the global error handler can decide what to do
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	tmpl := &Template{
		templates: template.Must(template.New("hello").Parse("Hello, {{.}}!")),
	}
	c.Echo().Renderer = tmpl
	err := c.Render(http.StatusOK, "not_existing", "Jon Snow")

	assert.EqualError(t, err, `template: no template "not_existing" associated with template "hello"`)
	assert.Equal(t, http.StatusOK, rec.Code) // status code must not be sent to the client
	assert.Empty(t, rec.Body.String())       // body must not be sent to the client
}

func TestContextRenderErrorsOnNoRenderer(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	rec := httptest.NewRecorder()

	c := e.NewContext(req, rec)

	c.Echo().Renderer = nil
	assert.Error(t, c.Render(http.StatusOK, "hello", "Jon Snow"))
}

func TestContextStream(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	r, w := io.Pipe()
	go func() {
		defer w.Close()
		for i := range 3 {
			fmt.Fprintf(w, "data: index %v\n\n", i)
			time.Sleep(5 * time.Millisecond)
		}
	}()

	err := c.Stream(http.StatusOK, "text/event-stream", r)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "text/event-stream", rec.Header().Get(HeaderContentType))
		assert.Equal(t, "data: index 0\n\ndata: index 1\n\ndata: index 2\n\n", rec.Body.String())
	}
}

func TestContextStreamSourceError(t *testing.T) {
	streamErr := NewHTTPError(http.StatusServiceUnavailable, "stream unavailable")
	tests := []struct {
		name        string
		reader      io.Reader
		status      int
		contentType string
		body        string
	}{
		{
			name:        "before any bytes",
			reader:      iotest.ErrReader(streamErr),
			status:      http.StatusServiceUnavailable,
			contentType: MIMEApplicationJSON,
			body:        "{\"message\":\"stream unavailable\"}\n",
		},
		{
			name:        "after the first chunk",
			reader:      io.MultiReader(strings.NewReader("chunk"), iotest.ErrReader(streamErr)),
			status:      http.StatusCreated,
			contentType: MIMEOctetStream,
			body:        "chunk",
		},
		{
			name:        "empty stream",
			reader:      strings.NewReader(""),
			status:      http.StatusCreated,
			contentType: MIMEOctetStream,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := New()
			e.GET("/", func(c *Context) error {
				return c.Stream(http.StatusCreated, MIMEOctetStream, tt.reader)
			})
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

			assert.Equal(t, tt.status, rec.Code)
			assert.Equal(t, tt.contentType, rec.Result().Header.Get(HeaderContentType))
			assert.Equal(t, tt.body, rec.Body.String())
		})
	}
}

func TestContextHTML(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := NewContext(req, rec)

	err := c.HTML(http.StatusOK, "Hi, Jon Snow")
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMETextHTMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, "Hi, Jon Snow", rec.Body.String())
	}
}

func TestContextHTMLBlob(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := NewContext(req, rec)

	err := c.HTMLBlob(http.StatusOK, []byte("Hi, Jon Snow"))
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMETextHTMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, "Hi, Jon Snow", rec.Body.String())
	}
}

func TestContextJSON(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	c := e.NewContext(req, rec)

	err := c.JSON(http.StatusOK, user{ID: 1, Name: "Jon Snow"})
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
		assert.Equal(t, userJSON+"\n", rec.Body.String())
	}
}

func TestContextJSONErrorsOut(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	c := e.NewContext(req, rec)

	err := c.JSON(http.StatusOK, make(chan bool))
	assert.EqualError(t, err, "json: unsupported type: chan bool")

	assert.Equal(t, http.StatusOK, rec.Code) // status code must not be sent to the client
	assert.Empty(t, rec.Body.String())       // body must not be sent to the client
}

func TestContextJSONWithNotEchoResponse(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	c := e.NewContext(req, rec)

	c.SetResponse(rec)

	err := c.JSON(http.StatusCreated, map[string]float64{"foo": math.NaN()})
	assert.EqualError(t, err, "json: unsupported value: NaN")

	assert.Equal(t, http.StatusOK, rec.Code) // status code must not be sent to the client
	assert.Empty(t, rec.Body.String())       // body must not be sent to the client
}

func TestContextJSONP_callbackValidation(t *testing.T) {
	var testCases = []struct {
		name          string
		givenCallback string
		expectValid   bool
	}{
		{name: "simple identifier", givenCallback: "callback", expectValid: true},
		{name: "jQuery style", givenCallback: "jQuery331_1700000000000", expectValid: true},
		{name: "dollar", givenCallback: "$", expectValid: true},
		{name: "underscore prefix", givenCallback: "_cb", expectValid: true},
		{name: "dotted path", givenCallback: "ns.handlers.cb", expectValid: true},
		{name: "empty", givenCallback: "", expectValid: true},
		{name: "function call injection", givenCallback: "alert(1)//", expectValid: false},
		{name: "statement injection", givenCallback: "cb;alert(1)", expectValid: false},
		{name: "html", givenCallback: "<script>", expectValid: false},
		{name: "space", givenCallback: "a b", expectValid: false},
		{name: "dash", givenCallback: "a-b", expectValid: false},
		{name: "leading digit", givenCallback: "1abc", expectValid: false},
		{name: "digit after dot", givenCallback: "a.1b", expectValid: false},
		{name: "leading dot", givenCallback: ".cb", expectValid: false},
		{name: "trailing dot", givenCallback: "cb.", expectValid: false},
		{name: "double dot", givenCallback: "a..b", expectValid: false},
		{name: "brackets", givenCallback: "a[0]", expectValid: false},
		{name: "newline", givenCallback: "cb\nalert(1)", expectValid: false},
		{name: "non-ASCII", givenCallback: "caf\u00e9", expectValid: false},
	}

	for _, tc := range testCases {
		for _, method := range []string{"JSONP", "JSONPBlob"} {
			t.Run(method+" "+tc.name, func(t *testing.T) {
				e := New()
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				c := e.NewContext(req, rec)

				var err error
				if method == "JSONP" {
					err = c.JSONP(http.StatusOK, tc.givenCallback, user{ID: 1, Name: "Jon Snow"})
				} else {
					err = c.JSONPBlob(http.StatusOK, tc.givenCallback, []byte(userJSON))
				}

				if tc.expectValid {
					assert.NoError(t, err)
					assert.Equal(t, http.StatusOK, rec.Code)
					assert.Equal(t, "nosniff", rec.Header().Get(HeaderXContentTypeOptions))
					assert.True(t, strings.HasPrefix(rec.Body.String(), tc.givenCallback+"("))
					return
				}
				assert.ErrorIs(t, err, ErrInvalidJSONPCallback)
				assert.Equal(t, http.StatusBadRequest, StatusCode(err))
				assert.Equal(t, 0, rec.Body.Len())
				assert.Equal(t, "", rec.Header().Get(HeaderContentType))
			})
		}
	}
}

func TestContextJSONPretty(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	err := c.JSONPretty(http.StatusOK, user{ID: 1, Name: "Jon Snow"}, "  ")
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
		assert.Equal(t, userJSONPretty+"\n", rec.Body.String())
	}
}

func TestContextJSONWithEmptyIntent(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	u := user{ID: 1, Name: "Jon Snow"}
	emptyIndent := ""
	buf := new(bytes.Buffer)

	enc := json.NewEncoder(buf)
	enc.SetIndent(emptyIndent, emptyIndent)
	_ = enc.Encode(u)
	err := c.JSONPretty(http.StatusOK, user{ID: 1, Name: "Jon Snow"}, emptyIndent)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
		assert.Equal(t, buf.String(), rec.Body.String())
	}
}

func TestContextJSONP(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	callback := "callback"
	err := c.JSONP(http.StatusOK, callback, user{ID: 1, Name: "Jon Snow"})
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJavaScriptCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, callback+"("+userJSON+"\n);", rec.Body.String())
	}
}

func TestContextJSONBlob(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	data, err := json.Marshal(user{ID: 1, Name: "Jon Snow"})
	assert.NoError(t, err)
	err = c.JSONBlob(http.StatusOK, data)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
		assert.Equal(t, userJSON, rec.Body.String())
	}
}

func TestContextJSONPBlob(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	callback := "callback"
	data, err := json.Marshal(user{ID: 1, Name: "Jon Snow"})
	assert.NoError(t, err)
	err = c.JSONPBlob(http.StatusOK, callback, data)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationJavaScriptCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, callback+"("+userJSON+");", rec.Body.String())
	}
}

func TestContextXML(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	err := c.XML(http.StatusOK, user{ID: 1, Name: "Jon Snow"})
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, xml.Header+userXML, rec.Body.String())
	}
}

func TestContextXMLPretty(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	err := c.XMLPretty(http.StatusOK, user{ID: 1, Name: "Jon Snow"}, "  ")
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, xml.Header+userXMLPretty, rec.Body.String())
	}
}

func TestContextXMLBlob(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	data, err := xml.Marshal(user{ID: 1, Name: "Jon Snow"})
	assert.NoError(t, err)
	err = c.XMLBlob(http.StatusOK, data)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, xml.Header+userXML, rec.Body.String())
	}
}

func TestContextXMLErrorsOut(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	err := c.XML(http.StatusAccepted, map[string]string{"title": "example"})
	assert.Error(t, err)
	assert.Equal(t, http.StatusOK, rec.Code) // status code must not be sent to the client
	assert.Empty(t, rec.Body.String())
	assert.Empty(t, rec.Header().Get(HeaderContentType))
}

type xmlDirectWrite struct {
	c *Context
}

func (x xmlDirectWrite) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	if _, err := x.c.Response().Write([]byte("<!--before-->")); err != nil {
		return err
	}
	return enc.EncodeElement("ok", start)
}

func TestContextXMLDeclarationBeforeDirectWrite(t *testing.T) {
	rec := httptest.NewRecorder()
	c := New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

	err := c.XML(http.StatusAccepted, xmlDirectWrite{c: c})
	assert.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, xml.Header+"<!--before--><xmlDirectWrite>ok</xmlDirectWrite>", rec.Body.String())
}

func TestContextXMLNilWritesDeclaration(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	err := c.XML(http.StatusAccepted, nil)
	assert.NoError(t, err)
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
	assert.Equal(t, xml.Header, rec.Body.String())
}

func TestContextXMLEncodeErrorReachesErrorHandler(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.XML(http.StatusAccepted, map[string]string{"title": "example"})
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
	assert.JSONEq(t, `{"message":"Internal Server Error"}`, rec.Body.String())
}

func TestContextXMLPrettyEncodeErrorReachesErrorHandler(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.XMLPretty(http.StatusAccepted, map[string]string{"title": "example"}, "  ")
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
	assert.JSONEq(t, `{"message":"Internal Server Error"}`, rec.Body.String())
}

type xmlFlushThenFail struct{}

func (xmlFlushThenFail) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := enc.EncodeToken(xml.CharData("partial")); err != nil {
		return err
	}
	if err := enc.EncodeToken(xml.EndElement{Name: start.Name}); err != nil {
		return err
	}
	if err := enc.Flush(); err != nil {
		return err
	}
	return errors.New("after flush")
}

func TestContextXMLErrorAfterFlushKeepsWrittenResponse(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.XML(http.StatusAccepted, xmlFlushThenFail{})
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
	assert.Contains(t, rec.Body.String(), xml.Header)
	assert.Contains(t, rec.Body.String(), "<xmlFlushThenFail>partial</xmlFlushThenFail>")
	assert.NotContains(t, rec.Body.String(), "Internal Server Error")
}

// xmlHTTPFlushThenElement flushes the HTTP response before the encoder writes an element.
// That is a different boundary from enc.Flush, which already wrote the declaration.
type xmlHTTPFlushThenElement struct {
	c *Context
}

func (x xmlHTTPFlushThenElement) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	http.NewResponseController(x.c.Response()).Flush()
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := enc.EncodeToken(xml.CharData("ok")); err != nil {
		return err
	}
	if err := enc.EncodeToken(xml.EndElement{Name: start.Name}); err != nil {
		return err
	}
	return enc.Flush()
}

func TestContextXMLHTTPFlushPinsContentType(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.XML(http.StatusAccepted, xmlHTTPFlushThenElement{c: c})
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	res := rec.Result()
	defer res.Body.Close()
	assert.Equal(t, http.StatusAccepted, res.StatusCode)
	assert.Equal(t, MIMEApplicationXMLCharsetUTF8, res.Header.Get(HeaderContentType))
	body, err := io.ReadAll(res.Body)
	assert.NoError(t, err)
	assert.Contains(t, string(body), xml.Header)
	assert.Contains(t, string(body), "<xmlHTTPFlushThenElement>ok</xmlHTTPFlushThenElement>")
	assert.NotContains(t, string(body), "Internal Server Error")
}

type xmlWrappedResponse struct {
	http.ResponseWriter
}

// xmlNestedThroughWrapper replaces the active response with a wrapper and then
// calls c.XML again, the way a marshaler that decorates the response would.
type xmlNestedThroughWrapper struct {
	c *Context
}

func (x xmlNestedThroughWrapper) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	orig := x.c.Response()
	x.c.SetResponse(xmlWrappedResponse{orig})
	err := x.c.XML(http.StatusOK, user{ID: 1, Name: "Jon Snow"})
	x.c.SetResponse(orig)
	if err != nil {
		return err
	}
	return enc.EncodeElement("ok", start)
}

func TestContextXMLNestedThroughReplacedResponse(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.XML(http.StatusOK, xmlNestedThroughWrapper{c: c})
	})

	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("nested XML call through a replaced response writer did not return")
	}

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
	assert.Contains(t, rec.Body.String(), userXML)
	assert.Contains(t, rec.Body.String(), "<xmlNestedThroughWrapper>ok</xmlNestedThroughWrapper>")
	assert.NotContains(t, rec.Body.String(), "Internal Server Error")
}

func TestContextXMLWithEmptyIntent(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, rec)

	u := user{ID: 1, Name: "Jon Snow"}
	emptyIndent := ""
	buf := new(bytes.Buffer)

	enc := xml.NewEncoder(buf)
	enc.Indent(emptyIndent, emptyIndent)
	_ = enc.Encode(u)
	err := c.XMLPretty(http.StatusOK, user{ID: 1, Name: "Jon Snow"}, emptyIndent)
	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, MIMEApplicationXMLCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, xml.Header+buf.String(), rec.Body.String())
	}
}

func TestContext_JSON_CommitsCustomResponseCode(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	err := c.JSON(http.StatusCreated, user{ID: 1, Name: "Jon Snow"})

	if assert.NoError(t, err) {
		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
		assert.Equal(t, userJSON+"\n", rec.Body.String())
	}
}

func TestContextAttachment(t *testing.T) {
	var testCases = []struct {
		name         string
		whenName     string
		expectHeader string
	}{
		{
			name:         "ok",
			whenName:     "walle.png",
			expectHeader: `attachment; filename="walle.png"`,
		},
		{
			name:         "ok, escape quotes in malicious filename",
			whenName:     `malicious.sh"; \"; dummy=.txt`,
			expectHeader: `attachment; filename="malicious.sh\"; \\\"; dummy=.txt"`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, rec)

			err := c.Attachment("_fixture/images/walle.png", tc.whenName)
			if assert.NoError(t, err) {
				assert.Equal(t, tc.expectHeader, rec.Header().Get(HeaderContentDisposition))

				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, 219885, rec.Body.Len())
			}
		})
	}
}

func TestContextInline(t *testing.T) {
	var testCases = []struct {
		name         string
		whenName     string
		expectHeader string
	}{
		{
			name:         "ok",
			whenName:     "walle.png",
			expectHeader: `inline; filename="walle.png"`,
		},
		{
			name:         "ok, escape quotes in malicious filename",
			whenName:     `malicious.sh"; \"; dummy=.txt`,
			expectHeader: `inline; filename="malicious.sh\"; \\\"; dummy=.txt"`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, rec)

			err := c.Inline("_fixture/images/walle.png", tc.whenName)
			if assert.NoError(t, err) {
				assert.Equal(t, tc.expectHeader, rec.Header().Get(HeaderContentDisposition))

				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, 219885, rec.Body.Len())
			}
		})
	}
}

func TestContextNoContent(t *testing.T) {
	e := New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?pretty", nil)
	c := e.NewContext(req, rec)

	c.NoContent(http.StatusOK)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestContextCookie(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	theme := "theme=light"
	user := "user=Jon Snow"
	req.Header.Add(HeaderCookie, theme)
	req.Header.Add(HeaderCookie, user)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	// Read single
	cookie, err := c.Cookie("theme")
	if assert.NoError(t, err) {
		assert.Equal(t, "theme", cookie.Name)
		assert.Equal(t, "light", cookie.Value)
	}

	// Read multiple
	for _, cookie := range c.Cookies() {
		switch cookie.Name {
		case "theme":
			assert.Equal(t, "light", cookie.Value)
		case "user":
			assert.Equal(t, "Jon Snow", cookie.Value)
		}
	}

	// Write
	cookie = &http.Cookie{
		Name:     "SSID",
		Value:    "Ap4PGTEq",
		Domain:   "labstack.com",
		Path:     "/",
		Expires:  time.Now(),
		Secure:   true,
		HttpOnly: true,
	}
	c.SetCookie(cookie)
	assert.Contains(t, rec.Header().Get(HeaderSetCookie), "SSID")
	assert.Contains(t, rec.Header().Get(HeaderSetCookie), "Ap4PGTEq")
	assert.Contains(t, rec.Header().Get(HeaderSetCookie), "labstack.com")
	assert.Contains(t, rec.Header().Get(HeaderSetCookie), "Secure")
	assert.Contains(t, rec.Header().Get(HeaderSetCookie), "HttpOnly")
}

func TestContext_PathValues(t *testing.T) {
	var testCases = []struct {
		name   string
		given  PathValues
		expect PathValues
	}{
		{
			name: "param exists",
			given: PathValues{
				{Name: "uid", Value: "101"},
				{Name: "fid", Value: "501"},
			},
			expect: PathValues{
				{Name: "uid", Value: "101"},
				{Name: "fid", Value: "501"},
			},
		},
		{
			name:   "params is empty",
			given:  PathValues{},
			expect: PathValues{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, nil)

			c.SetPathValues(tc.given)

			assert.EqualValues(t, tc.expect, c.PathValues())
		})
	}
}

func TestContext_PathParam(t *testing.T) {
	var testCases = []struct {
		name          string
		given         PathValues
		whenParamName string
		expect        string
	}{
		{
			name: "param exists",
			given: PathValues{
				{Name: "uid", Value: "101"},
				{Name: "fid", Value: "501"},
			},
			whenParamName: "uid",
			expect:        "101",
		},
		{
			name: "multiple same param values exists - return first",
			given: PathValues{
				{Name: "uid", Value: "101"},
				{Name: "uid", Value: "202"},
				{Name: "fid", Value: "501"},
			},
			whenParamName: "uid",
			expect:        "101",
		},
		{
			name: "param does not exists",
			given: PathValues{
				{Name: "uid", Value: "101"},
			},
			whenParamName: "nope",
			expect:        "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, nil)

			c.SetPathValues(tc.given)

			assert.EqualValues(t, tc.expect, c.Param(tc.whenParamName))
		})
	}
}

func TestContext_PathParamDefault(t *testing.T) {
	var testCases = []struct {
		name             string
		given            PathValues
		whenParamName    string
		whenDefaultValue string
		expect           string
	}{
		{
			name: "param exists",
			given: PathValues{
				{Name: "uid", Value: "101"},
				{Name: "fid", Value: "501"},
			},
			whenParamName:    "uid",
			whenDefaultValue: "999",
			expect:           "101",
		},
		{
			name: "param exists and is empty",
			given: PathValues{
				{Name: "uid", Value: ""},
				{Name: "fid", Value: "501"},
			},
			whenParamName:    "uid",
			whenDefaultValue: "999",
			expect:           "", // <-- this is different from QueryParamOr behaviour
		},
		{
			name: "param does not exists",
			given: PathValues{
				{Name: "uid", Value: "101"},
			},
			whenParamName:    "nope",
			whenDefaultValue: "999",
			expect:           "999",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, nil)

			c.SetPathValues(tc.given)

			assert.EqualValues(t, tc.expect, c.ParamOr(tc.whenParamName, tc.whenDefaultValue))
		})
	}
}

func TestContextGetAndSetPathValuesMutability(t *testing.T) {
	t.Run("c.PathValues() does not return copy and modifying raw slice mutates value in context", func(t *testing.T) {
		e := New()
		e.contextPathParamAllocSize.Store(1)

		req := httptest.NewRequest(http.MethodGet, "/:foo", nil)
		c := e.NewContext(req, nil)

		params := PathValues{{Name: "foo", Value: "101"}}
		c.SetPathValues(params)

		// round-trip param values with modification
		paramVals := c.PathValues()
		assert.Equal(t, params, c.PathValues())

		// PathValues() does not return copy and modifying raw slice mutates value in context
		paramVals[0] = PathValue{Name: "xxx", Value: "yyy"}
		assert.Equal(t, PathValues{PathValue{Name: "xxx", Value: "yyy"}}, c.PathValues())
	})

	t.Run("calling SetPathValues with bigger size changes capacity in context", func(t *testing.T) {
		e := New()
		e.contextPathParamAllocSize.Store(1)

		req := httptest.NewRequest(http.MethodGet, "/:foo", nil)
		c := e.NewContext(req, nil)
		// increase path param capacity in context
		pathValues := PathValues{
			{Name: "aaa", Value: "bbb"},
			{Name: "ccc", Value: "ddd"},
		}
		c.SetPathValues(pathValues)
		assert.Equal(t, pathValues, c.PathValues())

		// shouldn't explode during Reset() afterwards!
		assert.NotPanics(t, func() {
			c.Reset(nil, nil)
		})
		assert.Equal(t, PathValues{}, c.PathValues())
		assert.Len(t, *c.pathValues, 0)
		assert.Equal(t, 2, cap(*c.pathValues))
	})

	t.Run("calling SetPathValues with smaller size slice does not change capacity in context", func(t *testing.T) {
		e := New()

		req := httptest.NewRequest(http.MethodGet, "/:foo", nil)
		c := e.NewContext(req, nil)
		c.pathValues = &PathValues{
			{Name: "aaa", Value: "bbb"},
			{Name: "ccc", Value: "ddd"},
		}

		pathValues := PathValues{
			{Name: "aaa", Value: "bbb"},
		}
		// given pathValues slice is smaller. this should not decrease c.pathValues capacity
		c.SetPathValues(pathValues)
		assert.Equal(t, pathValues, c.PathValues())

		// shouldn't explode during Reset() afterwards!
		assert.NotPanics(t, func() {
			c.Reset(nil, nil)
		})
		assert.Equal(t, PathValues{}, c.PathValues())
		assert.Len(t, *c.pathValues, 0)
		assert.Equal(t, 2, cap(*c.pathValues))
	})

}

// Issue #1655
func TestContext_SetParamNamesShouldNotModifyPathValuesCapacity(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)

	assert.Equal(t, int32(0), e.contextPathParamAllocSize.Load())
	expectedTwoParams := PathValues{
		{Name: "1", Value: "one"},
		{Name: "2", Value: "two"},
	}
	c.SetPathValues(expectedTwoParams)
	assert.Equal(t, int32(0), e.contextPathParamAllocSize.Load())
	assert.Equal(t, expectedTwoParams, c.PathValues())

	expectedThreeParams := PathValues{
		{Name: "1", Value: "one"},
		{Name: "2", Value: "two"},
		{Name: "3", Value: "three"},
	}
	c.SetPathValues(expectedThreeParams)
	assert.Equal(t, int32(0), e.contextPathParamAllocSize.Load())
	assert.Equal(t, expectedThreeParams, c.PathValues())
}

func TestContextFormValue(t *testing.T) {
	f := make(url.Values)
	f.Set("name", "Jon Snow")
	f.Set("email", "jon@labstack.com")

	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(f.Encode()))
	req.Header.Add(HeaderContentType, MIMEApplicationForm)
	c := e.NewContext(req, nil)

	// FormValue
	assert.Equal(t, "Jon Snow", c.FormValue("name"))
	assert.Equal(t, "jon@labstack.com", c.FormValue("email"))

	// FormValueOr
	assert.Equal(t, "Jon Snow", c.FormValueOr("name", "nope"))
	assert.Equal(t, "default", c.FormValueOr("missing", "default"))

	// FormValues
	values, err := c.FormValues()
	if assert.NoError(t, err) {
		assert.Equal(t, url.Values{
			"name":  []string{"Jon Snow"},
			"email": []string{"jon@labstack.com"},
		}, values)
	}

	// Multipart FormParams error
	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(f.Encode()))
	req.Header.Add(HeaderContentType, MIMEMultipartForm)
	c = e.NewContext(req, nil)
	values, err = c.FormValues()
	assert.Nil(t, values)
	assert.Error(t, err)
}

func TestContext_SetRequestQueryParams(t *testing.T) {
	for _, replaceRequest := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaceRequest=%v", replaceRequest), func(t *testing.T) {
			e := New()
			e.Use(func(next HandlerFunc) HandlerFunc {
				return func(c *Context) error {
					assert.Equal(t, "1", c.QueryParams().Get("page"))
					req := c.Request()
					if replaceRequest {
						req = req.Clone(req.Context())
					}
					req.URL.RawQuery = "page=2&tag=new&tag=updated"
					c.SetRequest(req)
					return next(c)
				}
			})
			e.GET("/", func(c *Context) error {
				assert.Equal(t, "page=2&tag=new&tag=updated", c.QueryString())
				assert.Equal(t, "2", c.QueryParam("page"))
				assert.Equal(t, "missing", c.QueryParamOr("old", "missing"))
				assert.Equal(t, url.Values{"page": {"2"}, "tag": {"new", "updated"}}, c.QueryParams())
				var query struct {
					Page int      `query:"page" json:"page"`
					Tags []string `query:"tag" json:"tags"`
				}
				if err := BindQueryParams(c, &query); err != nil {
					return err
				}
				return c.JSON(http.StatusOK, query)
			})
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?page=1&old=value", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.JSONEq(t, `{"page":2,"tags":["new","updated"]}`, rec.Body.String())
		})
	}
}

func TestContext_QueryParams(t *testing.T) {
	var testCases = []struct {
		expect   url.Values
		name     string
		givenURL string
	}{
		{
			name:     "multiple values in url",
			givenURL: "/?test=1&test=2&email=jon%40labstack.com",
			expect: url.Values{
				"test":  []string{"1", "2"},
				"email": []string{"jon@labstack.com"},
			},
		},
		{
			name:     "single value  in url",
			givenURL: "/?nope=1",
			expect: url.Values{
				"nope": []string{"1"},
			},
		},
		{
			name:     "no query params in url",
			givenURL: "/?",
			expect:   url.Values{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.givenURL, nil)
			e := New()
			c := e.NewContext(req, nil)

			assert.Equal(t, tc.expect, c.QueryParams())
		})
	}
}

func TestContext_QueryParam(t *testing.T) {
	var testCases = []struct {
		name          string
		givenURL      string
		whenParamName string
		expect        string
	}{
		{
			name:          "value exists in url",
			givenURL:      "/?test=1",
			whenParamName: "test",
			expect:        "1",
		},
		{
			name:          "multiple values exists in url",
			givenURL:      "/?test=9&test=8",
			whenParamName: "test",
			expect:        "9", // <-- first value in returned
		},
		{
			name:          "value does not exists in url",
			givenURL:      "/?nope=1",
			whenParamName: "test",
			expect:        "",
		},
		{
			name:          "value is empty in url",
			givenURL:      "/?test=",
			whenParamName: "test",
			expect:        "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.givenURL, nil)
			e := New()
			c := e.NewContext(req, nil)

			assert.Equal(t, tc.expect, c.QueryParam(tc.whenParamName))
		})
	}
}

func TestContext_QueryParamDefault(t *testing.T) {
	var testCases = []struct {
		name             string
		givenURL         string
		whenParamName    string
		whenDefaultValue string
		expect           string
	}{
		{
			name:             "value exists in url",
			givenURL:         "/?test=1",
			whenParamName:    "test",
			whenDefaultValue: "999",
			expect:           "1",
		},
		{
			name:             "value does not exists in url",
			givenURL:         "/?nope=1",
			whenParamName:    "test",
			whenDefaultValue: "999",
			expect:           "999",
		},
		{
			name:             "value is empty in url",
			givenURL:         "/?test=",
			whenParamName:    "test",
			whenDefaultValue: "999",
			expect:           "999",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.givenURL, nil)
			e := New()
			c := e.NewContext(req, nil)

			assert.Equal(t, tc.expect, c.QueryParamOr(tc.whenParamName, tc.whenDefaultValue))
		})
	}
}

func TestContextFormQueryMethod(t *testing.T) {
	newContext := func(body string) *Context {
		req := httptest.NewRequest(QUERY, "/feed?q=url&page=2", strings.NewReader(body))
		req.Header.Set(HeaderContentType, MIMEApplicationForm)
		return New().NewContext(req, httptest.NewRecorder())
	}

	t.Run("Bind", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		var target struct {
			Q     string `form:"q"`
			Limit int    `form:"limit"`
			Page  int    `query:"page"`
		}
		assert.NoError(t, c.Bind(&target))
		assert.Equal(t, "foo", target.Q)
		assert.Equal(t, 10, target.Limit)
		assert.Equal(t, 2, target.Page)
	})

	t.Run("FormValues", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		values, err := c.FormValues()
		assert.NoError(t, err)
		assert.Equal(t, url.Values{"q": {"foo", "url"}, "limit": {"10"}, "page": {"2"}}, values)
		assert.Equal(t, url.Values{"q": {"foo"}, "limit": {"10"}}, c.Request().PostForm)
		assert.Equal(t, QUERY, c.Request().Method)
	})

	t.Run("FormValues after ParseForm", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.NoError(t, c.Request().ParseForm())
		for range 2 { // the second call must not read the body again
			values, err := c.FormValues()
			assert.NoError(t, err)
			assert.Equal(t, url.Values{"q": {"foo", "url"}, "limit": {"10"}, "page": {"2"}}, values)
			assert.Equal(t, url.Values{"q": {"foo"}, "limit": {"10"}}, c.Request().PostForm)
		}
	})

	t.Run("FormValues keeps changes made after ParseForm", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.NoError(t, c.Request().ParseForm())
		c.Request().Form.Set("page", "3")
		values, err := c.FormValues()
		assert.NoError(t, err)
		assert.Equal(t, url.Values{"q": {"foo", "url"}, "limit": {"10"}, "page": {"3"}}, values)
	})

	t.Run("MultipartForm on urlencoded body after ParseForm", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.NoError(t, c.Request().ParseForm())
		_, err := c.MultipartForm()
		assert.ErrorIs(t, err, http.ErrNotMultipart)
		assert.Equal(t, "10", c.Request().Form.Get("limit"))
		assert.Equal(t, "10", c.FormValue("limit"))
	})

	t.Run("FormValue after ParseForm", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.NoError(t, c.Request().ParseForm())
		assert.Equal(t, "10", c.FormValue("limit"))
		assert.Equal(t, "foo", c.FormValue("q"))
		assert.Equal(t, []string{"foo", "url"}, c.Request().Form["q"])
	})

	t.Run("FormFieldBinder after ParseForm", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.NoError(t, c.Request().ParseForm())
		limit := 0
		assert.NoError(t, FormFieldBinder(c).MustInt("limit", &limit).BindError())
		assert.Equal(t, 10, limit)
	})

	t.Run("invalid body after ParseForm", func(t *testing.T) {
		c := newContext("q=%zz")
		assert.NoError(t, c.Request().ParseForm())
		_, err := c.FormValues()
		assert.Error(t, err)
	})

	t.Run("FormValues after ParseForm without a body", func(t *testing.T) {
		c := newContext("")
		assert.NoError(t, c.Request().ParseForm())
		c.Request().Form.Set("page", "3")
		values, err := c.FormValues()
		assert.NoError(t, err)
		assert.Equal(t, url.Values{"q": {"url"}, "page": {"3"}}, values)
	})

	t.Run("FormValue", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		assert.Equal(t, "foo", c.FormValue("q"))
		assert.Equal(t, "10", c.FormValue("limit"))
	})

	t.Run("FormFieldBinder", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		limit := 0
		assert.NoError(t, FormFieldBinder(c).MustInt("limit", &limit).BindError())
		assert.Equal(t, 10, limit)
	})

	t.Run("generic FormValue", func(t *testing.T) {
		limit, err := FormValue[int](newContext("q=foo&limit=10"), "limit")
		assert.NoError(t, err)
		assert.Equal(t, 10, limit)
	})

	t.Run("MultipartForm on urlencoded body", func(t *testing.T) {
		c := newContext("q=foo&limit=10")
		_, err := c.MultipartForm()
		assert.ErrorIs(t, err, http.ErrNotMultipart)
		assert.Equal(t, "10", c.FormValue("limit"))
	})

	t.Run("invalid body", func(t *testing.T) {
		_, err := newContext("q=%zz").FormValues()
		assert.Error(t, err)
	})

	t.Run("multipart body", func(t *testing.T) {
		buf := new(bytes.Buffer)
		mw := multipart.NewWriter(buf)
		assert.NoError(t, mw.WriteField("limit", "10"))
		fw, err := mw.CreateFormFile("file", "test.txt")
		assert.NoError(t, err)
		_, err = fw.Write([]byte("test"))
		assert.NoError(t, err)
		assert.NoError(t, mw.Close())

		c := newContext(buf.String())
		c.Request().Header.Set(HeaderContentType, mw.FormDataContentType())
		assert.Equal(t, "10", c.FormValue("limit"))
		f, err := c.FormFile("file")
		assert.NoError(t, err)
		assert.Equal(t, "test.txt", f.Filename)
		assert.NotNil(t, c.Request().MultipartForm)

		c = newContext(buf.String())
		c.Request().Header.Set(HeaderContentType, mw.FormDataContentType())
		assert.NoError(t, c.Request().ParseForm())
		values, err := c.FormValues()
		assert.NoError(t, err)
		assert.Equal(t, url.Values{"q": {"url"}, "page": {"2"}, "limit": {"10"}}, values)
	})
}

func TestContextFormFile(t *testing.T) {
	e := New()
	buf := new(bytes.Buffer)
	mr := multipart.NewWriter(buf)
	w, err := mr.CreateFormFile("file", "test")
	if assert.NoError(t, err) {
		w.Write([]byte("test"))
	}
	mr.Close()
	req := httptest.NewRequest(http.MethodPost, "/", buf)
	req.Header.Set(HeaderContentType, mr.FormDataContentType())
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	f, err := c.FormFile("file")
	if assert.NoError(t, err) {
		assert.Equal(t, "test", f.Filename)
	}
}

func TestContextMultipartForm(t *testing.T) {
	e := New()
	buf := new(bytes.Buffer)
	mw := multipart.NewWriter(buf)
	mw.WriteField("name", "Jon Snow")
	fileContent := "This is a test file"
	w, err := mw.CreateFormFile("file", "test.txt")
	if assert.NoError(t, err) {
		w.Write([]byte(fileContent))
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/", buf)
	req.Header.Set(HeaderContentType, mw.FormDataContentType())
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	f, err := c.MultipartForm()
	if assert.NoError(t, err) {
		assert.NotNil(t, f)

		files := f.File["file"]
		if assert.Len(t, files, 1) {
			file := files[0]
			assert.Equal(t, "test.txt", file.Filename)
			assert.Equal(t, int64(len(fileContent)), file.Size)
		}
	}
}

func TestContextRedirect(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	assert.Equal(t, nil, c.Redirect(http.StatusMovedPermanently, "http://labstack.github.io/echo"))
	assert.Equal(t, http.StatusMovedPermanently, rec.Code)
	assert.Equal(t, "http://labstack.github.io/echo", rec.Header().Get(HeaderLocation))
	assert.Error(t, c.Redirect(310, "http://labstack.github.io/echo"))
}

func TestContextGet(t *testing.T) {
	var testCases = []struct {
		name    string
		given   any
		whenKey string
		expect  any
	}{
		{
			name:    "ok, value exist",
			given:   "Jon Snow",
			whenKey: "key",
			expect:  "Jon Snow",
		},
		{
			name:    "ok, value does not exist",
			given:   "Jon Snow",
			whenKey: "nope",
			expect:  nil,
		},
		{
			name:    "ok, value is nil value",
			given:   []byte(nil),
			whenKey: "key",
			expect:  []byte(nil),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var c = new(Context)
			c.Set("key", tc.given)

			v := c.Get(tc.whenKey)
			assert.Equal(t, tc.expect, v)
		})
	}
}

func BenchmarkContext_Store(b *testing.B) {
	e := &Echo{}

	c := &Context{
		echo: e,
	}

	for n := 0; n < b.N; n++ {
		c.Set("name", "Jon Snow")
		if c.Get("name") != "Jon Snow" {
			b.Fail()
		}
	}
}

type validator struct{}

func (*validator) Validate(i any) error {
	return nil
}

func TestContext_Validate(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)

	assert.ErrorIs(t, c.Validate(struct{}{}), ErrValidatorNotRegistered)
	assert.ErrorIs(t, c.ValidateCtx(struct{}{}), ErrValidatorNotRegistered)

	e.Validator = &validator{}
	assert.NoError(t, c.Validate(struct{}{}))
	assert.NoError(t, c.ValidateCtx(struct{}{}))
}

type validationFunc func(any) error

func (v validationFunc) Validate(i any) error { return v(i) }

type contextValidator struct {
	validationFunc
	validateCtx func(stdContext.Context, any) error
}

func (v contextValidator) ValidateCtx(ctx stdContext.Context, i any) error {
	return v.validateCtx(ctx, i)
}

func TestContext_Validate_legacyError(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)
	payload := &struct{ Name string }{Name: "Jon Snow"}
	wantErr := errors.New("validation failed")
	e.Validator = validationFunc(func(i any) error {
		assert.Same(t, payload, i)
		return wantErr
	})
	assert.Same(t, wantErr, c.Validate(payload))
	assert.Same(t, wantErr, c.ValidateCtx(payload))
}

type validationWrapper struct {
	contextValidator
	err error
}

func (v validationWrapper) Validate(any) error { return v.err }

func TestContext_Validate_wrapper(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)
	wantErr := errors.New("wrapper validation failed")
	e.Validator = validationWrapper{
		contextValidator: contextValidator{
			validateCtx: func(stdContext.Context, any) error {
				t.Fatal("Validate must not call an embedded ValidateCtx method")
				return nil
			},
		},
		err: wantErr,
	}
	assert.Same(t, wantErr, c.Validate(struct{}{}))
}

func TestContext_ValidateCtx_withContext(t *testing.T) {
	ctx, cancel := stdContext.WithCancel(stdContext.Background())
	defer cancel()
	e := New()
	c := e.NewContext(nil, nil)
	c.SetRequest(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	payload := &struct{ Name string }{Name: "Jon Snow"}
	wantErr := errors.New("validation failed")
	calls := 0
	e.Validator = contextValidator{
		validationFunc: func(any) error {
			t.Fatal("Validate must not be called when ValidateCtx is implemented")
			return nil
		},
		validateCtx: func(got stdContext.Context, i any) error {
			calls++
			assert.Same(t, ctx, got)
			assert.Same(t, payload, i)
			return wantErr
		},
	}

	assert.Same(t, wantErr, c.ValidateCtx(payload))
	assert.Equal(t, 1, calls)

	cancel()
	assert.Same(t, wantErr, c.ValidateCtx(payload))
	assert.Equal(t, 2, calls)
}

func TestContext_ValidateCtx_requestReplacement(t *testing.T) {
	firstCtx, cancelFirst := stdContext.WithCancel(stdContext.Background())
	defer cancelFirst()
	secondCtx, cancelSecond := stdContext.WithCancel(stdContext.Background())
	defer cancelSecond()

	e := New()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil).WithContext(firstCtx), nil)
	var gotCtx stdContext.Context
	e.Validator = contextValidator{
		validationFunc: func(any) error {
			t.Fatal("Validate must not be called when ValidateCtx is implemented")
			return nil
		},
		validateCtx: func(ctx stdContext.Context, _ any) error {
			gotCtx = ctx
			return nil
		},
	}

	assert.NoError(t, c.ValidateCtx(struct{}{}))
	assert.Same(t, firstCtx, gotCtx)

	c.SetRequest(c.Request().WithContext(secondCtx))
	assert.NoError(t, c.ValidateCtx(struct{}{}))
	assert.Same(t, secondCtx, gotCtx)
}

func TestContext_ValidateCtx_withoutRequest(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)
	var gotCtx stdContext.Context
	e.Validator = contextValidator{
		validateCtx: func(ctx stdContext.Context, i any) error {
			gotCtx = ctx
			return nil
		},
	}

	assert.NoError(t, c.ValidateCtx(struct{}{}))
	if assert.NotNil(t, gotCtx) {
		assert.NoError(t, gotCtx.Err())
		assert.Nil(t, gotCtx.Done())
	}
}

func TestContext_QueryString(t *testing.T) {
	e := New()

	queryString := "query=string&var=val"

	req := httptest.NewRequest(http.MethodGet, "/?"+queryString, nil)
	c := e.NewContext(req, nil)

	assert.Equal(t, queryString, c.QueryString())
}

func TestContext_Request(t *testing.T) {
	var c = new(Context)

	assert.Nil(t, c.Request())

	req := httptest.NewRequest(http.MethodGet, "/path", nil)
	c.SetRequest(req)

	assert.Equal(t, req, c.Request())
}

func TestContext_Scheme(t *testing.T) {
	var testCases = []struct {
		name            string
		givenIsTLS      bool
		givenRemoteAddr string // defaults to a trusted reverse proxy in a private network
		givenHeaders    http.Header
		expect          string
	}{
		{
			name:         "defaults to http without TLS or headers",
			givenIsTLS:   false,
			givenHeaders: nil,
			expect:       "http",
		},
		{
			name:         "returns https when TLS is enabled",
			givenIsTLS:   true,
			givenHeaders: nil,
			expect:       "https",
		},
		{
			name:       "TLS takes precedence over forwarded proto",
			givenIsTLS: true,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"http"},
			},
			expect: "https",
		},
		{
			name:       "uses X-Forwarded-Proto http",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"http"},
			},
			expect: "http",
		},
		{
			name:       "uses X-Forwarded-Proto https",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"https"},
			},
			expect: "https",
		},
		{
			name:       "X-Forwarded-Proto is case insensitive",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"HTTPS"},
			},
			expect: "https", // lowercase, so `Scheme() == "https"` checks (HTTPSRedirect, Secure) work
		},
		{
			name:       "uses X-Forwarded-Proto ws",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"ws"},
			},
			expect: "ws",
		},
		{
			name:       "uses X-Forwarded-Proto wss",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"wss"},
			},
			expect: "wss",
		},
		{
			name:       "invalid X-Forwarded-Proto falls back to http, not to other headers",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto:    []string{"ftp"},
				HeaderXForwardedProtocol: []string{"https"},
			},
			expect: "http",
		},
		{
			name: "uses last value of comma separated X-Forwarded-Proto (added by the nearest proxy)",
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"https, http"},
			},
			expect: "http",
		},
		{
			name: "uses last X-Forwarded-Proto header line (added by the nearest proxy)",
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"https", "http"},
			},
			expect: "http",
		},
		{
			name: "X-Forwarded-Ssl can not override X-Forwarded-Proto list",
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{"http, http"},
				HeaderXForwardedSsl:   []string{"on"},
			},
			expect: "http",
		},
		{
			name:       "uses X-Forwarded-Protocol",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProtocol: []string{"https"},
			},
			expect: "https",
		},
		{
			name:       "X-Forwarded-Proto takes precedence over X-Forwarded-Protocol",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto:    []string{"http"},
				HeaderXForwardedProtocol: []string{"https"},
			},
			expect: "http",
		},
		{
			name:       "uses X-Forwarded-Ssl on",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedSsl: []string{"on"},
			},
			expect: "https",
		},
		{
			name:       "X-Forwarded-Ssl on is case sensitive",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedSsl: []string{"ON"},
			},
			expect: "http",
		},
		{
			name:       "X-Forwarded-Protocol takes precedence over X-Forwarded-Ssl",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProtocol: []string{"http"},
				HeaderXForwardedSsl:      []string{"on"},
			},
			expect: "http",
		},
		{
			name:       "uses X-Url-Scheme",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXUrlScheme: []string{"https"},
			},
			expect: "https",
		},
		{
			name:       "X-Forwarded-Ssl takes precedence over X-Url-Scheme",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedSsl: []string{"on"},
				HeaderXUrlScheme:    []string{"http"},
			},
			expect: "https",
		},
		{
			name:       "ignores invalid forwarded headers and falls back to http",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto:    []string{"ftp"},
				HeaderXForwardedProtocol: []string{"smtp"},
				HeaderXForwardedSsl:      []string{"off"},
				HeaderXUrlScheme:         []string{"file"},
			},
			expect: "http",
		},
		{
			name:       "ignores empty forwarded proto and uses X-Url-Scheme",
			givenIsTLS: false,
			givenHeaders: http.Header{
				HeaderXForwardedProto: []string{""},
				HeaderXUrlScheme:      []string{"https"},
			},
			expect: "https",
		},
		{
			name:            "ignores X-Forwarded-Proto from untrusted client",
			givenRemoteAddr: "203.0.113.10:1234",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"https"}},
			expect:          "http",
		},
		{
			name:            "ignores X-Forwarded-Protocol from untrusted client",
			givenRemoteAddr: "203.0.113.10:1234",
			givenHeaders:    http.Header{HeaderXForwardedProtocol: []string{"https"}},
			expect:          "http",
		},
		{
			name:            "ignores X-Forwarded-Ssl from untrusted client",
			givenRemoteAddr: "203.0.113.10:1234",
			givenHeaders:    http.Header{HeaderXForwardedSsl: []string{"on"}},
			expect:          "http",
		},
		{
			name:            "ignores X-Url-Scheme from untrusted client",
			givenRemoteAddr: "203.0.113.10:1234",
			givenHeaders:    http.Header{HeaderXUrlScheme: []string{"https"}},
			expect:          "http",
		},
		{
			name:            "returns https for TLS from untrusted client",
			givenIsTLS:      true,
			givenRemoteAddr: "203.0.113.10:1234",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"http"}},
			expect:          "https",
		},
		{
			name:            "trusts X-Forwarded-Proto from loopback",
			givenRemoteAddr: "127.0.0.1:1234",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"https"}},
			expect:          "https",
		},
		{
			name:            "trusts X-Forwarded-Proto from IPv6 loopback",
			givenRemoteAddr: "[::1]:1234",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"https"}},
			expect:          "https",
		},
		{
			name:            "trusts X-Forwarded-Proto from unix socket peer",
			givenRemoteAddr: "@",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"https"}},
			expect:          "https",
		},
		{
			name:            "ignores X-Forwarded-Proto from unparsable remote address",
			givenRemoteAddr: "not-an-ip:1234",
			givenHeaders:    http.Header{HeaderXForwardedProto: []string{"https"}},
			expect:          "http",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.0.0.1:1234"
			if tc.givenRemoteAddr != "" {
				req.RemoteAddr = tc.givenRemoteAddr
			}
			if tc.givenHeaders != nil {
				req.Header = tc.givenHeaders
			}
			c := NewContext(req, nil)
			if tc.givenIsTLS {
				c.request.TLS = &tls.ConnectionState{}
			}

			assert.Equal(t, tc.expect, c.Scheme())
		})
	}
}

func TestContext_IsWebSocket(t *testing.T) {
	tests := []struct {
		c  *Context
		ws assert.BoolAssertionFunc
	}{
		{
			&Context{
				request: &http.Request{
					Header: http.Header{
						HeaderUpgrade:    []string{"websocket"},
						HeaderConnection: []string{"upgrade"},
					},
				},
			},
			assert.True,
		},
		{
			&Context{
				request: &http.Request{
					Header: http.Header{
						HeaderUpgrade:    []string{"Websocket"},
						HeaderConnection: []string{"Upgrade"},
					},
				},
			},
			assert.True,
		},
		{
			&Context{
				request: &http.Request{},
			},
			assert.False,
		},
		{
			&Context{
				request: &http.Request{
					Header: http.Header{HeaderUpgrade: []string{"other"}},
				},
			},
			assert.False,
		},
		{
			&Context{
				request: &http.Request{
					Header: http.Header{
						HeaderUpgrade:    []string{"websocket"},
						HeaderConnection: []string{"close"},
					},
				},
			},
			assert.False,
		},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("test %d", i+1), func(t *testing.T) {
			tt.ws(t, tt.c.IsWebSocket())
		})
	}
}

func TestContext_Bind(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(userJSON))
	c := e.NewContext(req, nil)
	u := new(user)

	req.Header.Add(HeaderContentType, MIMEApplicationJSON)
	err := c.Bind(u)
	assert.NoError(t, err)
	assert.Equal(t, &user{ID: 1, Name: "Jon Snow"}, u)
}

func TestContext_RealIP(t *testing.T) {
	_, ipv6ForRemoteAddrExternalRange, _ := net.ParseCIDR("2001:db8::/64")

	var testCases = []struct {
		name            string
		givenIPExtrator IPExtractor
		whenReq         *http.Request
		expect          string
	}{
		{
			name:            "ip from remote addr",
			givenIPExtrator: nil,
			whenReq:         &http.Request{RemoteAddr: "89.89.89.89:1654"},
			expect:          "89.89.89.89",
		},
		{
			name:            "ip from bare remote addr without port",
			givenIPExtrator: nil,
			whenReq:         &http.Request{RemoteAddr: "89.89.89.89"},
			expect:          "89.89.89.89",
		},
		{
			name:            "ip from bare ipv6 remote addr without port",
			givenIPExtrator: nil,
			whenReq:         &http.Request{RemoteAddr: "2001:db8::1"},
			expect:          "2001:db8::1",
		},
		{
			name:            "ip from ip extractor",
			givenIPExtrator: ExtractIPFromRealIPHeader(TrustIPRange(ipv6ForRemoteAddrExternalRange)),
			whenReq: &http.Request{
				Header: http.Header{
					HeaderXRealIP:       []string{"[2001:db8::113:199]"},
					HeaderXForwardedFor: []string{"[2001:db8::113:198], [2001:db8::113:197]"}, // <-- should not affect anything
				},
				RemoteAddr: "[2001:db8::113:1]:8080",
			},
			expect: "2001:db8::113:199",
		},
		{
			name:            "ip from X-Real-IP header over unix socket",
			givenIPExtrator: ExtractIPFromRealIPHeader(),
			whenReq: &http.Request{
				Header: http.Header{
					HeaderXRealIP: []string{"203.0.113.199"},
				},
				RemoteAddr: "@",
			},
			expect: "203.0.113.199",
		},
		{
			name:            "ip from X-Forwarded-For header over unix socket",
			givenIPExtrator: ExtractIPFromXFFHeader(),
			whenReq: &http.Request{
				Header: http.Header{
					HeaderXForwardedFor: []string{"203.0.113.199, 10.0.0.1"},
				},
				RemoteAddr: "@",
			},
			expect: "203.0.113.199",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			c := e.NewContext(tc.whenReq, nil)
			if tc.givenIPExtrator != nil {
				e.IPExtractor = tc.givenIPExtrator
			}
			assert.Equal(t, tc.expect, c.RealIP())
		})
	}
}

func TestContext_File(t *testing.T) {
	var testCases = []struct {
		whenFS           fs.FS
		name             string
		whenFile         string
		expectError      string
		expectStartsWith []byte
		expectStatus     int
	}{
		{
			name:             "ok, from default file system",
			whenFile:         "_fixture/images/walle.png",
			whenFS:           nil,
			expectStatus:     http.StatusOK,
			expectStartsWith: []byte{0x89, 0x50, 0x4e},
		},
		{
			name:             "ok, from custom file system",
			whenFile:         "walle.png",
			whenFS:           os.DirFS("_fixture/images"),
			expectStatus:     http.StatusOK,
			expectStartsWith: []byte{0x89, 0x50, 0x4e},
		},
		{
			name:             "nok, not existent file",
			whenFile:         "not.png",
			whenFS:           os.DirFS("_fixture/images"),
			expectStatus:     http.StatusOK,
			expectStartsWith: nil,
			expectError:      "Not Found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			if tc.whenFS != nil {
				e.Filesystem = tc.whenFS
			}

			handler := func(ec *Context) error {
				return ec.File(tc.whenFile)
			}

			req := httptest.NewRequest(http.MethodGet, "/match.png", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			err := handler(c)

			assert.Equal(t, tc.expectStatus, rec.Code)
			if tc.expectError != "" {
				assert.EqualError(t, err, tc.expectError)
			} else {
				assert.NoError(t, err)
			}

			body := rec.Body.Bytes()
			if len(body) > len(tc.expectStartsWith) {
				body = body[:len(tc.expectStartsWith)]
			}
			assert.Equal(t, tc.expectStartsWith, body)
		})
	}
}

func TestContext_FileFS(t *testing.T) {
	var testCases = []struct {
		whenFS           fs.FS
		name             string
		whenFile         string
		expectError      string
		expectStartsWith []byte
		expectStatus     int
	}{
		{
			name:             "ok",
			whenFile:         "walle.png",
			whenFS:           os.DirFS("_fixture/images"),
			expectStatus:     http.StatusOK,
			expectStartsWith: []byte{0x89, 0x50, 0x4e},
		},
		{
			name:             "nok, not existent file",
			whenFile:         "not.png",
			whenFS:           os.DirFS("_fixture/images"),
			expectStatus:     http.StatusOK,
			expectStartsWith: nil,
			expectError:      "Not Found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()

			handler := func(ec *Context) error {
				return ec.FileFS(tc.whenFile, tc.whenFS)
			}

			req := httptest.NewRequest(http.MethodGet, "/match.png", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			err := handler(c)

			assert.Equal(t, tc.expectStatus, rec.Code)
			if tc.expectError != "" {
				assert.EqualError(t, err, tc.expectError)
			} else {
				assert.NoError(t, err)
			}

			body := rec.Body.Bytes()
			if len(body) > len(tc.expectStartsWith) {
				body = body[:len(tc.expectStartsWith)]
			}
			assert.Equal(t, tc.expectStartsWith, body)
		})
	}
}

func TestLogger(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)

	log1 := c.Logger()
	assert.NotNil(t, log1)
	assert.Equal(t, e.Logger, log1)

	customLogger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	c.SetLogger(customLogger)
	assert.Equal(t, customLogger, c.Logger())

	// Resetting the context returns the initial Echo logger
	c.Reset(nil, nil)
	assert.Equal(t, e.Logger, c.Logger())
}

func TestRouteInfo(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)

	orgRI := RouteInfo{
		Name:       "root",
		Method:     http.MethodGet,
		Path:       "/*",
		Parameters: []string{"*"},
	}
	c.route = &orgRI
	ri := c.RouteInfo()
	assert.Equal(t, orgRI, ri)

	// Test mutability when middlewares start to change things

	// RouteInfo inside context will not be affected when returned instance is changed
	expect := orgRI.Clone()
	ri.Path = "changed"
	ri.Parameters[0] = "changed"
	assert.Equal(t, expect, c.RouteInfo())

	// RouteInfo inside context will not be affected when returned instance is changed
	expect = c.RouteInfo()
	orgRI.Name = "changed"
	assert.NotEqual(t, expect, c.RouteInfo())
}

func TestContextResetClearsPathValuesBackingArray(t *testing.T) {
	e := New()
	c := e.NewContext(nil, nil)
	c.SetPathValues(PathValues{
		{Name: "id", Value: "12345"},
		{Name: "token", Value: "secret-value"},
	})
	// Shortening the slice leaves the previous second element in spare capacity.
	c.SetPathValues(PathValues{
		{Name: "id", Value: "67890"},
	})

	origCap := cap(*c.pathValues)
	c.Reset(nil, nil)

	assert.Empty(t, *c.pathValues)
	assert.Equal(t, origCap, cap(*c.pathValues))
	for i, pv := range (*c.pathValues)[:cap(*c.pathValues)] {
		assert.Equal(t, PathValue{}, pv, "pathValues backing array element %d should be zeroed", i)
	}
}
