// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
)

// Response wraps an http.ResponseWriter and implements its interface to be used
// by an HTTP handler to construct an HTTP response.
// See: https://golang.org/pkg/net/http/#ResponseWriter
type Response struct {
	http.ResponseWriter
	logger *slog.Logger
	// beforeFuncs are functions that are called just before the response (status) is written. Happens only once, during WriteHeader call.
	beforeFuncs []func()
	// afterFuncs are functions that are called just after the response is written. During every `Write` method call.
	afterFuncs []func()
	// writingHeader is true while WriteHeader runs the Before callbacks.
	writingHeader bool
	// flushPending records a Flush requested while the header was being written.
	flushPending bool
	Status       int
	Size         int64
	Committed    bool
}

// NewResponse creates a new instance of Response.
func NewResponse(w http.ResponseWriter, logger *slog.Logger) (r *Response) {
	return &Response{ResponseWriter: w, logger: logger}
}

// Before registers a function which is called just before the response (status) is written.
func (r *Response) Before(fn func()) {
	r.beforeFuncs = append(r.beforeFuncs, fn)
}

// After registers a function which is called just after the response is written.
func (r *Response) After(fn func()) {
	r.afterFuncs = append(r.afterFuncs, fn)
}

// WriteHeader sends an HTTP response header with status code. If WriteHeader is
// not called explicitly, the first call to Write will trigger an implicit
// WriteHeader(http.StatusOK). Thus explicit calls to WriteHeader are mainly
// used to send error codes.
func (r *Response) WriteHeader(code int) {
	if r.Committed {
		r.logger.Error("echo: response already written to client")
		return
	}
	if isInformationalStatus(code) {
		// Informational responses precede the final status and do not commit the response.
		r.ResponseWriter.WriteHeader(code)
		return
	}
	r.Status = code
	r.writingHeader = true
	defer func() {
		r.writingHeader = false
		if !r.Committed {
			// A failed Before callback or header write must not leave a deferred flush.
			r.flushPending = false
		}
	}()
	for _, fn := range r.beforeFuncs {
		fn()
	}
	r.ResponseWriter.WriteHeader(r.Status)
	r.Committed = true
	r.writingHeader = false
	if r.flushPending {
		r.flushPending = false
		r.Flush()
	}
}

// Write writes the data to the connection as part of an HTTP reply.
func (r *Response) Write(b []byte) (n int, err error) {
	if !r.Committed {
		if r.Status == 0 {
			r.Status = http.StatusOK
		}
		r.WriteHeader(r.Status)
	}
	n, err = r.ResponseWriter.Write(b)
	r.Size += int64(n)
	for _, fn := range r.afterFuncs {
		fn()
	}
	return
}

// Flush implements the http.Flusher interface to allow an HTTP handler to flush
// buffered data to the client.
// A Flush called from a Before callback is deferred until all callbacks have
// run and the final response header has been written.
// See [http.Flusher](https://golang.org/pkg/net/http/#Flusher)
func (r *Response) Flush() {
	if !r.Committed && !supportsFlush(r.ResponseWriter) {
		panic(fmt.Errorf("echo: response writer %T does not support flushing (http.Flusher interface)", r.ResponseWriter))
	}
	if r.writingHeader {
		// Calling WriteHeader again here would re-enter the Before callbacks.
		r.flushPending = true
		return
	}
	if !r.Committed {
		// Flushing sends the headers, so commit them the same way Write does.
		if r.Status == 0 {
			r.Status = http.StatusOK
		}
		// WriteHeader flushes once the header is written, which also covers
		// any Flush requested by a Before callback.
		r.flushPending = true
		r.WriteHeader(r.Status)
		if !r.flushPending {
			return
		}
		// The header was not committed (informational status), so flush here.
		r.flushPending = false
	}
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if err != nil && errors.Is(err, http.ErrNotSupported) {
		panic(fmt.Errorf("echo: response writer %T does not support flushing (http.Flusher interface)", r.ResponseWriter))
	}
}

// Hijack implements the http.Hijacker interface to allow an HTTP handler to
// take over the connection.
// This method is relevant to Websocket connection upgrades, proxis, and other advanced use cases.
// See [http.Hijacker](https://golang.org/pkg/net/http/#Hijacker)
func (r *Response) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	// newer code should do response hijacking like that
	// http.NewResponseController(responseWriter).Hijack()
	//
	// but there are older libraries that are not aware of `http.NewResponseController` and try to hijack directly
	// `hj, ok := resp.(http.Hijacker)` <-- which would fail without Response directly implementing Hijack method
	// so for that purpose we need to implement http.Hijacker interface
	return http.NewResponseController(r.ResponseWriter).Hijack()
}

// Unwrap returns the original http.ResponseWriter.
// ResponseController can be used to access the original http.ResponseWriter.
// See [https://go.dev/blog/go1.20]
func (r *Response) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *Response) reset(w http.ResponseWriter) {
	r.beforeFuncs = nil
	r.afterFuncs = nil
	r.ResponseWriter = w
	r.Size = 0
	r.Status = http.StatusOK
	r.Committed = false
	r.writingHeader = false
	r.flushPending = false
}

// UnwrapResponse unwraps given ResponseWriter to return contexts original Echo Response. rw has to implement
// following method `Unwrap() http.ResponseWriter`
func UnwrapResponse(rw http.ResponseWriter) (*Response, error) {
	for {
		switch t := rw.(type) {
		case *Response:
			return t, nil
		case interface{ Unwrap() http.ResponseWriter }:
			rw = t.Unwrap()
			continue
		default:
			return nil, errors.New("ResponseWriter does not implement 'Unwrap() http.ResponseWriter' interface or unwrap to *echo.Response")
		}
	}
}

// isInformationalStatus reports whether code is a 1xx status that precedes the final one.
// 101 Switching Protocols is final.
func isInformationalStatus(code int) bool {
	return code >= 100 && code < 200 && code != http.StatusSwitchingProtocols
}

// supportsFlush reports whether http.ResponseController can flush rw. It uses
// the same lookup, except that *Response is skipped because its Flush only
// delegates to the writer it wraps.
func supportsFlush(rw http.ResponseWriter) bool {
	for {
		if r, ok := rw.(*Response); ok {
			rw = r.ResponseWriter
			continue
		}
		switch t := rw.(type) {
		case interface{ FlushError() error }, http.Flusher:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			rw = t.Unwrap()
		default:
			return false
		}
	}
}

// shortWriteWriter reports a write that accepts fewer bytes than given and
// returns a nil error as io.ErrShortWrite. The io.Writer contract forbids that
// combination, but serializers such as encoding/json discard the byte count, so
// without this wrapper such a write truncates the response silently.
type shortWriteWriter struct {
	http.ResponseWriter
}

func (w *shortWriteWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if err == nil && n < len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}

// Flush keeps the wrapper usable as an http.Flusher. Serializers that flush
// through c.Response() expect the same flushing behaviour as the writer the
// wrapper replaced (for example delayedStatusWriter). Without it the type
// assertion fails and the serializer panics.
func (w *shortWriteWriter) Flush() {
	_ = w.FlushError()
}

// FlushError forwards a flush to the wrapped writer when it exposes one.
func (w *shortWriteWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *shortWriteWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// delayedStatusWriter is a wrapper around http.ResponseWriter that delays writing the status code until first Write is called.
// This allows (global) error handler to decide correct status code to be sent to the client.
type delayedStatusWriter struct {
	http.ResponseWriter
	committed bool
	status    int
}

func (w *delayedStatusWriter) WriteHeader(statusCode int) {
	if isInformationalStatus(statusCode) {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	// in case something else writes status code explicitly before us we need mark response committed
	w.committed = true
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *delayedStatusWriter) Write(data []byte) (int, error) {
	if !w.committed {
		w.committed = true
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.ResponseWriter.WriteHeader(w.status)
	}
	return w.ResponseWriter.Write(data)
}

func (w *delayedStatusWriter) Flush() {
	if !w.committed && supportsFlush(w.ResponseWriter) {
		// Flushing sends the headers, so send the delayed status first.
		w.committed = true
		if w.status == 0 {
			w.status = http.StatusOK
		}
		w.ResponseWriter.WriteHeader(w.status)
	}
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil && errors.Is(err, http.ErrNotSupported) {
		panic(errors.New("response writer flushing is not supported"))
	}
}

func (w *delayedStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *delayedStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// headResponseWriter captures the response that a GET handler would produce for a
// rewritten HEAD request, suppresses the body, and preserves response metadata.
//
// The writer buffers status until the downstream handler returns, so it
// can compute a Content-Length value from the number of body bytes that would have
// been written by the GET handler. If the handler already sets Content-Length
// explicitly, that value is preserved.
//
// Flush is intentionally a no-op because emitting headers early would prevent
// finalizing Content-Length after the handler completes.
type headResponseWriter struct {
	rw          http.ResponseWriter
	status      int
	wroteStatus bool
	bodyBytes   int64
	sniffBuf    []byte
}

func (w *headResponseWriter) Header() http.Header {
	return w.rw.Header()
}

func (w *headResponseWriter) WriteHeader(code int) {
	if w.wroteStatus {
		return
	}
	if isInformationalStatus(code) {
		w.rw.WriteHeader(code)
		return
	}
	w.wroteStatus = true
	w.status = code
	if r, err := UnwrapResponse(w.rw); err == nil {
		r.Committed = true
	}
}

func (w *headResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteStatus {
		w.WriteHeader(http.StatusOK)
	}
	w.bodyBytes += int64(len(b))
	// net/http normally infers the type from the first 512 body bytes.
	// Retain only that prefix because HEAD discards writes before they
	// reach the transport.
	if remaining := 512 - len(w.sniffBuf); remaining > 0 {
		w.sniffBuf = append(w.sniffBuf, b[:min(len(b), remaining)]...)
	}
	return len(b), nil
}

func (w *headResponseWriter) Flush() {
	// No-op on purpose. A HEAD response has no body, and flushing early would
	// commit headers before Content-Length can be finalized.
}

func (w *headResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.rw).Hijack()
}

func (w *headResponseWriter) Unwrap() http.ResponseWriter {
	return w.rw
}

func (w *headResponseWriter) sniffContentType(status int) {
	dst := w.rw.Header()
	_, hasContentType := dst[HeaderContentType]
	if !hasContentType && len(w.sniffBuf) > 0 &&
		dst.Get(HeaderContentEncoding) == "" && dst.Get("Transfer-Encoding") == "" &&
		!statusMustNotHaveBody(status) {
		dst.Set(HeaderContentType, http.DetectContentType(w.sniffBuf))
	}
}

func (w *headResponseWriter) commit() {
	dst := w.rw.Header()
	if w.wroteStatus &&
		dst.Get(HeaderContentLength) == "" &&
		dst.Get("Transfer-Encoding") == "" &&
		!statusMustNotHaveBody(w.status) {
		dst.Set(HeaderContentLength, strconv.FormatInt(w.bodyBytes, 10))
	}

	// "commit" the Response only when the headers were written otherwise the Echo errorhandler cannot properly handle errors
	if w.wroteStatus {
		// WriteHeader set Committed=true early so route middleware could observe it.
		// Reset it here so *Response.WriteHeader can fire beforeFuncs and reach the transport.
		if r, err := UnwrapResponse(w.rw); err == nil {
			r.Committed = false
			// Sniff after application Before hooks, just as net/http does for GET.
			// The hook also observes any final status chosen by those callbacks.
			r.Before(func() { w.sniffContentType(r.Status) })
		} else {
			w.sniffContentType(w.status)
		}
		w.rw.WriteHeader(w.status)
		// Fire After hooks on the underlying *Response so that middleware such as
		// loggers and metrics collectors observe HEAD requests the same as GET.
		// Size is set to bodyBytes (what GET would have written) so hooks see the
		// correct value when computing Content-Length or recording response size.
		if r, err := UnwrapResponse(w.rw); err == nil {
			r.Size = w.bodyBytes
			for _, fn := range r.afterFuncs {
				fn()
			}
		}
	}
}

func statusMustNotHaveBody(code int) bool {
	return (code >= 100 && code < 200) ||
		code == http.StatusNoContent ||
		code == http.StatusResetContent ||
		code == http.StatusNotModified
}

func wrapHeadHandler(handler HandlerFunc) HandlerFunc {
	return func(c *Context) error {
		originalWriter := c.Response()
		headWriter := &headResponseWriter{rw: originalWriter}

		c.SetResponse(headWriter)
		defer func() {
			c.SetResponse(originalWriter)
		}()

		err := handler(c)
		headWriter.commit()
		return err
	}
}
