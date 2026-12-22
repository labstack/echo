// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecompress(t *testing.T) {
	e := echo.New()

	h := Decompress()(func(c *echo.Context) error {
		c.Response().Write([]byte("test")) // For Content-Type sniffing
		return nil
	})

	// Decompress request body
	body := `{"name": "echo"}`
	gz, _ := gzipString(body)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(gz)))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h(c)
	assert.NoError(t, err)

	assert.Empty(t, req.Header.Get(echo.HeaderContentEncoding))
	b, err := io.ReadAll(req.Body)
	assert.NoError(t, err)
	assert.Equal(t, body, string(b))
}

func TestDecompress_skippedIfNoHeader(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("test"))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	// Skip if no Content-Encoding header
	h := Decompress()(func(c *echo.Context) error {
		c.Response().Write([]byte("test")) // For Content-Type sniffing
		return nil
	})

	err := h(c)
	assert.NoError(t, err)
	assert.Equal(t, "test", rec.Body.String())

}

func TestDecompressWithConfig_DefaultConfig_noDecode(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("test"))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		c.Response().Write([]byte("test")) // For Content-Type sniffing
		return nil
	})(c)
	assert.NoError(t, err)

	assert.Equal(t, "test", rec.Body.String())

}

func TestDecompressWithConfig_DefaultConfig(t *testing.T) {
	e := echo.New()

	h := Decompress()(func(c *echo.Context) error {
		c.Response().Write([]byte("test")) // For Content-Type sniffing
		return nil
	})

	// Decompress
	body := `{"name": "echo"}`
	gz, _ := gzipString(body)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(gz)))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h(c)
	assert.NoError(t, err)

	assert.Empty(t, req.Header.Get(echo.HeaderContentEncoding))
	b, err := io.ReadAll(req.Body)
	assert.NoError(t, err)
	assert.Equal(t, body, string(b))
}

func TestCompressRequestWithoutDecompressMiddleware(t *testing.T) {
	e := echo.New()
	body := `{"name":"echo"}`
	gz, _ := gzipString(body)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(gz)))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	e.NewContext(req, rec)

	e.ServeHTTP(rec, req)

	assert.Equal(t, GZIPEncoding, req.Header.Get(echo.HeaderContentEncoding))
	b, err := io.ReadAll(req.Body)
	assert.NoError(t, err)
	assert.NotEqual(t, b, body)
	assert.Equal(t, b, gz)
}

func TestDecompressNoContent(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	h := Decompress()(func(c *echo.Context) error {
		return c.NoContent(http.StatusNoContent)
	})

	err := h(c)

	if assert.NoError(t, err) {
		assert.Equal(t, GZIPEncoding, req.Header.Get(echo.HeaderContentEncoding))
		assert.Empty(t, rec.Header().Get(echo.HeaderContentType))
		assert.Equal(t, 0, len(rec.Body.Bytes()))
	}
}

func TestDecompressErrorReturned(t *testing.T) {
	e := echo.New()
	e.Use(Decompress())
	e.GET("/", func(c *echo.Context) error {
		return echo.ErrNotFound
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()

	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Header().Get(echo.HeaderContentEncoding))
}

func TestDecompressSkipper(t *testing.T) {
	e := echo.New()
	e.Use(DecompressWithConfig(DecompressConfig{
		Skipper: func(c *echo.Context) bool {
			return c.Request().URL.Path == "/skip"
		},
	}))
	body := `{"name": "echo"}`
	req := httptest.NewRequest(http.MethodPost, "/skip", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	e.ServeHTTP(rec, req)

	assert.Equal(t, rec.Header().Get(echo.HeaderContentType), echo.MIMEApplicationJSON)
	reqBody, err := io.ReadAll(c.Request().Body)
	assert.NoError(t, err)
	assert.Equal(t, body, string(reqBody))
}

type TestDecompressPoolWithError struct {
}

func (d *TestDecompressPoolWithError) gzipDecompressPool() sync.Pool {
	return sync.Pool{
		New: func() any {
			return errors.New("pool error")
		},
	}
}

func TestDecompressPoolError(t *testing.T) {
	e := echo.New()
	e.Use(DecompressWithConfig(DecompressConfig{
		Skipper:            DefaultSkipper,
		GzipDecompressPool: &TestDecompressPoolWithError{},
	}))
	body := `{"name": "echo"}`
	req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	e.ServeHTTP(rec, req)

	assert.Equal(t, GZIPEncoding, req.Header.Get(echo.HeaderContentEncoding))
	reqBody, err := io.ReadAll(c.Request().Body)
	assert.NoError(t, err)
	assert.Equal(t, body, string(reqBody))
	assert.Equal(t, rec.Code, http.StatusInternalServerError)
}

func BenchmarkDecompress(b *testing.B) {
	e := echo.New()
	body := `{"name": "echo"}`
	gz, _ := gzipString(body)

	h := Decompress()(func(c *echo.Context) error {
		c.Response().Write([]byte(body)) // For Content-Type sniffing
		return nil
	})

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		// Decompress
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
		req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		h(c)
	}
}

func gzipString(body string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)

	_, err := gz.Write([]byte(body))
	if err != nil {
		return nil, err
	}

	if err := gz.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

func TestDecompress_WithinLimit(t *testing.T) {
	e := echo.New()
	body := strings.Repeat("test data ", 100) // Small payload ~1KB
	gz, _ := gzipString(body)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 100 * MB}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		b, _ := io.ReadAll(c.Request().Body)
		return c.String(http.StatusOK, string(b))
	})(c)

	assert.NoError(t, err)
	assert.Equal(t, body, rec.Body.String())
}

func TestDecompress_ExceedsLimit(t *testing.T) {
	e := echo.New()
	// Create 2KB of data but limit to 1KB
	largeBody := strings.Repeat("A", 2*1024)
	gz, _ := gzipString(largeBody)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1024}.ToMiddleware() // 1KB limit
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		_, readErr := io.ReadAll(c.Request().Body)
		return readErr
	})(c)

	// Should return 413 error
	assert.Error(t, err)
	he, ok := err.(echo.HTTPStatusCoder)
	assert.True(t, ok)
	assert.Equal(t, http.StatusRequestEntityTooLarge, he.StatusCode())
}

func TestDecompress_AtExactLimit(t *testing.T) {
	e := echo.New()
	exactBody := strings.Repeat("B", 1024) // Exactly 1KB
	gz, _ := gzipString(exactBody)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1024}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		b, _ := io.ReadAll(c.Request().Body)
		return c.String(http.StatusOK, string(b))
	})(c)

	assert.NoError(t, err)
	assert.Equal(t, exactBody, rec.Body.String())
}

func TestDecompress_ReadAfterExactLimit(t *testing.T) {
	e := echo.New()
	body := strings.Repeat("B", 1024)
	gz, err := gzipString(body)
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	c := e.NewContext(req, httptest.NewRecorder())
	h := DecompressWithConfig(DecompressConfig{MaxDecompressedSize: 1024})

	err = h(func(c *echo.Context) error {
		buf := make([]byte, 1024)
		n, readErr := io.ReadFull(c.Request().Body, buf)
		assert.NoError(t, readErr)
		assert.Equal(t, body, string(buf[:n]))
		n, readErr = c.Request().Body.Read(nil)
		assert.Zero(t, n)
		assert.NoError(t, readErr)
		n, readErr = c.Request().Body.Read(buf)
		assert.Zero(t, n)
		assert.ErrorIs(t, readErr, io.EOF)
		return nil
	})(c)
	assert.NoError(t, err)
}

func TestLimitedGzipReader_ExceededLimitStaysExceeded(t *testing.T) {
	gz, err := gzipString("AB")
	assert.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(gz))
	assert.NoError(t, err)
	defer reader.Close()
	r := &limitedGzipReader{Reader: reader, remaining: 1, limit: 1}
	buf := make([]byte, 1)
	n, err := io.ReadFull(r, buf)
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "A", string(buf))

	for i := 0; i < 2; i++ {
		n, err = r.Read(buf)
		assert.Zero(t, n)
		assert.ErrorIs(t, err, echo.ErrStatusRequestEntityTooLarge)
	}
}

func TestDecompress_ZipBomb(t *testing.T) {
	e := echo.New()
	// Create highly compressed data that expands to 2MB
	// but limit is 1MB
	largeBody := bytes.Repeat([]byte("A"), 2*1024*1024) // 2MB
	var buf bytes.Buffer
	gzWriter := gzip.NewWriter(&buf)
	gzWriter.Write(largeBody)
	gzWriter.Close()

	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1 * MB}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		_, readErr := io.ReadAll(c.Request().Body)
		return readErr
	})(c)

	// Should return 413 error
	assert.Error(t, err)
	he, ok := err.(echo.HTTPStatusCoder)
	assert.True(t, ok)
	assert.Equal(t, http.StatusRequestEntityTooLarge, he.StatusCode())
}

func TestDecompress_UnlimitedExplicit(t *testing.T) {
	e := echo.New()
	largeBody := strings.Repeat("X", 10*1024) // 10KB
	gz, _ := gzipString(largeBody)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: -1}.ToMiddleware() // Unlimited
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		b, _ := io.ReadAll(c.Request().Body)
		return c.String(http.StatusOK, string(b))
	})(c)

	assert.NoError(t, err)
	assert.Equal(t, largeBody, rec.Body.String())
}

func TestDecompress_DefaultLimit(t *testing.T) {
	e := echo.New()
	smallBody := "test"
	gz, _ := gzipString(smallBody)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	// Use zero value which should apply 100MB default
	h, err := DecompressConfig{}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		b, _ := io.ReadAll(c.Request().Body)
		return c.String(http.StatusOK, string(b))
	})(c)

	assert.NoError(t, err)
	assert.Equal(t, smallBody, rec.Body.String())
}

func TestDecompress_SmallCustomLimit(t *testing.T) {
	e := echo.New()
	body := strings.Repeat("D", 512) // 512 bytes
	gz, _ := gzipString(body)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1024}.ToMiddleware() // 1KB limit
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		b, _ := io.ReadAll(c.Request().Body)
		return c.String(http.StatusOK, string(b))
	})(c)

	assert.NoError(t, err)
	assert.Equal(t, body, rec.Body.String())
}

func TestDecompress_MultipleReads(t *testing.T) {
	e := echo.New()
	// Test that limit is enforced across multiple Read() calls
	largeBody := strings.Repeat("M", 2*1024) // 2KB
	gz, _ := gzipString(largeBody)

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1024}.ToMiddleware() // 1KB limit
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		// Read in small chunks
		buf := make([]byte, 256)
		total := 0
		for {
			n, readErr := c.Request().Body.Read(buf)
			total += n
			if readErr != nil {
				if readErr == io.EOF {
					return nil
				}
				return readErr
			}
		}
	})(c)

	// Should return 413 error from cumulative reads
	assert.Error(t, err)
	he, ok := err.(echo.HTTPStatusCoder)
	assert.True(t, ok)
	assert.Equal(t, http.StatusRequestEntityTooLarge, he.StatusCode())
}

func TestDecompress_LargePayloadDosPrevention(t *testing.T) {
	e := echo.New()
	// Simulate a DoS attack with highly compressed large payload
	largeSize := 10 * 1024 * 1024 // 10MB decompressed
	largeBody := bytes.Repeat([]byte("Z"), largeSize)
	var buf bytes.Buffer
	gzWriter := gzip.NewWriter(&buf)
	gzWriter.Write(largeBody)
	gzWriter.Close()

	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	h, err := DecompressConfig{MaxDecompressedSize: 1 * MB}.ToMiddleware()
	assert.NoError(t, err)

	err = h(func(c *echo.Context) error {
		_, readErr := io.ReadAll(c.Request().Body)
		return readErr
	})(c)

	// Should prevent DoS by returning 413
	assert.Error(t, err)
	he, ok := err.(echo.HTTPStatusCoder)
	assert.True(t, ok)
	assert.Equal(t, http.StatusRequestEntityTooLarge, he.StatusCode())
}

func BenchmarkDecompress_WithLimit(b *testing.B) {
	e := echo.New()
	body := strings.Repeat("benchmark data ", 1000) // ~15KB
	gz, _ := gzipString(body)

	h, _ := DecompressConfig{MaxDecompressedSize: 100 * MB}.ToMiddleware()

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
		req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		h(func(c *echo.Context) error {
			io.ReadAll(c.Request().Body)
			return nil
		})(c)
	}
}

func TestDecompressContentEncodingCaseInsensitive(t *testing.T) {
	e := echo.New()
	body := `{"name":"echo"}`
	gz, err := gzipString(body)
	assert.NoError(t, err)

	for _, encoding := range []string{"GZIP", "Gzip"} {
		t.Run(encoding, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
			req.Header.Set(echo.HeaderContentEncoding, encoding)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			h := Decompress()(func(c *echo.Context) error {
				b, err := io.ReadAll(c.Request().Body)
				if err != nil {
					return err
				}
				return c.String(http.StatusOK, string(b))
			})
			assert.NoError(t, h(c))
			assert.Equal(t, body, rec.Body.String())
		})
	}
}

func TestDecompressContentEncodingXGzip(t *testing.T) {
	e := echo.New()
	body := `{"name":"echo"}`
	gz, err := gzipString(body)
	assert.NoError(t, err)

	// RFC 9110 §8.4.1.3: x-gzip is equivalent to gzip. The Gzip response
	// middleware already treats it as gzip (#3239); Decompress must do
	// the same for request bodies, or the handler reads raw gzip bytes.
	for _, encoding := range []string{"x-gzip", "X-GZIP"} {
		t.Run(encoding, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
			req.Header.Set(echo.HeaderContentEncoding, encoding)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			h := Decompress()(func(c *echo.Context) error {
				b, err := io.ReadAll(c.Request().Body)
				if err != nil {
					return err
				}
				return c.String(http.StatusOK, string(b))
			})
			assert.NoError(t, h(c))
			assert.Equal(t, body, rec.Body.String())
		})
	}
}

func TestDecompress_RemovesHeadersOfCompressedBody(t *testing.T) {
	body := `{"name":"echo"}`
	gz, err := gzipString(body)
	require.NoError(t, err)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Values(echo.HeaderContentEncoding))
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		_, _ = w.Write(b)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	e := echo.New()
	e.Use(Decompress())
	e.Use(Proxy(NewRoundRobinBalancer([]*ProxyTarget{{URL: target}})))

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	req.Header.Set(echo.HeaderContentLength, strconv.Itoa(len(gz)))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, body, rec.Body.String())
	// net/http does not send the header value upstream, so check the request itself.
	assert.Empty(t, req.Header.Values(echo.HeaderContentLength))
}

func TestDecompress_MultipleContentEncodings(t *testing.T) {
	var testCases = []struct {
		name      string
		encodings []string
		layers    int // how many times the body is gzipped
		instances int // how many Decompress middlewares run
		expect    []string
	}{
		{name: "repeated lines", encodings: []string{"gzip", "gzip"}, layers: 2, instances: 2},
		{name: "comma-separated", encodings: []string{"gzip", "gzip, x-gzip"}, layers: 3, instances: 3},
		{name: "gzip applied last", encodings: []string{"gzip", "br", "gzip"}, layers: 1, instances: 2, expect: []string{"gzip,br"}},
		{name: "empty line after gzip", encodings: []string{"gzip", ""}, layers: 1, instances: 1},
		{name: "empty elements", encodings: []string{"", "br, , gzip, ,"}, layers: 1, instances: 1, expect: []string{"br"}},
		{name: "gzip not applied last", encodings: []string{"gzip, br"}, layers: 0, instances: 1, expect: []string{"gzip, br"}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte("test")
			for range tc.layers {
				var err error
				body, err = gzipString(string(body))
				require.NoError(t, err)
			}

			e := echo.New()
			for range tc.instances {
				e.Use(Decompress())
			}
			e.POST("/", func(c *echo.Context) error {
				assert.Equal(t, tc.expect, c.Request().Header.Values(echo.HeaderContentEncoding))
				b, err := io.ReadAll(c.Request().Body)
				assert.NoError(t, err)
				return c.String(http.StatusOK, string(b))
			})

			req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
			for _, encoding := range tc.encodings {
				req.Header.Add(echo.HeaderContentEncoding, encoding)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "test", rec.Body.String())
		})
	}
}

func TestDecompress_GetBodyReturnsDecompressedBody(t *testing.T) {
	gz, err := gzipString("test")
	require.NoError(t, err)

	h := DecompressWithConfig(DecompressConfig{MaxDecompressedSize: 4})(func(c *echo.Context) error {
		for range 2 {
			body, err := c.Request().GetBody()
			require.NoError(t, err)
			b, err := io.ReadAll(body)
			assert.NoError(t, err)
			assert.Equal(t, "test", string(b))
			assert.NoError(t, body.Close())
		}
		return nil
	})

	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(gz))
	req.Header.Set(echo.HeaderContentEncoding, GZIPEncoding)
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(gz)), nil
	}
	assert.NoError(t, h(echo.New().NewContext(req, httptest.NewRecorder())))
}

func TestIsGzipContentEncoding(t *testing.T) {
	for _, tc := range []struct {
		encoding string
		want     bool
	}{
		{"gzip", true},
		{"GZIP", true},
		{"Gzip", true},
		{"x-gzip", true},
		{"X-GZIP", true},
		{"X-Gzip", true},
		{"", false},
		{"deflate", false},
		{"br", false},
		{"identity", false},
		{"xgzip", false},
		{"gzip, br", false},
		{"gzip ", false},
	} {
		t.Run(tc.encoding, func(t *testing.T) {
			assert.Equal(t, tc.want, isGzipContentEncoding(tc.encoding))
		})
	}
}

func TestDecompressWithConfig_RejectsInvalidNegativeLimit(t *testing.T) {
	_, err := DecompressConfig{MaxDecompressedSize: -2}.ToMiddleware()
	assert.EqualError(t, err, "max decompressed size must be non-negative or -1 to disable limits")
}
