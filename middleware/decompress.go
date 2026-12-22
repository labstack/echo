// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/labstack/echo/v5"
)

// DecompressConfig defines the config for Decompress middleware.
type DecompressConfig struct {
	// Skipper defines a function to skip middleware.
	Skipper Skipper

	// GzipDecompressPool defines an interface to provide the sync.Pool used to create/store Gzip readers
	GzipDecompressPool Decompressor

	// MaxDecompressedSize limits the maximum size of decompressed request body in bytes.
	// If the decompressed body exceeds this limit, the middleware returns HTTP 413 error.
	// This prevents zip bomb attacks where small compressed payloads decompress to huge sizes.
	// Default: 100 * MB (104,857,600 bytes)
	// Set to -1 to disable limits (not recommended in production).
	MaxDecompressedSize int64
}

// GZIPEncoding content-encoding header if set to "gzip", decompress body contents.
const GZIPEncoding string = "gzip"

// Decompressor is used to get the sync.Pool used by the middleware to get Gzip readers
type Decompressor interface {
	gzipDecompressPool() sync.Pool
}

// DefaultGzipDecompressPool is the default implementation of Decompressor interface
type DefaultGzipDecompressPool struct {
}

func (d *DefaultGzipDecompressPool) gzipDecompressPool() sync.Pool {
	return sync.Pool{New: func() any { return new(gzip.Reader) }}
}

// Decompress decompresses request body based if content encoding type is set to "gzip" with default config
//
// SECURITY: By default, this limits decompressed data to 100MB to prevent zip bomb attacks.
// To customize the limit, use DecompressWithConfig. To disable limits (not recommended in production),
// set MaxDecompressedSize to -1.
func Decompress() echo.MiddlewareFunc {
	return DecompressWithConfig(DecompressConfig{})
}

// DecompressWithConfig returns a decompress middleware with config or panics on invalid configuration.
//
// SECURITY: If MaxDecompressedSize is not set (zero value), it defaults to 100MB to prevent
// DoS attacks via zip bombs. Set to -1 to explicitly disable limits if needed for your use case.
func DecompressWithConfig(config DecompressConfig) echo.MiddlewareFunc {
	return toMiddlewareOrPanic(config)
}

// ToMiddleware converts DecompressConfig to middleware or returns an error for invalid configuration
func (config DecompressConfig) ToMiddleware() (echo.MiddlewareFunc, error) {
	if config.MaxDecompressedSize < -1 {
		return nil, errors.New("max decompressed size must be non-negative or -1 to disable limits")
	}
	if config.Skipper == nil {
		config.Skipper = DefaultSkipper
	}
	if config.GzipDecompressPool == nil {
		config.GzipDecompressPool = &DefaultGzipDecompressPool{}
	}
	// Apply secure default for decompression limit
	if config.MaxDecompressedSize == 0 {
		config.MaxDecompressedSize = 100 * MB
	}

	return func(next echo.HandlerFunc) echo.HandlerFunc {
		pool := config.GzipDecompressPool.gzipDecompressPool()

		return func(c *echo.Context) error {
			if config.Skipper(c) {
				return next(c)
			}

			remaining, encoding := cutLastContentEncoding(c.Request().Header.Values(echo.HeaderContentEncoding))
			if !isGzipContentEncoding(encoding) {
				return next(c)
			}

			i := pool.Get()
			gr, ok := i.(*gzip.Reader)
			if !ok || gr == nil {
				if err, isErr := i.(error); isErr {
					return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
				}
				return echo.NewHTTPError(http.StatusInternalServerError, "unexpected type from gzip decompression pool")
			}
			defer pool.Put(gr)

			b := c.Request().Body
			defer b.Close()

			if err := gr.Reset(b); err != nil {
				if err == io.EOF { //ignore if body is empty
					return next(c)
				}
				return err
			}

			// only Close gzip reader if it was set to a proper gzip source otherwise it will panic on close.
			defer gr.Close()

			req := c.Request()
			req.Body = config.limitDecompressed(gr)
			if getBody := req.GetBody; getBody != nil {
				// A replayed body has to match the headers changed below as well.
				req.GetBody = func() (io.ReadCloser, error) {
					return config.replayDecompressed(getBody)
				}
			}
			// The headers describe the compressed body. Without removing them the next reader of the request, for example
			// the upstream of the Proxy middleware, would try to decompress the body again.
			if remaining != "" {
				req.Header.Set(echo.HeaderContentEncoding, remaining)
			} else {
				req.Header.Del(echo.HeaderContentEncoding)
			}
			req.Header.Del(echo.HeaderContentLength)
			req.ContentLength = -1

			return next(c)
		}
	}, nil
}

// limitDecompressed applies the decompression size limit to prevent zip bombs.
func (config DecompressConfig) limitDecompressed(gr *gzip.Reader) io.ReadCloser {
	if config.MaxDecompressedSize > 0 {
		return &limitedGzipReader{
			Reader:    gr,
			remaining: config.MaxDecompressedSize,
			limit:     config.MaxDecompressedSize,
		}
	}
	// -1 means explicitly unlimited (not recommended)
	return gr
}

// replayDecompressed decompresses a new copy of the compressed body returned by getBody.
func (config DecompressConfig) replayDecompressed(getBody func() (io.ReadCloser, error)) (io.ReadCloser, error) {
	compressed, err := getBody()
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(compressed)
	if err != nil {
		_ = compressed.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{config.limitDecompressed(gr), compressed}, nil
}

// cutLastContentEncoding splits off the last content coding. Codings are listed in the order they were applied
// (RFC 9110, section 8.4), so the last one has to be decoded first. Several header lines form one list, in which empty
// elements are ignored.
func cutLastContentEncoding(values []string) (remaining, last string) {
	const separators = ", \t"
	list := strings.TrimRight(strings.Join(values, ","), separators)
	i := strings.LastIndexByte(list, ',')
	if i < 0 {
		return "", strings.TrimSpace(list)
	}
	return strings.Trim(list[:i], separators), strings.TrimSpace(list[i+1:])
}

// isGzipContentEncoding reports whether Content-Encoding is gzip.
// Content codings are case-insensitive per RFC 9110 §8.4.1, and x-gzip is
// equivalent to gzip per RFC 9110 §8.4.1.3 (the Gzip response middleware
// already treats it as gzip; see acceptsGzip).
func isGzipContentEncoding(v string) bool {
	return strings.EqualFold(v, GZIPEncoding) || strings.EqualFold(v, "x-gzip")
}

// limitedGzipReader wraps a gzip reader with size limiting to prevent zip bombs
type limitedGzipReader struct {
	*gzip.Reader
	remaining int64
	limit     int64
}

func (r *limitedGzipReader) Read(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining < 0 {
		return 0, echo.ErrStatusRequestEntityTooLarge
	}
	if r.remaining == 0 {
		// Reaching the limit is valid if there is no more decompressed data.
		var probe [1]byte
		n, err = r.Reader.Read(probe[:])
		if n > 0 {
			r.remaining = -1
			return 0, echo.ErrStatusRequestEntityTooLarge
		}
		return 0, err
	}

	// Limit the read to remaining bytes
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}

	n, err = r.Reader.Read(p)
	r.remaining -= int64(n)

	return n, err
}

func (r *limitedGzipReader) Close() error {
	return r.Reader.Close()
}
