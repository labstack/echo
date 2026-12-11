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
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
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
	dsw delayedStatusWriter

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
	c.path = ""
	// NOTE: empty by setting length to 0. PathValues has to have capacity of c.echo.contextPathParamAllocSize at all times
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

// SetRequest sets `*http.Request`.
func (c *Context) SetRequest(r *http.Request) {
	c.request = r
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
		var seg string
		seg, query, _ = strings.Cut(query, "&")
		if seg == "" || strings.Contains(seg, ";") {
			continue
		}
		key, value, _ := strings.Cut(seg, "=")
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
//     Echo.Pre, before BodyLimit can act).
//   - Otherwise the form is parsed once with the configured
//     FormParseMaxMemory via FormValues.
//   - If parsing fails, whatever net/http managed to parse into
//     Request.Form (e.g. URL query values) is preserved, again matching
//     Request.FormValue, which ignores parse errors.
//
// FormValues keeps its strict contract and still reports the parse error.
func (c *Context) bestEffortFormValues() url.Values {
	if c.request.Form != nil {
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
	// mime.ParseMediaType returns the (lower-cased) media type even when a
	// parameter is malformed (err == mime.ErrInvalidMediaParameter), so match
	// on the media type alone: a malformed multipart header such as
	// "multipart/form-data; boundary" must surface a parse error instead of
	// silently falling back to ParseForm. hasMultipartMediaType additionally
	// covers headers ParseMediaType rejects outright (e.g. duplicate
	// parameter names on Go 1.27, where it returns no media type at all).
	if mediaType, _, _ := mime.ParseMediaType(c.request.Header.Get(HeaderContentType)); mediaType == MIMEMultipartForm || hasMultipartMediaType(c.request.Header.Get(HeaderContentType)) {
		if err := c.parseMultipartForm(); err != nil {
			return nil, err
		}
	} else {
		if err := c.request.ParseForm(); err != nil {
			return nil, err
		}
	}
	return c.request.Form, nil
}

// hasMultipartMediaType reports whether the Content-Type's media type token
// (everything before the first ';') is multipart/form-data, ignoring case
// and surrounding whitespace. Unlike mime.ParseMediaType it does not reject
// malformed parameters.
func hasMultipartMediaType(contentType string) bool {
	token, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(token), MIMEMultipartForm)
}

// multipartBoundaryParam extracts the boundary parameter from a
// Content-Type header without validating the other parameters, so headers
// rejected by mime.ParseMediaType (e.g. duplicate parameter names) can
// still be parsed the way net/http's reader accepts them.
func multipartBoundaryParam(contentType string) string {
	for param := range strings.SplitSeq(contentType, ";") {
		name, value, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(name), "boundary") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// parseMultipartForm parses a multipart/form-data request body using the
// configured FormParseMaxMemory, mirroring http.Request.ParseMultipartForm.
// Headers whose media type net/http rejects only because of malformed
// parameters (e.g. duplicate parameter names on Go 1.27) fall back to
// extracting the boundary tolerantly and reading the form directly.
func (c *Context) parseMultipartForm() error {
	if c.request.MultipartForm != nil {
		return nil
	}
	contentType := c.request.Header.Get(HeaderContentType)
	if mediaType, _, _ := mime.ParseMediaType(contentType); mediaType == MIMEMultipartForm {
		return c.request.ParseMultipartForm(c.formParseMaxMemory)
	}
	if !hasMultipartMediaType(contentType) {
		// Mirror http.Request.ParseMultipartForm: it parses the (url-encoded)
		// form into Request.Form before reporting ErrNotMultipart. Callers
		// such as the form extractor rely on that side effect.
		if c.request.Form == nil {
			_ = c.request.ParseForm()
		}
		return http.ErrNotMultipart
	}
	boundary := multipartBoundaryParam(contentType)
	if boundary == "" {
		return errors.New("http: no multipart boundary param in Content-Type")
	}
	// Populate Request.Form from the URL query first, exactly like
	// http.Request.ParseMultipartForm does, so query values survive even
	// if the body then fails to parse.
	var parseFormErr error
	if c.request.Form == nil {
		parseFormErr = c.request.ParseForm()
	}
	f, err := multipart.NewReader(c.request.Body, boundary).ReadForm(c.formParseMaxMemory)
	if err != nil {
		return err
	}
	// Request.Form is guaranteed non-nil here: it was either already
	// initialized or ParseForm above initialized it.
	if c.request.PostForm == nil {
		c.request.PostForm = make(url.Values)
	}
	for k, v := range f.Value {
		c.request.Form[k] = append(c.request.Form[k], v...)
		c.request.PostForm[k] = append(c.request.PostForm[k], v...)
	}
	c.request.MultipartForm = f
	return parseFormErr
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
func (c *Context) writeJSONPHeader(code int, callback string) error {
	if !isValidJSONPCallback(callback) {
		return ErrBadRequest.Wrap(ErrInvalidJSONPCallback)
	}
	c.writeContentType(MIMEApplicationJavaScriptCharsetUTF8)
	c.response.Header().Set(HeaderXContentTypeOptions, "nosniff")
	c.response.WriteHeader(code)
	return nil
}

func (c *Context) jsonPBlob(code int, callback string, i any) (err error) {
	if err = c.writeJSONPHeader(code, callback); err != nil {
		return
	}
	if _, err = c.response.Write(stringToBytes(callback)); err != nil {
		return
	}
	if _, err = c.response.Write(jsonpOpen); err != nil {
		return
	}
	if err = c.echo.JSONSerializer.Serialize(c, i, ""); err != nil {
		return
	}
	if _, err = c.response.Write(jsonpClose); err != nil {
		return
	}
	return
}

func (c *Context) json(code int, i any, indent string) error {
	c.writeContentType(MIMEApplicationJSON)

	// as JSONSerializer.Serialize can fail, and in that case we need to delay sending status code to the client until
	// (global) error handler decides correct status code for the error to be sent to the client.
	// For that we need to use writer that can store the proposed status code until the first Write is called.
	resp := c.Response()
	// Reuse the Context-owned delayedStatusWriter to avoid heap-allocating one per JSON response.
	// If we are already nested inside a delayed write (rare: a serializer or handler calling c.JSON
	// re-entrantly), allocate a fresh writer so the outer call's writer (which is &c.dsw) is not
	// clobbered — reusing c.dsw here would make it reference itself.
	if _, nested := resp.(*delayedStatusWriter); nested {
		c.SetResponse(&delayedStatusWriter{ResponseWriter: resp, status: code})
	} else {
		c.dsw = delayedStatusWriter{ResponseWriter: resp, status: code}
		c.SetResponse(&c.dsw)
	}
	defer c.SetResponse(resp)

	return c.echo.JSONSerializer.Serialize(c, i, indent)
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
	if err = c.writeJSONPHeader(code, callback); err != nil {
		return
	}
	if _, err = c.response.Write(stringToBytes(callback)); err != nil {
		return
	}
	if _, err = c.response.Write(jsonpOpen); err != nil {
		return
	}
	if _, err = c.response.Write(b); err != nil {
		return
	}
	_, err = c.response.Write(jsonpClose)
	return
}

func (c *Context) xml(code int, i any, indent string) (err error) {
	c.writeContentType(MIMEApplicationXMLCharsetUTF8)
	c.response.WriteHeader(code)
	enc := xml.NewEncoder(c.response)
	if indent != "" {
		enc.Indent("", indent)
	}
	if _, err = c.response.Write([]byte(xml.Header)); err != nil {
		return
	}
	return enc.Encode(i)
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
	if _, err = c.response.Write([]byte(xml.Header)); err != nil {
		return
	}
	_, err = c.response.Write(b)
	return
}

// Blob sends a blob response with status code and content type.
func (c *Context) Blob(code int, contentType string, b []byte) (err error) {
	c.writeContentType(contentType)
	c.response.WriteHeader(code)
	_, err = c.response.Write(b)
	return
}

// Stream sends a streaming response with status code and content type.
func (c *Context) Stream(code int, contentType string, r io.Reader) (err error) {
	c.writeContentType(contentType)
	c.response.WriteHeader(code)
	_, err = io.Copy(c.response, r)
	return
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
