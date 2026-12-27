// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

// ProxyConfig defines the config for Proxy middleware.
type ProxyConfig struct {
	// Skipper defines a function to skip middleware.
	Skipper Skipper

	// Balancer defines a load balancing technique.
	// Required.
	Balancer ProxyBalancer

	// RetryCount defines the number of times a failed proxied request should be retried
	// using the next available ProxyTarget. Defaults to 0, meaning requests are never retried.
	// Retrying can repeat upstream side effects; use RetryFilter to select operations that are safe to retry.
	// Replaying a consumed request body requires the application to set [http.Request.GetBody].
	// Incoming server requests leave GetBody nil by default.
	// With retries enabled, even the first [ProxyBalancer.Next] sees the incoming body
	// (except nil or [http.NoBody]) wrapped as an [io.ReadCloser], hiding methods such as Seek.
	RetryCount int

	// RetryFilter defines a function used to determine if a failed request to a
	// ProxyTarget should be retried. The RetryFilter will only be called when the number
	// of previous retries is less than RetryCount. If the function returns true, the
	// request will be retried. The provided error indicates the reason for the request
	// failure. When the ProxyTarget is unavailable, the error will be an instance of
	// echo.HTTPError with a code of http.StatusBadGateway. In all other cases, the error
	// will indicate an internal error in the Proxy middleware. When a RetryFilter is not
	// specified, all requests that fail with http.StatusBadGateway will be retried. A custom
	// RetryFilter can be provided to only retry specific requests. Note that RetryFilter is
	// only called when the request to the target fails, or an internal error in the Proxy
	// middleware has occurred. Successful requests that return a non-200 response code cannot
	// be retried.
	RetryFilter func(c *echo.Context, e error) bool

	// ErrorHandler defines a function which can be used to return custom errors from
	// the Proxy middleware. ErrorHandler is only invoked when there has been
	// either an internal error in the Proxy middleware or the ProxyTarget is
	// unavailable. Due to the way requests are proxied, ErrorHandler is not invoked
	// when a ProxyTarget returns a non-200 response. In these cases, the response
	// is already written so errors cannot be modified. ErrorHandler is only
	// invoked after all retry attempts have been exhausted.
	ErrorHandler func(c *echo.Context, err error) error

	// Rewrite defines URL path rewrite rules. The values captured in asterisk can be
	// retrieved by index e.g. $1, $2 and so on.
	// When several rules match, a rule without wildcards wins over every wildcard rule and
	// every regex rule; otherwise the rule with the longest pattern wins, counting a plain
	// rule's length without '*' and a regex rule's full source. Remaining ties are broken
	// deterministically, so the outcome does not depend on map iteration order.
	// Examples:
	// "/old":              "/new",
	// "/api/*":            "/$1",
	// "/js/*":             "/public/javascripts/$1",
	// "/users/*/orders/*": "/user/$1/order/$2",
	Rewrite map[string]string

	// RegexRewrite defines rewrite rules using regexp.Rexexp with captures
	// Every capture group in the values can be retrieved by index e.g. $1, $2 and so on.
	// Every regex rule counts as a wildcard rule, so a plain rule without wildcards wins over
	// any regex rule. Among regex rules, and between regex rules and plain wildcard rules, the
	// rule with the longest pattern text wins: a regex counts its full source, a plain rule its
	// length without '*'. For example, for the request "/api/users", "^/api/users.*$" wins over
	// "^/api/users$". Remaining ties are broken deterministically, so the outcome does not
	// depend on map iteration order. Two regex rules with identical source text and different
	// options (for example Longest()) are not distinguished by the ordering; only their
	// targets break the tie.
	// Example:
	// "^/old/[0.9]+/":     "/new",
	// "^/api/.+?/(.*)":    "/v2/$1",
	RegexRewrite map[*regexp.Regexp]string

	// Context key to store selected ProxyTarget into context.
	// Optional. Default value "target".
	ContextKey string

	// To customize the transport to remote.
	// Examples: If custom TLS certificates are required.
	Transport http.RoundTripper

	// ModifyResponse defines function to modify response from ProxyTarget.
	ModifyResponse func(*http.Response) error
}

// ProxyTarget defines the upstream target.
type ProxyTarget struct {
	Name string
	URL  *url.URL
	Meta map[string]any
}

// ProxyBalancer defines an interface to implement a load balancing technique.
type ProxyBalancer interface {
	AddTarget(target *ProxyTarget) bool
	RemoveTarget(targetName string) bool
	Next(c *echo.Context) (*ProxyTarget, error)
}

type commonBalancer struct {
	targets []*ProxyTarget
	mutex   sync.Mutex
}

// RandomBalancer implements a random load balancing technique.
type randomBalancer struct {
	commonBalancer
	random *rand.Rand
}

// RoundRobinBalancer implements a round-robin load balancing technique.
type roundRobinBalancer struct {
	commonBalancer
	// tracking the index on `targets` slice for the next `*ProxyTarget` to be used
	i int
}

// DefaultProxyConfig is the default Proxy middleware config.
var DefaultProxyConfig = ProxyConfig{
	Skipper:    DefaultSkipper,
	ContextKey: "target",
}

// NewRandomBalancer returns a random proxy balancer.
func NewRandomBalancer(targets []*ProxyTarget) ProxyBalancer {
	b := randomBalancer{}
	b.targets = targets
	// G404 (CWE-338): Use of weak random number generator (math/rand or math/rand/v2 instead of crypto/rand)
	// this random is used to select next target. I can not think of reason this must be cryptographically safe. If you can - please open PR.
	b.random = rand.New(rand.NewSource(int64(time.Now().Nanosecond()))) // #nosec G404
	return &b
}

// NewRoundRobinBalancer returns a round-robin proxy balancer.
func NewRoundRobinBalancer(targets []*ProxyTarget) ProxyBalancer {
	b := roundRobinBalancer{}
	b.targets = targets
	return &b
}

// AddTarget adds an upstream target to the list and returns `true`.
//
// However, if a target with the same name already exists then the operation is aborted returning `false`.
func (b *commonBalancer) AddTarget(target *ProxyTarget) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	for _, t := range b.targets {
		if t.Name == target.Name {
			return false
		}
	}
	b.targets = append(b.targets, target)
	return true
}

// RemoveTarget removes an upstream target from the list by name.
//
// Returns `true` on success, `false` if no target with the name is found.
func (b *commonBalancer) RemoveTarget(name string) bool {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	for i, t := range b.targets {
		if t.Name == name {
			b.targets = append(b.targets[:i], b.targets[i+1:]...)
			return true
		}
	}
	return false
}

// Next randomly returns an upstream target.
//
// Note: `nil` is returned in case upstream target list is empty.
func (b *randomBalancer) Next(c *echo.Context) (*ProxyTarget, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if len(b.targets) == 0 {
		return nil, nil
	} else if len(b.targets) == 1 {
		return b.targets[0], nil
	}
	return b.targets[b.random.Intn(len(b.targets))], nil
}

// Next returns an upstream target using round-robin technique. In the case
// where a previously failed request is being retried, the round-robin
// balancer will attempt to use the next target relative to the original
// request. If the list of targets held by the balancer is modified while a
// failed request is being retried, it is possible that the balancer will
// return the original failed target.
//
// Note: `nil` is returned in case upstream target list is empty.
func (b *roundRobinBalancer) Next(c *echo.Context) (*ProxyTarget, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if len(b.targets) == 0 {
		return nil, nil
	} else if len(b.targets) == 1 {
		return b.targets[0], nil
	}

	var i int
	const lastIdxKey = "_round_robin_last_index"
	// This request is a retry, start from the index of the previous
	// target to ensure we don't attempt to retry the request with
	// the same failed target
	if c.Get(lastIdxKey) != nil {
		i = c.Get(lastIdxKey).(int)
		i++
		if i >= len(b.targets) {
			i = 0
		}
	} else {
		// This is a first time request, use the global index
		if b.i >= len(b.targets) {
			b.i = 0
		}
		i = b.i
		b.i++
	}
	c.Set(lastIdxKey, i)
	return b.targets[i], nil
}

// Proxy returns a Proxy middleware.
//
// Proxy middleware forwards the request to upstream server using a configured load balancing technique.
// The unvalidated Forwarded header is removed; use the sanitized X-Real-IP and
// X-Forwarded-Proto headers, with Echo's extractors configured for trusted proxies.
func Proxy(balancer ProxyBalancer) echo.MiddlewareFunc {
	c := DefaultProxyConfig
	c.Balancer = balancer
	return ProxyWithConfig(c)
}

// ProxyWithConfig returns a Proxy middleware or panics if configuration is invalid.
//
// Proxy middleware forwards the request to upstream server using a configured load balancing technique.
func ProxyWithConfig(config ProxyConfig) echo.MiddlewareFunc {
	return toMiddlewareOrPanic(config)
}

// ToMiddleware converts ProxyConfig to middleware or returns an error for invalid configuration
func (config ProxyConfig) ToMiddleware() (echo.MiddlewareFunc, error) {
	if config.Skipper == nil {
		config.Skipper = DefaultProxyConfig.Skipper
	}
	if config.ContextKey == "" {
		config.ContextKey = DefaultProxyConfig.ContextKey
	}
	if config.Balancer == nil {
		return nil, errors.New("echo proxy middleware requires balancer")
	}
	if config.RetryFilter == nil {
		config.RetryFilter = func(c *echo.Context, e error) bool {
			if httpErr, ok := e.(*echo.HTTPError); ok {
				return httpErr.Code == http.StatusBadGateway
			}
			return false
		}
	}
	if config.ErrorHandler == nil {
		config.ErrorHandler = func(c *echo.Context, err error) error {
			return err
		}
	}

	var rewriteRules []rewriteRule
	if config.Rewrite != nil || config.RegexRewrite != nil {
		rewriteRules = orderedRewriteRules(append(plainRewriteRules(config.Rewrite), regexRewriteRules(config.RegexRewrite)...))
	}

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) (err error) {
			if config.Skipper(c) {
				return next(c)
			}

			req := c.Request()
			res := c.Response()
			// After routing, a "." or ".." segment (also encoded, as %2e) would be resolved later, by a rewrite or by the
			// upstream, into a path the router never matched, bypassing route and group middleware such as
			// authentication (GHSA-w5j2-g3fc-pwr6). Before routing (Echo#Pre) there is nothing to bypass.
			routed := isRouted(c)
			if routed && hasDotSegment(req.URL.Path) {
				return config.ErrorHandler(c, echo.ErrBadRequest)
			}
			if err := rewriteURL(rewriteRules, req, routed); err != nil {
				return config.ErrorHandler(c, err)
			}

			// Always overwrite X-Real-IP. Without Echo#IPExtractor, c.RealIP() is the address of the direct peer, so a
			// client cannot spoof the IP seen by the upstream. Configure Echo#IPExtractor to trust headers set by proxies.
			clientIP := c.RealIP()
			req.Header.Set(echo.HeaderXRealIP, clientIP)
			// Always overwrite X-Forwarded-Proto. c.Scheme() uses an incoming X-Forwarded-Proto header only when it comes
			// from a trusted address (see Echo#SchemeExtractor), so clients cannot spoof the scheme seen by the upstream.
			// Remove the other scheme headers: X-Forwarded-Proto carries the scheme, and some upstreams (e.g. Rack) would
			// otherwise trust a client-supplied X-Forwarded-Ssl.
			scheme := c.Scheme()
			req.Header.Set(echo.HeaderXForwardedProto, scheme)
			req.Header.Del(echo.HeaderXForwardedSsl)
			req.Header.Del(echo.HeaderXForwardedProtocol)
			req.Header.Del(echo.HeaderXUrlScheme)
			// Do not forward an unvalidated parallel source of client identity and scheme.
			req.Header.Del("Forwarded")

			retries := config.RetryCount
			var incomingBody *proxyRetryBody
			if retries > 0 && req.Body != nil && req.Body != http.NoBody {
				incomingBody = &proxyRetryBody{ReadCloser: req.Body}
				req.Body = incomingBody
			}
			forwardedReplayableBodies := make(map[*proxyRetryBody]struct{})
			for {
				tgt, err := config.Balancer.Next(c)
				if err != nil {
					return config.ErrorHandler(c, err)
				}
				if tgt == nil || tgt.URL == nil {
					return config.ErrorHandler(c, echo.NewHTTPError(http.StatusBadGateway, "no proxy target available"))
				}

				c.Set(config.ContextKey, tgt)

				//If retrying a failed request, clear any previous errors from
				//context here so that balancers have the option to check for
				//errors that occurred using previous target
				if retries < config.RetryCount {
					c.Set("_error", nil)
				}

				// This is needed for ProxyConfig.ModifyResponse and/or ProxyConfig.Transport to be able to process the Request
				// that Balancer may have replaced with c.SetRequest.
				req = c.Request()
				// Clones may retain a previously forwarded body. Only the incoming
				// body and copies reopened through GetBody can be replayed this way.
				// The selected request controls replay through its current GetBody.
				body, _ := req.Body.(*proxyRetryBody)
				_, sent := forwardedReplayableBodies[body]
				replaying := sent && req.GetBody != nil && req.ContentLength != 0
				if replaying {
					body, bodyErr := req.GetBody()
					if bodyErr != nil {
						return config.ErrorHandler(c, bodyErr)
					}
					req.Body = body
				}
				var forwardedBody *proxyRetryBody
				if config.RetryCount > 0 && req.Body != nil && req.Body != http.NoBody {
					forwardedBody, _ = req.Body.(*proxyRetryBody)
					if forwardedBody == nil {
						forwardedBody = &proxyRetryBody{ReadCloser: req.Body}
						req.Body = forwardedBody
						if req.ContentLength == 0 {
							// An omitted body can still be sent by a later selection.
							defer forwardedBody.Close()
						}
					}
					// ReverseProxy drops the body completely when ContentLength is zero.
					if req.ContentLength != 0 && (forwardedBody == incomingBody || replaying) {
						forwardedReplayableBodies[forwardedBody] = struct{}{}
					}
				}

				// ReverseProxy validates upgrades and closes both sides when a tunnel ends.
				func() {
					// The server owns the incoming body; the proxy owns reconstructed and balancer-supplied bodies.
					if forwardedBody != nil && forwardedBody != incomingBody && req.ContentLength != 0 {
						defer forwardedBody.Close()
					}
					proxyHTTP(c, tgt, config, clientIP, scheme).ServeHTTP(res, req)
				}()

				err, hasError := c.Get("_error").(error)
				if !hasError {
					return nil
				}

				retry := retries > 0 && config.RetryFilter(c, err)
				if !retry {
					return config.ErrorHandler(c, err)
				}

				retries--
			}
		}
	}, nil
}

type proxyRetryBody struct {
	io.ReadCloser
	closeOnce sync.Once
	closeErr  error
}

func (b *proxyRetryBody) Close() error {
	b.closeOnce.Do(func() {
		b.closeErr = b.ReadCloser.Close()
	})
	return b.closeErr
}

// StatusCodeContextCanceled is a custom HTTP status code for situations
// where a client unexpectedly closed the connection to the server.
// As there is no standard error code for "client closed connection", but
// various well-known HTTP clients and server implement this HTTP code we use
// 499 too instead of the more problematic 5xx, which does not allow to detect this situation
const StatusCodeContextCanceled = 499

func proxyHTTP(c *echo.Context, tgt *ProxyTarget, config ProxyConfig, clientIP, scheme string) http.Handler {
	// The HTTP transport also handles WebSocket upgrades. Normalize WebSocket
	// target schemes on a copy so shared balancer targets remain unchanged.
	targetURL := *tgt.URL
	switch targetURL.Scheme {
	case "ws":
		targetURL.Scheme = "http"
	case "wss":
		targetURL.Scheme = "https"
	}
	proxy := httputil.NewSingleHostReverseProxy(&targetURL)
	isWebSocket := c.IsWebSocket()
	proxy.ErrorHandler = func(resp http.ResponseWriter, req *http.Request, err error) {
		desc := tgt.URL.String()
		if tgt.Name != "" {
			desc = fmt.Sprintf("%s(%s)", tgt.Name, tgt.URL.String())
		}
		// If the client canceled the request (usually by closing the connection), we can report a
		// client error (4xx) instead of a server error (5xx) to correctly identify the situation.
		// The Go standard library (at of late 2020) wraps the exported, standard
		// context. Canceled error with unexported garbage value requiring a substring check, see
		// https://github.com/golang/go/blob/6965b01ea248cabb70c3749fd218b36089a21efb/src/net/net.go#L416-L430
		// From Caddy https://github.com/caddyserver/caddy/blob/afa778ae05503f563af0d1015cdf7e5e78b1eeec/modules/caddyhttp/reverseproxy/reverseproxy.go#L1352
		if errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "operation was canceled") {
			httpError := echo.NewHTTPError(StatusCodeContextCanceled, "client closed connection").Wrap(err)
			c.Set("_error", httpError)
		} else if errors.Is(err, echo.ErrStatusRequestEntityTooLarge) {
			// Reading the request body failed, because BodyLimit or Decompress stopped it. The target is not at fault.
			c.Set("_error", echo.ErrStatusRequestEntityTooLarge.Wrap(err))
		} else {
			httpError := echo.NewHTTPError(
				http.StatusBadGateway,
				"remote server unreachable, could not proxy request",
			).Wrap(fmt.Errorf("server: %s, err: %w", desc, err))
			c.Set("_error", httpError)
		}
	}
	transport := config.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	// ReverseProxy removes headers named by Connection after its Director runs.
	// Restore the derived identity and scheme at the transport boundary so a
	// client cannot suppress them with Connection: X-Real-IP or
	// Connection: X-Forwarded-Proto, including on WebSocket upgrades.
	proxy.Transport = proxyClientIPTransport{transport: transport, clientIP: clientIP, scheme: scheme}
	proxy.ModifyResponse = func(response *http.Response) error {
		if config.ModifyResponse != nil {
			if err := config.ModifyResponse(response); err != nil {
				return err
			}
		}
		if isWebSocket && response.StatusCode == http.StatusSwitchingProtocols {
			if body, ok := response.Body.(io.ReadWriteCloser); ok {
				// Hide backend CloseWrite after the user's hook, so a client EOF
				// closes the tunnel even when the upstream ignores half-close.
				response.Body = struct{ io.ReadWriteCloser }{body}
			}
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebSocket {
			w = proxyUpgradeResponseWriter{w}
		}
		proxy.ServeHTTP(w, r)
	})
}

type proxyClientIPTransport struct {
	transport http.RoundTripper
	clientIP  string
	scheme    string
}

func (t proxyClientIPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(echo.HeaderXRealIP, t.clientIP)
	req.Header.Set(echo.HeaderXForwardedProto, t.scheme)
	return t.transport.RoundTrip(req)
}

type proxyUpgradeResponseWriter struct {
	http.ResponseWriter
}

func (w proxyUpgradeResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w proxyUpgradeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	// WebSocket does not support TCP half-close. Hide CloseWrite so ReverseProxy
	// closes both connections when either direction reaches EOF, rather than
	// waiting indefinitely for an idle peer to close its other half.
	return struct{ net.Conn }{conn}, rw, nil
}
