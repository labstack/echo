// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"errors"
	"regexp"

	"github.com/labstack/echo/v5"
)

// RewriteConfig defines the config for Rewrite middleware.
type RewriteConfig struct {
	// Skipper defines a function to skip middleware.
	Skipper Skipper

	// Rules defines the URL path rewrite rules. The values captured in asterisk can be
	// retrieved by index e.g. $1, $2 and so on.
	// When several rules match, a rule without wildcards wins over every wildcard rule and
	// every regex rule; otherwise the rule with the longest pattern wins, counting a plain
	// rule's length without '*' and a regex rule's full source. Remaining ties are broken
	// deterministically, so the outcome does not depend on map iteration order.
	// An asterisk at the end of a rule also captures the query string. Other rules without a "?" match the
	// path only, and the query string is added to the target.
	// Example:
	// "/old":              "/new",
	// "/api/*":            "/$1",
	// "/js/*":             "/public/javascripts/$1",
	// "/users/*/orders/*": "/user/$1/order/$2",
	// Required.
	Rules map[string]string

	// RegexRules defines the URL path rewrite rules using regexp.Rexexp with captures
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
	// "^/api/.+?/(.*)":     "/v2/$1",
	RegexRules map[*regexp.Regexp]string
}

// Rewrite returns a Rewrite middleware.
//
// Rewrite middleware rewrites the URL path based on the provided rules.
func Rewrite(rules map[string]string) echo.MiddlewareFunc {
	c := RewriteConfig{}
	c.Rules = rules
	return RewriteWithConfig(c)
}

// RewriteWithConfig returns a Rewrite middleware or panics on invalid configuration.
//
// Rewrite middleware rewrites the URL path based on the provided rules.
func RewriteWithConfig(config RewriteConfig) echo.MiddlewareFunc {
	return toMiddlewareOrPanic(config)
}

// ToMiddleware converts RewriteConfig to middleware or returns an error for invalid configuration
func (config RewriteConfig) ToMiddleware() (echo.MiddlewareFunc, error) {
	if config.Skipper == nil {
		config.Skipper = DefaultSkipper
	}
	if config.Rules == nil && config.RegexRules == nil {
		return nil, errors.New("echo rewrite middleware requires url path rewrite rules or regex rules")
	}

	rules := orderedRewriteRules(append(plainRewriteRules(config.Rules), regexRewriteRules(config.RegexRules)...))

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) (err error) {
			if config.Skipper(c) {
				return next(c)
			}

			if err := rewriteURL(rules, c.Request(), isRouted(c)); err != nil {
				return err
			}
			return next(c)
		}
	}, nil
}
