// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
)

// Skipper defines a function to skip middleware. Returning true skips processing the middleware.
type Skipper func(c *echo.Context) bool

// BeforeFunc defines a function which is executed just before the middleware.
type BeforeFunc func(c *echo.Context)

func captureTokens(pattern *regexp.Regexp, input string) *strings.Replacer {
	groups := pattern.FindAllStringSubmatch(input, -1)
	if groups == nil {
		return nil
	}
	values := groups[0][1:]
	replace := make([]string, 2*len(values))
	for i, v := range values {
		j := 2 * i
		replace[j] = "$" + strconv.Itoa(i+1)
		replace[j+1] = v
	}
	return strings.NewReplacer(replace...)
}

func rewriteRulesRegex(rewrite map[string]string) map[*regexp.Regexp]string {
	// Initialize
	rulesRegex := map[*regexp.Regexp]string{}
	for k, v := range rewrite {
		k = regexp.QuoteMeta(k)
		k = strings.ReplaceAll(k, `\*`, "(.*?)")
		if strings.HasPrefix(k, `\^`) {
			k = strings.ReplaceAll(k, `\^`, "^")
		}
		k = k + "$"
		rulesRegex[regexp.MustCompile(k)] = v
	}
	return rulesRegex
}

// rewriteRule is a single compiled rewrite rule: the pattern to match and the target to rewrite to.
type rewriteRule struct {
	re *regexp.Regexp
	to string
}

// orderedRewriteRules compiles a set of rewrite rules into their evaluation order: the longest pattern
// (most specific) first, with the pattern string as the tie-breaker. The order has to be deterministic,
// as ranging over the rules map directly would evaluate the rules in a random order and overlapping
// rules could then rewrite identical requests to different paths.
func orderedRewriteRules(rules map[*regexp.Regexp]string) []rewriteRule {
	ordered := make([]rewriteRule, 0, len(rules))
	for re, to := range rules {
		ordered = append(ordered, rewriteRule{re: re, to: to})
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].re.String(), ordered[j].re.String()
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	return ordered
}

// rewriteURL rewrites req.URL with the first matching rule in the given order (see orderedRewriteRules).
//
// With routed set (the router has already chosen a route), the target is applied as a literal path and query
// instead of being resolved with req.URL.Parse, and a target with a "." or ".." segment or a leading "//" is rejected.
// Resolving those after routing would move the request to a path that the router never matched, for example from an
// unprotected /api/* route to a protected /api/admin group (GHSA-w5j2-g3fc-pwr6).
func rewriteURL(rewriteRules []rewriteRule, req *http.Request, routed bool) error {
	if len(rewriteRules) == 0 {
		return nil
	}

	// Depending how HTTP request is sent RequestURI could contain Scheme://Host/path or be just /path.
	// We only want to use path part for rewriting and therefore trim prefix if it exists
	rawURI := req.RequestURI
	if rawURI != "" && rawURI[0] != '/' {
		prefix := ""
		if req.URL.Scheme != "" {
			prefix = req.URL.Scheme + "://"
		}
		if req.URL.Host != "" {
			prefix += req.URL.Host // host or host:port
		}
		if prefix != "" {
			rawURI = strings.TrimPrefix(rawURI, prefix)
		}
	}

	for _, rule := range rewriteRules {
		if replacer := captureTokens(rule.re, rawURI); replacer != nil {
			if routed {
				return setRewriteTargetLiterally(req, replacer.Replace(rule.to))
			}
			url, err := req.URL.Parse(replacer.Replace(rule.to))
			if err != nil {
				return err
			}
			req.URL = url

			return nil // rewrite only once
		}
	}
	return nil
}

// setRewriteTargetLiterally sets the path and query of req.URL to target without resolving it.
func setRewriteTargetLiterally(req *http.Request, target string) error {
	target, _, _ = strings.Cut(target, "#") // a fragment is never sent, as with req.URL.Parse
	rawPath, rawQuery, _ := strings.Cut(target, "?")
	decoded, err := url.PathUnescape(rawPath)
	if err != nil || !strings.HasPrefix(decoded, "/") || strings.HasPrefix(decoded, "//") || hasDotSegment(decoded) {
		return echo.ErrBadRequest
	}
	u := *req.URL
	u.Path = decoded
	u.RawPath = ""
	if u.EscapedPath() != rawPath {
		u.RawPath = rawPath // EscapedPath uses RawPath only when it is a valid encoding of Path
	}
	u.RawQuery = rawQuery
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	req.URL = &u
	return nil
}

// hasDotSegment reports whether decoded URL path p has a "." or ".." segment.
func hasDotSegment(p string) bool {
	for segment := range strings.SplitSeq(p, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

// isRouted reports whether the router has already chosen a route for c. A router miss sets the not-found route.
func isRouted(c *echo.Context) bool {
	ri := c.RouteInfo()
	return ri.Method != "" || ri.Name != ""
}

// DefaultSkipper returns false which processes the middleware.
func DefaultSkipper(c *echo.Context) bool {
	return false
}

func toMiddlewareOrPanic(config echo.MiddlewareConfigurator) echo.MiddlewareFunc {
	mw, err := config.ToMiddleware()
	if err != nil {
		panic(err)
	}
	return mw
}
