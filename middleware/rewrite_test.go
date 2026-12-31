// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
)

func TestRewriteAfterRouting(t *testing.T) {
	e := echo.New()
	// middlewares added with `Use()` are executed after routing is done and do not affect which route handler is matched
	e.Use(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"/old":              "/new",
			"/api/*":            "/$1",
			"/js/*":             "/public/javascripts/$1",
			"/users/*/orders/*": "/user/$1/order/$2",
		},
	}))
	e.GET("/public/*", func(c *echo.Context) error {
		return c.String(http.StatusOK, c.Param("*"))
	})
	e.GET("/*", func(c *echo.Context) error {
		return c.String(http.StatusOK, c.Param("*"))
	})

	var testCases = []struct {
		whenPath             string
		expectRoutePath      string
		expectRequestPath    string
		expectRequestRawPath string
	}{
		{
			whenPath:             "/api/users",
			expectRoutePath:      "api/users",
			expectRequestPath:    "/users",
			expectRequestRawPath: "",
		},
		{
			whenPath:             "/js/main.js",
			expectRoutePath:      "js/main.js",
			expectRequestPath:    "/public/javascripts/main.js",
			expectRequestRawPath: "",
		},
		{
			whenPath:             "/users/jack/orders/1",
			expectRoutePath:      "users/jack/orders/1",
			expectRequestPath:    "/user/jack/order/1",
			expectRequestRawPath: "",
		},
		{ // no rewrite rule matched. already encoded URL should not be double encoded or changed in any way
			whenPath:             "/user/jill/order/T%2FcO4lW%2Ft%2FVp%2F",
			expectRoutePath:      "user/jill/order/T%2FcO4lW%2Ft%2FVp%2F",
			expectRequestPath:    "/user/jill/order/T/cO4lW/t/Vp/", // this is equal to `url.Parse(tc.whenPath)` result
			expectRequestRawPath: "/user/jill/order/T%2FcO4lW%2Ft%2FVp%2F",
		},
		{ // just rewrite but do not touch encoding. already encoded URL should not be double encoded
			whenPath:             "/users/jill/orders/T%2FcO4lW%2Ft%2FVp%2F",
			expectRoutePath:      "users/jill/orders/T%2FcO4lW%2Ft%2FVp%2F",
			expectRequestPath:    "/user/jill/order/T/cO4lW/t/Vp/", // this is equal to `url.Parse(tc.whenPath)` result
			expectRequestRawPath: "/user/jill/order/T%2FcO4lW%2Ft%2FVp%2F",
		},
		{ // ` ` (space) is encoded by httpClient to `%20` when doing request to Echo. `%20` should not be double escaped or changed in any way when rewriting request
			whenPath:             "/api/new users",
			expectRoutePath:      "api/new users",
			expectRequestPath:    "/new users",
			expectRequestRawPath: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.whenPath, func(t *testing.T) {
			target, _ := url.Parse(tc.whenPath)
			req := httptest.NewRequest(http.MethodGet, target.String(), nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, tc.expectRoutePath, rec.Body.String())
			assert.Equal(t, tc.expectRequestPath, req.URL.Path)
			assert.Equal(t, tc.expectRequestRawPath, req.URL.RawPath)
		})
	}
}

func TestRewriteWithConfigKeepsSharedRegexRulesIsolated(t *testing.T) {
	shared := map[*regexp.Regexp]string{
		regexp.MustCompile("^/common$"): "/new",
	}
	e := echo.New()
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules:      map[string]string{"/one": "/new"},
		RegexRules: shared,
	}))
	e.GET("/new", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})

	_ = RewriteWithConfig(RewriteConfig{
		Rules:      map[string]string{"/two": "/new"},
		RegexRules: shared,
	})

	for _, test := range []struct {
		path string
		code int
	}{
		{"/common", http.StatusOK},
		{"/one", http.StatusOK},
		{"/two", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, test.path, nil))
		assert.Equal(t, test.code, rec.Code, test.path)
	}
	assert.Len(t, shared, 1)
}

func TestMustRewriteWithConfig_emptyRulesPanics(t *testing.T) {
	assert.Panics(t, func() {
		RewriteWithConfig(RewriteConfig{})
	})
}

func TestMustRewriteWithConfig_skipper(t *testing.T) {
	var testCases = []struct {
		name         string
		givenSkipper func(c *echo.Context) bool
		whenURL      string
		expectURL    string
		expectStatus int
	}{
		{
			name:         "not skipped",
			whenURL:      "/old",
			expectURL:    "/new",
			expectStatus: http.StatusOK,
		},
		{
			name: "skipped",
			givenSkipper: func(c *echo.Context) bool {
				return true
			},
			whenURL:      "/old",
			expectURL:    "/old",
			expectStatus: http.StatusNotFound,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()

			e.Pre(RewriteWithConfig(
				RewriteConfig{
					Skipper: tc.givenSkipper,
					Rules:   map[string]string{"/old": "/new"}},
			))

			e.GET("/new", func(c *echo.Context) error {
				return c.NoContent(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, tc.whenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectURL, req.URL.EscapedPath())
			assert.Equal(t, tc.expectStatus, rec.Code)
		})
	}
}

// Issue #1086
func TestEchoRewritePreMiddleware(t *testing.T) {
	e := echo.New()

	// Rewrite old url to new one
	// middlewares added with `Pre()` are executed before routing is done and therefore change which handler matches
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{"/old": "/new"}}),
	)

	// Route
	e.Add(http.MethodGet, "/new", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/old", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, "/new", req.URL.EscapedPath())
	assert.Equal(t, http.StatusOK, rec.Code)
}

// Issue #1143
func TestRewriteWithConfigPreMiddleware_Issue1143(t *testing.T) {
	e := echo.New()

	// middlewares added with `Pre()` are executed before routing is done and therefore change which handler matches
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"/api/*/mgmt/proj/*/agt": "/api/$1/hosts/$2",
			"/api/*/mgmt/proj":       "/api/$1/eng",
		},
	}))

	e.Add(http.MethodGet, "/api/:version/hosts/:name", func(c *echo.Context) error {
		return c.String(http.StatusOK, "hosts")
	})
	e.Add(http.MethodGet, "/api/:version/eng", func(c *echo.Context) error {
		return c.String(http.StatusOK, "eng")
	})

	for range 100 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/mgmt/proj/test/agt", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, "/api/v1/hosts/test", req.URL.EscapedPath())
		assert.Equal(t, http.StatusOK, rec.Code)

		defer rec.Result().Body.Close()
		bodyBytes, _ := io.ReadAll(rec.Result().Body)
		assert.Equal(t, "hosts", string(bodyBytes))
	}
}

// Issue #1573
func TestEchoRewriteWithCaret(t *testing.T) {
	e := echo.New()

	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"^/abc/*": "/v1/abc/$1",
		},
	}))

	rec := httptest.NewRecorder()

	var req *http.Request

	req = httptest.NewRequest(http.MethodGet, "/abc/test", nil)
	e.ServeHTTP(rec, req)
	assert.Equal(t, "/v1/abc/test", req.URL.Path)

	req = httptest.NewRequest(http.MethodGet, "/v1/abc/test", nil)
	e.ServeHTTP(rec, req)
	assert.Equal(t, "/v1/abc/test", req.URL.Path)

	req = httptest.NewRequest(http.MethodGet, "/v2/abc/test", nil)
	e.ServeHTTP(rec, req)
	assert.Equal(t, "/v2/abc/test", req.URL.Path)
}

// Verify regex used with rewrite
func TestEchoRewriteWithRegexRules(t *testing.T) {
	e := echo.New()

	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"^/a/*":     "/v1/$1",
			"^/b/*/c/*": "/v2/$2/$1",
			"^/c/*/*":   "/v3/$2",
		},
		RegexRules: map[*regexp.Regexp]string{
			regexp.MustCompile("^/x/.+?/(.*)"):   "/v4/$1",
			regexp.MustCompile("^/y/(.+?)/(.*)"): "/v5/$2/$1",
			regexp.MustCompile("^/api/users$"):   "/exact-regex",
			regexp.MustCompile("^/api/users.*$"): "/longer-regex",
		},
	}))

	var rec *httptest.ResponseRecorder
	var req *http.Request

	testCases := []struct {
		requestPath string
		expectPath  string
	}{
		{"/unmatched", "/unmatched"},
		{"/a/test", "/v1/test"},
		{"/b/foo/c/bar/baz", "/v2/bar/baz/foo"},
		{"/c/ignore/test", "/v3/test"},
		{"/c/ignore1/test/this", "/v3/test/this"},
		{"/x/ignore/test", "/v4/test"},
		{"/y/foo/bar", "/v5/bar/foo"},
		// every regex rule counts as a wildcard rule, so the longer source wins
		{"/api/users", "/longer-regex"},
	}

	for _, tc := range testCases {
		t.Run(tc.requestPath, func(t *testing.T) {
			req = httptest.NewRequest(http.MethodGet, tc.requestPath, nil)
			rec = httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, tc.expectPath, req.URL.EscapedPath())
		})
	}
}

// Ensure correct escaping as defined in replacement (issue #1798)
func TestEchoRewriteReplacementEscaping(t *testing.T) {
	e := echo.New()

	// NOTE: these are incorrect regexps as they do not factor in that URI we are replacing could contain ? (query) and # (fragment) parts
	// so in reality they append query and fragment part as `$1` matches everything after that prefix
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"^/a/*": "/$1?query=param",
			"^/b/*": "/$1;part#one",
		},
		RegexRules: map[*regexp.Regexp]string{
			regexp.MustCompile("^/x/(.*)"): "/$1?query=param",
			regexp.MustCompile("^/y/(.*)"): "/$1;part#one",
			regexp.MustCompile("^/z/(.*)"): "/$1?test=1#escaped%20test",
		},
	}))

	var rec *httptest.ResponseRecorder
	var req *http.Request

	testCases := []struct {
		requestPath string
		expect      string
	}{
		{"/unmatched", "/unmatched"},
		{"/a/test", "/test?query=param"},
		{"/b/foo/bar", "/foo/bar;part#one"},
		{"/x/test", "/test?query=param"},
		{"/y/foo/bar", "/foo/bar;part#one"},
		{"/z/foo/b%20ar", "/foo/b%20ar?test=1#escaped%20test"},
		{"/z/foo/b%20ar?nope=1#yes", "/foo/b%20ar?nope=1#yes?test=1%23escaped%20test"}, // example of appending
	}

	for _, tc := range testCases {
		t.Run(tc.requestPath, func(t *testing.T) {
			req = httptest.NewRequest(http.MethodGet, tc.requestPath, nil)
			rec = httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, tc.expect, req.URL.String())
		})
	}
}

// A query string must not stop a rule for the path from matching, make it match by accident, or get lost.
func TestRewriteRulesKeepQueryString(t *testing.T) {
	rules := map[string]string{
		"/old":            "/new",
		"/target-query":   "/new?a=1",
		"/files/*/raw":    "/raw/$1",
		"/drop-query*":    "/dropped",
		"/search?q=old":   "/search?q=new",
		"/api/*":          "/$1",
		"/api/v1/version": "/version",
	}
	testCases := []struct {
		name        string
		requestPath string
		expect      string
	}{
		{"exact rule without query", "/old", "/new"},
		{"exact rule", "/old?page=2", "/new?page=2"},
		{"query is not decoded", "/old?q=a%26b+c&q=%2F", "/new?q=a%26b+c&q=%2F"},
		{"query of the target comes first", "/target-query?b=2", "/new?a=1&b=2"},
		{"wildcard before the end of the rule", "/files/a%20b/raw?page=2", "/raw/a%20b?page=2"},
		{"wildcard at the end of the rule", "/api/users?page=2", "/users?page=2"},
		{"exact rule wins over wildcard rule", "/api/v1/version?page=2", "/version?page=2"},
		{"wildcard at the end captures the query", "/drop-query?page=2", "/dropped"},
		{"rule text in the query only", "/login?next=/old", "/login?next=/old"},
		{"rule with a query", "/search?q=old", "/search?q=new"},
		{"rule with another query", "/search?q=other", "/search?q=other"},
		{"no rule matches the path", "/older?page=2", "/older?page=2"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			for _, register := range []string{"Pre", "Use"} {
				e := echo.New()
				if register == "Pre" {
					e.Pre(Rewrite(rules))
				} else {
					e.Use(Rewrite(rules))
				}
				var got string
				e.GET("/*", func(c *echo.Context) error {
					got = c.Request().URL.String()
					return c.NoContent(http.StatusOK)
				})

				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.requestPath, nil))

				assert.Equal(t, http.StatusOK, rec.Code, register)
				assert.Equal(t, tc.expect, got, register)
			}
		})
	}
}

// A target without a path keeps the path and the query of the request, and the query must not be added twice.
func TestRewriteTargetWithoutPathKeepsQueryOnce(t *testing.T) {
	for _, target := range []string{"", "#frag"} {
		e := echo.New()
		e.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				c.Request().URL.RawQuery += "&added=1" // a change made by an earlier middleware is kept too
				return next(c)
			}
		})
		e.Pre(Rewrite(map[string]string{"/old": target}))
		var path, query string
		e.GET("/*", func(c *echo.Context) error {
			path, query = c.Request().URL.Path, c.Request().URL.RawQuery
			return c.NoContent(http.StatusOK)
		})

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/old?tag=a&tag=b", nil))

		assert.Equal(t, http.StatusOK, rec.Code, target)
		assert.Equal(t, "/old", path, target)
		assert.Equal(t, "tag=a&tag=b&added=1", query, target)
	}
}

// TestRewriteOverlappingRulesDeterministicOrder asserts that when several rules match the same
// request, the most specific rule always wins, on every request. Before the rules were evaluated
// in a fixed order, ranging over the rules map made identical requests rewrite to different paths
// at random (see #3267). The /api/users case is the regression case for ordering by the compiled
// pattern: "/api/*" and "/api/users" compile to patterns of equal length, so the configured
// pattern has to decide, and the exact rule must win over the wildcard. The /api/users/a/b case
// pins the longest-literal rule: "/api/users/*/*" must beat "/api/*" even though it has more
// wildcards, because its literal part is longer.
func TestRewriteOverlappingRulesDeterministicOrder(t *testing.T) {
	e := echo.New()
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"/api/*":         "/wild/$1",
			"/api/users":     "/exact-users",
			"/api/v1/*":      "/v2/$1",
			"/api/users/*/*": "/users/$1/$2",
		},
	}))
	e.GET("/*", func(c *echo.Context) error {
		return c.String(http.StatusOK, "ok")
	})

	for i := 0; i < 200; i++ {
		for path, expected := range map[string]string{
			"/api/users":     "/exact-users",
			"/api/v1/users":  "/v2/users",
			"/api/other":     "/wild/other",
			"/api/users/a/b": "/users/a/b",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, expected, req.URL.Path)
		}
	}
}

// TestRewriteIdenticalRegexPatternsDeterministicOrder asserts that two distinct RegexRules
// entries with identical patterns but different targets still resolve deterministically: the
// lexicographically smaller target wins on every request. The middleware is built fresh for
// every trial, so the test exercises the ordering across map traversals instead of reusing one
// prebuilt rule slice, which would pass about half the time with the tie-break removed.
func TestRewriteIdenticalRegexPatternsDeterministicOrder(t *testing.T) {
	for i := 0; i < 200; i++ {
		e := echo.New()
		e.Pre(RewriteWithConfig(RewriteConfig{
			RegexRules: map[*regexp.Regexp]string{
				regexp.MustCompile("^/api/users$"): "/z-target",
				regexp.MustCompile("^/api/users$"): "/a-target",
			},
		}))
		e.GET("/*", func(c *echo.Context) error {
			return c.String(http.StatusOK, "ok")
		})

		req := httptest.NewRequest(http.MethodGet, "/api/users", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, "/a-target", req.URL.Path)
	}
}

// TestRewriteMixedPlainAndRegexRulesDeterministicOrder pins the rule ordering to one total
// order across plain and regex rules. The plain exact rule "/abc", the plain wildcard rule
// "/xxxxxxx*" and the regex "^/abc$" form a cycle under a per-kind comparison (exact <
// wildcard by wildcard count, wildcard < regex by length, regex < exact by length), so with
// more than 12 rules the winner for "/abc" used to change from one middleware construction to
// the next. Thirteen rules in total, a fresh middleware per trial, and the same rules through
// Proxy must all resolve "/abc" to the exact rule every time.
func TestRewriteMixedPlainAndRegexRulesDeterministicOrder(t *testing.T) {
	plainRules := map[string]string{
		"/abc":      "/exact-abc",
		"/xxxxxxx*": "/wild-x",
		"/u0":       "/u0-target",
		"/u1":       "/u1-target",
		"/u2":       "/u2-target",
		"/u3":       "/u3-target",
		"/u4":       "/u4-target",
		"/u5":       "/u5-target",
		"/u6":       "/u6-target",
		"/u7":       "/u7-target",
		"/u8":       "/u8-target",
		"/u9":       "/u9-target",
	}
	regexRules := map[*regexp.Regexp]string{
		regexp.MustCompile("^/abc$"): "/regex-abc",
	}

	receivedRequestURI := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRequestURI <- r.RequestURI
	}))
	defer upstream.Close()
	serverURL, _ := url.Parse(upstream.URL)
	rrb := NewRoundRobinBalancer([]*ProxyTarget{{Name: "upstream", URL: serverURL}})

	for i := 0; i < 200; i++ {
		e := echo.New()
		e.Pre(RewriteWithConfig(RewriteConfig{
			Rules:      plainRules,
			RegexRules: regexRules,
		}))
		e.GET("/*", func(c *echo.Context) error {
			return c.String(http.StatusOK, "ok")
		})

		for path, expected := range map[string]string{
			"/abc":        "/exact-abc",
			"/xxxxxxxZZZ": "/wild-x",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, expected, req.URL.Path)
		}

		p := echo.New()
		p.Use(ProxyWithConfig(ProxyConfig{
			Balancer:     rrb,
			Rewrite:      plainRules,
			RegexRewrite: regexRules,
		}))
		targetURL, _ := serverURL.Parse("/abc")
		req := httptest.NewRequest(http.MethodGet, targetURL.String(), nil)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "/exact-abc", <-receivedRequestURI)
	}
}
