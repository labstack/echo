// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/labstack/echo/v5"
)

// ContextTimeoutConfig defines the config for ContextTimeout middleware.
type ContextTimeoutConfig struct {
	// Skipper defines a function to skip middleware.
	Skipper Skipper

	// ErrorHandler is a function when error arises in middeware execution.
	ErrorHandler func(c *echo.Context, err error) error

	// Timeout configures a timeout for the middleware
	Timeout time.Duration
}

// ContextTimeout returns a middleware which returns error (503 Service Unavailable error) to client
// when underlying method returns context.DeadlineExceeded error.
func ContextTimeout(timeout time.Duration) echo.MiddlewareFunc {
	return ContextTimeoutWithConfig(ContextTimeoutConfig{Timeout: timeout})
}

// ContextTimeoutWithConfig returns a Timeout middleware with config.
func ContextTimeoutWithConfig(config ContextTimeoutConfig) echo.MiddlewareFunc {
	return toMiddlewareOrPanic(config)
}

// ToMiddleware converts Config to middleware.
func (config ContextTimeoutConfig) ToMiddleware() (echo.MiddlewareFunc, error) {
	if config.Timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if config.Skipper == nil {
		config.Skipper = DefaultSkipper
	}
	if config.ErrorHandler == nil {
		config.ErrorHandler = func(c *echo.Context, err error) error {
			if err != nil && errors.Is(err, context.DeadlineExceeded) {
				return echo.ErrServiceUnavailable.Wrap(err)
			}
			return err
		}
	}

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if config.Skipper(c) {
				return next(c)
			}

			req := c.Request()
			timeoutContext, cancel := context.WithTimeout(req.Context(), config.Timeout)
			defer cancel()

			timed := req.WithContext(timeoutContext)
			c.SetRequest(timed)
			defer func() {
				// Parsing consumes the shared body. Preserve the parsed values,
				// active body reader, body length and query from the request that
				// is active now: inner middleware may have replaced it with its own copy.
				current := c.Request()
				if current.Form != nil {
					req.Form, req.PostForm, req.MultipartForm = current.Form, current.PostForm, current.MultipartForm
				} else if req.Form != nil && !sameBody(current.Body, req.Body) {
					// The active request was never parsed and no longer reads the
					// original body, so the original parsed values are stale.
					req.Form, req.PostForm, req.MultipartForm = nil, nil, nil
				}
				if current.URL != nil && req.URL != nil {
					req.URL.RawQuery = current.URL.RawQuery
				}
				req.Body = current.Body
				req.ContentLength = current.ContentLength
				c.SetRequestPreservingQuery(req)
			}()

			if err := next(c); err != nil {
				return config.ErrorHandler(c, err)
			}
			return nil
		}
	}, nil
}

// sameBody reports whether current still refers to the original request body.
// BodyLimit replaces the body with its own wrapper, so unwrap that reader before
// concluding the body content changed.
func sameBody(current, original io.ReadCloser) bool {
	for current != nil {
		if current == original {
			return true
		}
		lr, ok := current.(*limitedReader)
		if !ok {
			return false
		}
		current = lr.reader
	}
	return original == nil
}
