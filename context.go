// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"bytes"
	stdContext "context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unsafe"
)

// stringToBytes returns a []byte view over s without copying, avoiding the allocation+copy of []byte(s)
// on the response write path (the zero-copy technique used by fasthttp/fiber).
//
// Contract — all of the following must hold at every call site:
//   - The result is read-only: writing through it is undefined behaviour.
//   - The callee must NOT retain the slice beyond the call. It is only passed to the response
//     Writer's Write, whose io.Writer contract forbids retaining/mutating the argument. Note the
//     concrete writer may be a wrapping ResponseWriter (e.g. gzip); such writers must copy, not alias.
//   - s must stay reachable for as long as the slice is used: the slice aliases s's backing array.
func stringToBytes(s string) []byte {
	if s == "" {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// jsonpOpen and jsonpClose are the constant byte wrappers for JSONP payloads, kept as package-level
// slices to avoid allocating them on every JSONP response.
var (
	jsonpOpen  = []byte("(")
	jsonpClose = []byte(");")
)

const (
	// ContextKeyHeaderAllow is set by Router for getting value for `Allow` header in later stages of handler call chain.
	// Allow header is mandatory for status 405 (method not found) and useful for OPTIONS method requests.
	// It is added to context only when Router does not find matching method handler for request.
	ContextKeyHeaderAllow = "echo_header_allow"
)

const (
	// defaultMemory is default value for memory limit that is used when
	// parsing multipart forms (See (*http.Request).ParseMultipartForm)
	defaultMemory int64 = 32 << 20 // 32 MB
	indexPage           = "index.html"
)

// Context represents the context of the current HTTP request. It holds request and
// response objects, path, path parameters, data and registered handler.
type Context struct {
	request     *http.Request
	orgResponse *Response
	response    http.ResponseWriter
	query       url.Values

	// formParseMaxMemory is used for http.Request.ParseMultipartForm
	formParseMaxMemory int64

	route      *RouteInfo
	pathValues *PathValues

	// handler is the route handler resolved during routing. It is invoked by the terminal of the global
	// middleware chain (see Echo.buildRouterChains) so that the chain can be compiled once and reused.
	handler HandlerFunc

	// dsw is reused by json() so that each JSON response does not heap-allocate a delayedStatusWriter.
	// It lives on the pooled Context; &c.dsw is a stable, allocation-free pointer. Only json() may point
	// the response at &c.dsw, and only via the nested-call guard there — aliasing it to itself (wrapping
	// &c.dsw around &c.dsw) would make the response writer reference itself.
	dsw      delayedStatusWriter
	dswInUse bool

	store  map[string]any
	echo   *Echo
	logger *slog.Logger

	path string
	lock sync.RWMutex
}

// NewContext returns a new Context instance.
//
// Note: request,response and e can be left to nil as Echo.ServeHTTP will call c.Reset(req,resp) anyway
// these arguments are useful when creating context for tests and cases like that.
func NewContext(r *http.Request, w http.ResponseWriter, opts ...any) *Context {
	var e *Echo
	for _, opt := range opts {
		switch v := opt.(type) {
		case *Echo:
			e = v
		}
	}
	return newContext(r, w, e)
}

func newContext(r *http.Request, w http.ResponseWriter, e *Echo) *Context {
	// store is created lazily by Set and cleared (not freed) by Reset, so we deliberately do not allocate a map here.
	c := &Context{
		pathValues: nil,
		echo:       e,
		logger:     nil,
	}
	var logger *slog.Logger
	paramLen := int32(0)
	formParseMaxMemory := defaultMemory
	if e != nil {
		paramLen = e.contextPathParamAllocSize.Load()
		logger = e.Logger
		formParseMaxMemory = e.formParseMaxMemory
	}
	if logger == nil {
		logger = slog.Default()
	}
	c.logger = logger
	p := make(PathValues, 0, paramLen)
	c.pathValues = &p

	c.SetRequest(r)
	c.orgResponse = NewResponse(w, logger)
	c.response = c.orgResponse
	c.formParseMaxMemory = formParseMaxMemory
	return c
}

// Reset resets the context after request completes. It must be called along
// with `Echo#AcquireContext()` and `Echo#ReleaseContext()`.
// See `Echo#ServeHTTP()`
func (c *Context) Reset(r *http.Request, w http.ResponseWriter) {
	c.request = r
	c.orgResponse.reset(w)
	c.response = c.orgResponse
	c.query = nil
	// clear (rather than nil) keeps the map allocated on the pooled Context so that requests using Set
	// do not allocate a fresh map each time. clear(nil) is a no-op.
	clear(c.store)
	c.logger = c.echo.Logger

	c.route = nil
	c.handler = nil
	c.dsw = delayedStatusWriter{}
	c.dswInUse = false
	c.path = ""
	c.clearPathValues()
}

// clearPathValues empties pathValues and zeroes its whole backing array, so a pooled Context does not keep
// the previous request's path parameter strings alive.
// NOTE: empty by setting length to 0. PathValues has to have capacity of c.echo.contextPathParamAllocSize at all times
func (c *Context) clearPathValues() {
	clear((*c.pathValues)[:cap(*c.pathValues)])
	*c.pathValues = (*c.pathValues)[:0]
}

func (c *Context) writeContentType(value string) {
	header := c.response.Header()
	if header.Get(HeaderContentType) == "" {
		header.Set(HeaderContentType, value)
	}
}

// Request returns `*http.Request`.
func (c *Context) Request() *http.Request {
	return c.request
}

// SetRequest replaces the request and clears the cached query parameters.
// The matched route, path and path values are unchanged.
func (c *Context) SetRequest(r *http.Request) {
	c.request = r
	c.query = nil
}

// Response returns `*Response`.
func (c *Context) Response() http.ResponseWriter {
	return c.response
}

// SetResponse sets `*http.ResponseWriter`. Some context methods and/or middleware require that given ResponseWriter implements following
// method `Unwrap() http.ResponseWriter` which eventually should return *echo.Response instance.
func (c *Context) SetResponse(r http.ResponseWriter) {
	c.response = r
}

// IsTLS returns true if HTTP connection is TLS otherwise false.
func (c *Context) IsTLS() bool {
	return c.request.TLS != nil
}

// IsWebSocket returns true if HTTP connection is WebSocket otherwise false.
func (c *Context) IsWebSocket() bool {
	upgrade := c.request.Header.Get(HeaderUpgrade)
	connection := c.request.Header.Get(HeaderConnection)
	return strings.EqualFold(upgrade, "websocket") && strings.Contains(strings.ToLower(connection), "upgrade")
}

// Scheme returns the protocol scheme in lowercase: `http` or `https`, or `ws` or `wss` when a trusted proxy reports
// them.
//
// Echo#SchemeExtractor decides how the scheme is determined. When it is not set, the forwarding headers
// (`X-Forwarded-Proto`, `X-Forwarded-Protocol`, `X-Forwarded-Ssl` and `X-Url-Scheme`) are used only for requests
// that come directly from a loopback, link-local or private network address or a unix socket.
// See ExtractSchemeFromHeaders.
func (c *Context) Scheme() string {
	// Can't use `r.Request.URL.Scheme`
	// See: https://groups.google.com/forum/#!topic/golang-nuts/pMUkBlQBDF0
	if c.echo != nil && c.echo.SchemeExtractor != nil {
		return c.echo.SchemeExtractor(c.request)
	}
	return extractScheme(c.request, defaultSchemeChecker)
}

// RealIP returns the client IP address using the configured extraction strategy.
//
// If Echo#IPExtractor is set, it is used to resolve the client IP from the incoming request (typically via proxy
// headers such as X-Forwarded-For or X-Real-IP).
// Look into the `ip.go` file for comments and examples.
//
// See:
//   - Echo#ExtractIPFromXFFHeader for `X-Forwarded-For` handling with trust checks
//   - Echo#ExtractIPFromRealIPHeader for `X-Real-IP` handling with trust checks
//   - Echo#LegacyIPExtractor for `v4` compatibility (spoofable, no trust checks built in)
//
// If no extractor is configured, RealIP falls back to the request RemoteAddr, returning only the host portion.
//
// Notes:
//   - No validation or trust enforcement is performed unless implemented by the configured IPExtractor.
//   - When relying on proxy headers, ensure the application is deployed behind trusted intermediaries to avoid spoofing.
func (c *Context) RealIP() string {
	if c.echo != nil && c.echo.IPExtractor != nil {
		return c.echo.IPExtractor(c.request)
	}
	// req.RemoteAddr is the IP address of the remote end of the connection, which may be a proxy. It is populated by the
	// http.conn.readRequest() method and uses net.Conn.RemoteAddr().String() which we trust.
	// Use extractIP so bare IPs (no host:port) still resolve, matching ExtractIPDirect.
	return extractIP(c.request)
}

// Path returns the registered path for the handler.
func (c *Context) Path() string {
	return c.path
}

// SetPath sets the registered path for the handler.
func (c *Context) SetPath(p string) {
	c.path = p
}

// RouteInfo returns current request route information. Method, Path, Name and params if they exist for matched route.
//
// RouteInfo returns generic "empty" struct for these cases:
// * Context is accessed before Routing is done. For example inside Pre middlewares (`e.Pre()`)
// * Router did not find matching route - 404 (route not found)
// * Router did not find matching route with same method - 405 (method not allowed)
func (c *Context) RouteInfo() RouteInfo {
	if c.route != nil {
		return c.route.Clone()
	}
	return RouteInfo{}
}

// Param returns path parameter by name.
func (c *Context) Param(name string) string {
	return c.pathValues.GetOr(name, "")
}

// ParamOr returns the path parameter or default value for the provided name.
//
// Notes for DefaultRouter implementation:
// Path parameter could be empty for cases like that:
// * route `/release-:version/bin` and request URL is `/release-/bin`
// * route `/api/:version/image.jpg` and request URL is `/api//image.jpg`
// but not when path parameter is last part of route path
// * route `/download/file.:ext` will not match request `/download/file.`
func (c *Context) ParamOr(name, defaultValue string) string {
	return c.pathValues.GetOr(name, defaultValue)
}

// PathValues returns path parameter values.
func (c *Context) PathValues() PathValues {
	return *c.pathValues
}

// SetPathValues sets path parameters for current request.
func (c *Context) SetPathValues(pathValues PathValues) {
	if pathValues == nil {
		panic("context SetPathValues called with nil PathValues")
	}
	c.setPathValues(&pathValues)
}

// InitializeRoute sets the route related variables of this request to the context.
func (c *Context) InitializeRoute(ri *RouteInfo, pathValues *PathValues) {
	c.route = ri
	c.path = ri.Path
	c.setPathValues(pathValues)
}

func (c *Context) setPathValues(pv *PathValues) {
	// Router accesses c.pathValues by index and may resize it to full capacity during routing
	// for that to work without going out-of-bounds we must make sure that c.pathValues slice is not replaced with smaller
	// slice than Router can set when routing Route with maximum amount of parameters.
	pathValues := c.pathValues
	if cap(*c.pathValues) < len(*pv) {
		// normally we should not end up here. pathValues is normally sized to Echo.contextPathParamAllocSize which should not
		// be smaller than anything router knows as maximum path parameter count to be.
		tmp := make(PathValues, len(*pv))
		c.pathValues = &tmp
		pathValues = c.pathValues
	} else if len(*c.pathValues) != len(*pv) {
		*pathValues = (*pathValues)[0:len(*pv)] // resize slice to given params length for copy to work
	}
	copy(*pathValues, *pv)
}

// QueryParam returns the query param for the provided name.
func (c *Context) QueryParam(name string) string {
	// If the full query map was already built (e.g. by QueryParams), use it. Otherwise look the single
	// key up directly from the raw query, avoiding the url.Values map allocation for the common case of
	// reading only a few params. The result is identical to url.Values.Get on the parsed query.
	if c.query != nil {
		return c.query.Get(name)
	}
	return getRawQueryParam(c.request.URL.RawQuery, name)
}

// getRawQueryParam returns the first value for name parsed directly from a raw URL query string. It
// matches url.Values.Get over url.ParseQuery output: first match wins, '+' decodes to space, percent
// escapes are decoded, segments containing ';' are skipped, and pairs whose key or value fail to
// unescape are skipped. It avoids allocating the full url.Values map for single-key lookups.
func getRawQueryParam(query, name string) string {
	for query != "" {
		// strings.IndexByte instead of strings.Cut skips the call to strings.Index for each segment.
		seg := query
		if i := strings.IndexByte(query, '&'); i >= 0 {
			seg, query = query[:i], query[i+1:]
		} else {
			query = ""
		}
		key, value := seg, ""
		if i := strings.IndexByte(seg, '='); i >= 0 {
			key, value = seg[:i], seg[i+1:]
		}
		// Unescaping never makes a key longer, so a shorter key cannot match.
		if len(key) < len(name) {
			continue
		}
		if seg == "" || strings.Contains(seg, ";") {
			continue
		}
		k, err := url.QueryUnescape(key)
		if err != nil || k != name {
			continue
		}
		v, err := url.QueryUnescape(value)
		if err != nil {
			continue
		}
		return v
	}
	return ""
}

// QueryParamOr returns the query param or default value for the provided name.
// Note: QueryParamOr does not distinguish if query had no value by that name or value was empty string
// This means URLs `/test?search=` and `/test` would both return `1` for `c.QueryParamOr("search", "1")`
func (c *Context) QueryParamOr(name, defaultValue string) string {
	value := c.QueryParam(name)
	if value == "" {
		value = defaultValue
	}
	return value
}

// QueryParams returns the query parameters as `url.Values`.
func (c *Context) QueryParams() url.Values {
	if c.query == nil {
		c.query = c.request.URL.Query()
	}
	return c.query
}

// QueryString returns the URL query string.
func (c *Context) QueryString() string {
	return c.request.URL.RawQuery
}

// FormValue returns the form field value for the provided name.
func (c *Context) FormValue(name string) string {
	return c.bestEffortFormValues().Get(name)
}

// bestEffortFormValues is the single lookup path shared by FormValue,
// FormFieldBinder and (via FormValue) MethodFromForm, so all scalar form
// helpers behave identically:
//
//   - If the form state is already initialized (Request.Form != nil), it is
//     reused as-is, matching net/http Request.FormValue semantics. An unread
//     multipart body is not consumed/spooled (e.g. when called from
//     Echo.Pre, before BodyLimit can act). Only the urlencoded body of a
//     QUERY request, which Request.ParseForm does not read, is added.
//   - Otherwise the form is parsed once with the configured
//     FormParseMaxMemory via FormValues.
//   - If parsing fails, whatever net/http managed to parse into
//     Request.Form (e.g. URL query values) is preserved, again matching
//     Request.FormValue, which ignores parse errors.
//
// FormValues keeps its strict contract and still reports the parse error.
func (c *Context) bestEffortFormValues() url.Values {
	if c.request.Form != nil {
		_ = c.readQueryForm()
		return c.request.Form
	}
	values, _ := c.FormValues()
	if values == nil {
		return c.request.Form
	}
	return values
}

// FormValueOr returns the form field value or default value for the provided name.
// Note: FormValueOr does not distinguish if form had no value by that name or value was empty string
func (c *Context) FormValueOr(name, defaultValue string) string {
	value := c.FormValue(name)
	if value == "" {
		value = defaultValue
	}
	return value
}

// FormValues returns the form field values as `url.Values`.
func (c *Context) FormValues() (url.Values, error) {
	// Route on the media-type token itself (the part before the first ';'),
	// trimmed and case-folded. mime.ParseMediaType returns an empty media
	// type for conflicting duplicate parameters (e.g. "a=1; a=2"), which
	// would silently drop the multipart body by falling through to
	// ParseForm. Validation of the Content-Type parameters is left to
	// net/http and differs by Go release: Go 1.27.5 checks only boundary,
	// while earlier releases reject conflicting duplicates.
	mediaType, _, _ := strings.Cut(c.request.Header.Get(HeaderContentType), ";")
	if strings.EqualFold(strings.TrimSpace(mediaType), MIMEMultipartForm) {
		if err := c.parseMultipartForm(); err != nil {
			return nil, err
		}
	} else {
		if err := c.parseForm((*http.Request).ParseForm); err != nil {
			return nil, err
		}
	}
	return c.request.Form, nil
}

func (c *Context) parseMultipartForm() error {
	return c.parseForm(func(r *http.Request) error {
		return r.ParseMultipartForm(c.formParseMaxMemory)
	})
}

// parseForm calls parse with the current request. net/http reads a urlencoded body only for POST, PUT and PATCH,
// but QUERY (RFC 10008) sends its form in the body too, so parse gets a copy of a QUERY request with the POST method.
func (c *Context) parseForm(parse func(r *http.Request) error) error {
	if c.request.Method != QUERY {
		return parse(c.request)
	}
	formErr := c.readQueryForm()
	r := *c.request
	r.Method = http.MethodPost
	err := parse(&r)
	c.request.Form, c.request.PostForm, c.request.MultipartForm = r.Form, r.PostForm, r.MultipartForm
	if err == nil {
		err = formErr
	}
	return err
}

// readQueryForm adds the urlencoded body of a QUERY request to forms that an earlier Request.ParseForm call, for
// example in a middleware, has set without reading the body. It does not read a multipart body.
func (c *Context) readQueryForm() error {
	r := c.request
	if r.Method != QUERY || r.Form == nil || len(r.PostForm) != 0 || r.MultipartForm != nil {
		return nil
	}
	post := *r
	post.Method = http.MethodPost
	post.PostForm = nil
	err := post.ParseForm()
	r.PostForm = post.PostForm
	// ParseForm leaves an existing Form as it is, so add the body values in front, like it does for a new one.
	for k, v := range r.PostForm {
		r.Form[k] = append(slices.Clone(v), r.Form[k]...)
	}
	return err
}

// FormFile returns the multipart form file for the provided name.
func (c *Context) FormFile(name string) (*multipart.FileHeader, error) {
	mf, err := c.MultipartForm()
	if err != nil {
		return nil, err
	}
	// Return the parsed FileHeader directly instead of opening the file just
	// to discard the handle, mirroring http.Request.FormFile's missing-file
	// semantics.
	if mf == nil || len(mf.File[name]) == 0 {
		return nil, http.ErrMissingFile
	}
	return mf.File[name][0], nil
}

// MultipartForm returns the multipart form.
func (c *Context) MultipartForm() (*multipart.Form, error) {
	err := c.parseMultipartForm()
	return c.request.MultipartForm, err
}

// Cookie returns the named cookie provided in the request.
func (c *Context) Cookie(name string) (*http.Cookie, error) {
	return c.request.Cookie(name)
}

// SetCookie adds a `Set-Cookie` header in HTTP response.
func (c *Context) SetCookie(cookie *http.Cookie) {
	http.SetCookie(c.Response(), cookie)
}

// Cookies returns the HTTP cookies sent with the request.
func (c *Context) Cookies() []*http.Cookie {
	return c.request.Cookies()
}

// Get retrieves data from the context.
// Method returns any(nil) when key does not exist which is different from typed nil (eg. []byte(nil)).
func (c *Context) Get(key string) any {
	// Unlock without defer to avoid the deferred-call overhead on this hot path.
	c.lock.RLock()
	v := c.store[key]
	c.lock.RUnlock()
	return v
}

// Set saves data in the context.
func (c *Context) Set(key string, val any) {
	c.lock.Lock()
	if c.store == nil {
		c.store = make(map[string]any)
	}
	c.store[key] = val
	c.lock.Unlock()
}

// Bind binds path params, query params and the request body into provided type `i`. The default binder
// binds body based on Content-Type header.
func (c *Context) Bind(i any) error {
	return c.echo.Binder.Bind(c, i)
}

type validatorCtx interface {
	ValidateCtx(ctx stdContext.Context, i any) error
}

// Validate validates provided `i`. It is usually called after `Context#Bind()`.
// Validator must be registered using `Echo#Validator`.
func (c *Context) Validate(i any) error {
	if c.echo.Validator == nil {
		return ErrValidatorNotRegistered
	}
	return c.echo.Validator.Validate(i)
}

// ValidateCtx validates i using the current request's context. If the registered
// Validator implements ValidateCtx(context.Context, any) error, that method is
// called instead of Validate. Otherwise, Validate is called.
//
// The validator must still implement Validate to satisfy the Validator interface.
// Wrappers that embed a context-aware validator must implement ValidateCtx if they
// need to preserve checks performed by their own Validate method.
//
// If there is no request, context.Background() is used. Cancellation and deadlines
// are passed to the validator; the validator is responsible for honoring them.
func (c *Context) ValidateCtx(i any) error {
	if v, ok := c.echo.Validator.(validatorCtx); ok {
		ctx := stdContext.Background()
		if req := c.Request(); req != nil {
			ctx = req.Context()
		}
		return v.ValidateCtx(ctx, i)
	}
	return c.Validate(i)
}

// Render renders a template with data and sends a text/html response with status
// code. Renderer must be registered using `Echo.Renderer`.
func (c *Context) Render(code int, name string, data any) (err error) {
	if c.echo.Renderer == nil {
		return ErrRendererNotRegistered
	}
	// as Renderer.Render can fail, and in that case we need to delay sending status code to the client until
	// (global) error handler decides the correct status code for the error to be sent to the client, so we need to write
	//  the rendered template to the buffer first.
	//
	// html.Template.ExecuteTemplate() documentations writes:
	// > If an error occurs executing the template or writing its output,
	// > execution stops, but partial results may already have been written to
	// > the output writer.

	buf := new(bytes.Buffer)
	if err = c.echo.Renderer.Render(c, buf, name, data); err != nil {
		return
	}
	return c.HTMLBlob(code, buf.Bytes())
}

// HTML sends an HTTP response with status code.
func (c *Context) HTML(code int, html string) (err error) {
	return c.HTMLBlob(code, stringToBytes(html))
}

// HTMLBlob sends an HTTP blob response with status code.
func (c *Context) HTMLBlob(code int, b []byte) (err error) {
	return c.Blob(code, MIMETextHTMLCharsetUTF8, b)
}

// String sends a string response with status code.
func (c *Context) String(code int, s string) (err error) {
	return c.Blob(code, MIMETextPlainCharsetUTF8, stringToBytes(s))
}

// isValidJSONPCallback reports whether callback can be used as a JSONP function name: an empty string, a JavaScript
// identifier or a dot-separated path of identifiers (e.g. `cb`, `jQuery_123`, `ns.handlers.cb`). Only ASCII letters,
// digits, `_` and `$` are allowed, so the callback cannot inject other JavaScript into the response.
func isValidJSONPCallback(callback string) bool {
	if callback == "" {
		return true
	}
	atStart := true // at the start of an identifier
	for i := 0; i < len(callback); i++ {
		ch := callback[i]
		switch {
		case ch == '.':
			if atStart {
				return false
			}
			atStart = true
		case ch == '_' || ch == '$' || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z'):
			atStart = false
		case '0' <= ch && ch <= '9':
			if atStart {
				return false
			}
		default:
			return false
		}
	}
	return !atStart
}

// writeJSONPHeader validates the callback and writes the JSONP response headers.
func writeJSONPHeader(w http.ResponseWriter, code int, callback string) error {
	if !isValidJSONPCallback(callback) {
		return ErrBadRequest.Wrap(ErrInvalidJSONPCallback)
	}
	if w.Header().Get(HeaderContentType) == "" {
		w.Header().Set(HeaderContentType, MIMEApplicationJavaScriptCharsetUTF8)
	}
	w.Header().Set(HeaderXContentTypeOptions, "nosniff")
	w.WriteHeader(code)
	return nil
}

// writeAll writes b through c.response and reports a short write as io.ErrShortWrite
// instead of silently dropping the bytes the writer did not accept.
func (c *Context) writeAll(b []byte) error {
	n, err := c.response.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	return err
}

func (c *Context) jsonPBlob(code int, callback string, i any) (err error) {
	if !isValidJSONPCallback(callback) {
		return ErrBadRequest.Wrap(ErrInvalidJSONPCallback)
	}
	resp := c.Response()
	header := resp.Header()
	contentType := header.Get(HeaderContentType)
	c.writeContentType(MIMEApplicationJavaScriptCharsetUTF8)
	w := &jsonpResponseWriter{
		ResponseWriter: resp, code: code, callback: callback,
		contentType: header.Get(HeaderContentType),
	}
	c.SetResponse(w)
	defer func() {
		c.SetResponse(resp)
		if !w.started {
			if contentType == "" {
				header.Del(HeaderContentType)
			} else {
				header.Set(HeaderContentType, contentType)
			}
		}
	}()
	if err = c.echo.JSONSerializer.Serialize(c, i, ""); err != nil {
		return
	}
	if err = w.start(); err != nil {
		return
	}
	err = c.writeAll(jsonpClose)
	return
}

// jsonpResponseWriter writes the callback prefix when serialization first writes
// or flushes, leaving an unwritten response available to the error handler.
type jsonpResponseWriter struct {
	http.ResponseWriter
	code        int
	callback    string
	contentType string
	started     bool
	err         error
}

func (w *jsonpResponseWriter) start() error {
	if w.started {
		return w.err
	}
	w.started = true
	w.ResponseWriter.Header().Set(HeaderContentType, w.contentType)
	if w.err = writeJSONPHeader(w.ResponseWriter, w.code, w.callback); w.err != nil {
		return w.err
	}
	for _, part := range [][]byte{stringToBytes(w.callback), jsonpOpen} {
		var n int
		n, w.err = w.ResponseWriter.Write(part)
		if w.err != nil {
			return w.err
		}
		if n != len(part) {
			w.err = io.ErrShortWrite
			return w.err
		}
	}
	return nil
}

func (w *jsonpResponseWriter) Write(p []byte) (int, error) {
	if err := w.start(); err != nil {
		return 0, err
	}
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n < len(p) {
		// encoding/json discards the byte count, so report the short write here.
		err = io.ErrShortWrite
	}
	return n, err
}

func (w *jsonpResponseWriter) WriteHeader(int) {
	_ = w.start()
}

func (w *jsonpResponseWriter) Flush() {
	_ = w.FlushError()
}

func (w *jsonpResponseWriter) FlushError() error {
	if !supportsFlush(w.ResponseWriter) {
		return http.ErrNotSupported
	}
	if err := w.start(); err != nil {
		return err
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *jsonpResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (c *Context) json(code int, i any, indent string) error {
	resp := c.Response()
	header := resp.Header()
	previousContentType, hasContentType := header[HeaderContentType]
	if len(previousContentType) == 0 || previousContentType[0] == "" {
		header.Set(HeaderContentType, MIMEApplicationJSON)
	}

	// as JSONSerializer.Serialize can fail, and in that case we need to delay sending status code to the client until
	// (global) error handler decides correct status code for the error to be sent to the client.
	// For that we need to use writer that can store the proposed status code until the first Write is called.
	var dsw *delayedStatusWriter
	// Reuse the Context-owned delayedStatusWriter to avoid heap-allocating one per JSON response.
	// Track use independently of the current writer: a re-entrant serializer can wrap
	// the active writer with JSONP before calling JSON again.
	inUse := c.dswInUse
	if inUse {
		dsw = &delayedStatusWriter{ResponseWriter: resp, status: code}
	} else {
		c.dswInUse = true
		c.dsw = delayedStatusWriter{ResponseWriter: resp, status: code}
		dsw = &c.dsw
	}
	serialized := false
	defer func() {
		c.dswInUse = inUse
		// Restore the header if serialization failed or panicked before writing.
		if serialized || dsw.committed {
			return
		}
		if hasContentType {
			header[HeaderContentType] = previousContentType
		} else {
			header.Del(HeaderContentType)
		}
	}()
	c.SetResponse(dsw)
	defer c.SetResponse(resp)

	err := c.echo.JSONSerializer.Serialize(c, i, indent)
	serialized = err == nil
	return err
}

// JSON sends a JSON response with status code.
func (c *Context) JSON(code int, i any) (err error) {
	return c.json(code, i, "")
}

// JSONPretty sends a pretty-print JSON with status code.
func (c *Context) JSONPretty(code int, i any, indent string) (err error) {
	return c.json(code, i, indent)
}

// JSONBlob sends a JSON blob response with status code.
func (c *Context) JSONBlob(code int, b []byte) (err error) {
	return c.Blob(code, MIMEApplicationJSON, b)
}

// JSONP sends a JSONP response with status code. It uses `callback` to construct
// the JSONP payload.
//
// The callback must be empty, a JavaScript identifier or a dot-separated path of identifiers using only ASCII
// letters, digits, `_` and `$`. Otherwise nothing is written and a 400 Bad Request error wrapping
// ErrInvalidJSONPCallback is returned. The response has the `X-Content-Type-Options: nosniff` header.
//
// Any website can load a JSONP response with a <script> tag, including the user's cookies. Do not use JSONP for
// data that requires authentication; use JSON with CORS instead.
func (c *Context) JSONP(code int, callback string, i any) (err error) {
	return c.jsonPBlob(code, callback, i)
}

// JSONPBlob sends a JSONP blob response with status code. It uses `callback`
// to construct the JSONP payload. The callback is validated like in Context.JSONP.
func (c *Context) JSONPBlob(code int, callback string, b []byte) (err error) {
	if err = writeJSONPHeader(c.response, code, callback); err != nil {
		return
	}
	if err = c.writeAll(stringToBytes(callback)); err != nil {
		return
	}
	if err = c.writeAll(jsonpOpen); err != nil {
		return
	}
	if err = c.writeAll(b); err != nil {
		return
	}
	err = c.writeAll(jsonpClose)
	return
}

func (c *Context) xml(code int, i any, indent string) error {
	// encoding/xml can fail before it writes. Hold the status until the first
	// byte or an HTTP flush, and write the declaration with that byte, so the
	// error handler can still respond. A flush commits the XML content type
	// with the status. A flush that already wrote keeps that response.
	resp := c.Response()
	// Keep the writer local to this call so nested XML calls leave it intact.
	out := &xmlDeclarationWriter{
		delayedStatusWriter: delayedStatusWriter{ResponseWriter: resp, status: code, contentType: MIMEApplicationXMLCharsetUTF8},
	}
	c.SetResponse(out)
	defer c.SetResponse(resp)

	enc := xml.NewEncoder(out)
	if indent != "" {
		enc.Indent("", indent)
	}
	if err := enc.Encode(i); err != nil {
		return err
	}
	if !out.wrote {
		// Encode succeeded and wrote nothing, which is what a nil value does.
		// Keep the previous success output: the requested status and the declaration.
		return out.writeDeclaration()
	}
	return nil
}

// xmlDeclarationWriter also covers marshalers that write directly to c.Response().
type xmlDeclarationWriter struct {
	delayedStatusWriter
	wrote bool
}

func (x *xmlDeclarationWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := x.writeDeclaration(); err != nil {
		return 0, err
	}
	return x.delayedStatusWriter.Write(p)
}

func (x *xmlDeclarationWriter) writeDeclaration() error {
	if x.wrote {
		return nil
	}
	n, err := x.delayedStatusWriter.Write([]byte(xml.Header))
	if err != nil {
		return err
	}
	if n < len(xml.Header) {
		return io.ErrShortWrite
	}
	x.wrote = true
	return nil
}

// XML sends an XML response with status code.
func (c *Context) XML(code int, i any) (err error) {
	return c.xml(code, i, "")
}

// XMLPretty sends a pretty-print XML with status code.
func (c *Context) XMLPretty(code int, i any, indent string) (err error) {
	return c.xml(code, i, indent)
}

// XMLBlob sends an XML blob response with status code.
func (c *Context) XMLBlob(code int, b []byte) (err error) {
	c.writeContentType(MIMEApplicationXMLCharsetUTF8)
	c.response.WriteHeader(code)
	if err = c.writeAll([]byte(xml.Header)); err != nil {
		return
	}
	err = c.writeAll(b)
	return
}

// Blob sends a blob response with status code and content type.
func (c *Context) Blob(code int, contentType string, b []byte) (err error) {
	c.writeContentType(contentType)
	c.response.WriteHeader(code)
	err = c.writeAll(b)
	return
}

// Stream sends a streaming response with status code and content type.
func (c *Context) Stream(code int, contentType string, r io.Reader) error {
	header := c.response.Header()
	previousContentType, hasContentType := header[HeaderContentType]
	c.writeContentType(contentType)

	writer := delayedStatusWriter{ResponseWriter: c.response, status: code}
	// Restore the header for the error handler if the stream fails before writing.
	defer func() {
		if writer.committed {
			return
		}
		if hasContentType {
			header[HeaderContentType] = previousContentType
		} else {
			header.Del(HeaderContentType)
		}
	}()

	if _, err := io.Copy(&writer, r); err != nil {
		return err
	}
	if !writer.committed {
		writer.WriteHeader(code)
	}
	return nil
}

// File sends a response with the content of the file.
//
// Avoid using the leading `/` slash as most of the Go standard library fs.FS implementations require relative paths for
// file operations.
func (c *Context) File(file string) error {
	return fsFile(c, file, c.echo.Filesystem)
}

// FileFS serves file from given file system.
//
// When dealing with `embed.FS` use `fs := echo.MustSubFS(fs, "rootDirectory") to create sub fs which uses necessary
// prefix for directory path. This is necessary as `//go:embed assets/images` embeds files with paths
// including `assets/images` as their prefix.
func (c *Context) FileFS(file string, filesystem fs.FS) error {
	return fsFile(c, file, filesystem)
}

func fsFile(c *Context, file string, filesystem fs.FS) error {
	file = path.Clean(file) // `os.Open` and `os.DirFs.Open()` behave differently, later does not like ``, `.`, `..` at all, but we allowed those now need to clean
	f, err := filesystem.Open(file)
	if err != nil {
		return ErrNotFound
	}
	defer f.Close()

	fi, _ := f.Stat()
	if fi.IsDir() {
		file = filepath.ToSlash(filepath.Join(file, indexPage)) // ToSlash is necessary for Windows. fs.Open and os.Open are different in that aspect.
		f, err = filesystem.Open(file)
		if err != nil {
			return ErrNotFound
		}
		defer f.Close()
		if fi, err = f.Stat(); err != nil {
			return err
		}
	}
	ff, ok := f.(io.ReadSeeker)
	if !ok {
		return errors.New("file does not implement io.ReadSeeker")
	}
	http.ServeContent(c.Response(), c.Request(), fi.Name(), fi.ModTime(), ff)
	return nil
}

// Attachment sends a response as attachment, prompting client to save the file.
//
// Avoid using the leading `/` slash as most of the Go standard library fs.FS implementations require relative paths for
// file operations.
func (c *Context) Attachment(file, name string) error {
	return c.contentDisposition(file, name, "attachment")
}

// Inline sends a response as inline, opening the file in the browser.
//
// Avoid using the leading `/` slash as most of the Go standard library fs.FS implementations require relative paths for
// file operations.
func (c *Context) Inline(file, name string) error {
	return c.contentDisposition(file, name, "inline")
}

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

func (c *Context) contentDisposition(file, name, dispositionType string) error {
	c.response.Header().Set(HeaderContentDisposition, fmt.Sprintf(`%s; filename="%s"`, dispositionType, quoteEscaper.Replace(name)))
	return c.File(file)
}

// NoContent sends a response with no body and a status code.
func (c *Context) NoContent(code int) error {
	c.response.WriteHeader(code)
	return nil
}

// Redirect redirects the request to a provided URL with status code.
func (c *Context) Redirect(code int, url string) error {
	if code < 300 || code > 308 {
		return ErrInvalidRedirectCode
	}
	c.response.Header().Set(HeaderLocation, url)
	c.response.WriteHeader(code)
	return nil
}

// Logger returns logger in Context
func (c *Context) Logger() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return c.echo.Logger
}

// SetLogger sets logger in Context
func (c *Context) SetLogger(logger *slog.Logger) {
	c.logger = logger
}

// Echo returns the `Echo` instance.
func (c *Context) Echo() *Echo {
	return c.echo
}
