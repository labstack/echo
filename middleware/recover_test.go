// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
)

func TestRecover(t *testing.T) {
	e := echo.New()
	buf := new(bytes.Buffer)
	e.Logger = slog.New(&discardHandler{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	h := Recover()(func(c *echo.Context) error {
		panic("test")
	})
	err := h(c)
	assert.Contains(t, err.Error(), "[PANIC RECOVER] test goroutine")

	var pse *PanicStackError
	if errors.As(err, &pse) {
		assert.Contains(t, string(pse.Stack), "middleware/recover.go")
	} else {
		assert.Fail(t, "not of type PanicStackError")
	}

	assert.Equal(t, http.StatusOK, rec.Code) // status is still untouched. err is returned from middleware chain
	assert.Contains(t, buf.String(), "")     // nothing is logged
}

func TestRecoverAutoHEADBeforePanic(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(echo.RouterConfig{AutoHandleHEAD: true})})
	e.Use(Recover())
	e.GET("/", func(c *echo.Context) error {
		res, err := echo.UnwrapResponse(c.Response())
		if err != nil {
			return err
		}
		res.Before(func() {
			if res.Status == http.StatusOK {
				res.Before(func() { res.Header().Set("X-Error-Hook", "ran") })
				panic("failed to commit the original response")
			}
		})
		return c.String(http.StatusOK, "hello")
	})
	server := httptest.NewServer(e)
	defer server.Close()

	res, err := server.Client().Head(server.URL)
	if !assert.NoError(t, err) {
		return
	}
	assert.NoError(t, res.Body.Close())
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	assert.Equal(t, "ran", res.Header.Get("X-Error-Hook"))
	assert.NotContains(t, res.Header, echo.HeaderContentLength)
}

func TestRecoverRestoresStreamContentType(t *testing.T) {
	e := echo.New()
	e.Logger = slog.New(&discardHandler{})
	e.Use(Recover())
	e.GET("/", func(c *echo.Context) error {
		return c.Stream(http.StatusCreated, echo.MIMEOctetStream, panickingStreamReader{})
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Equal(t, echo.MIMEApplicationJSON, rec.Result().Header.Get(echo.HeaderContentType))
	assert.JSONEq(t, `{"message":"Internal Server Error"}`, rec.Body.String())
}

type panickingStreamReader struct{}

func (panickingStreamReader) Read([]byte) (int, error) {
	panic("stream read failed")
}

func TestRecover_skipper(t *testing.T) {
	e := echo.New()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	config := RecoverConfig{
		Skipper: func(c *echo.Context) bool {
			return true
		},
	}
	h := RecoverWithConfig(config)(func(c *echo.Context) error {
		panic("testPANIC")
	})

	var err error
	assert.Panics(t, func() {
		err = h(c)
	})

	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code) // status is still untouched. err is returned from middleware chain
}

func TestRecoverErrAbortHandler(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	h := Recover()(func(c *echo.Context) error {
		panic(http.ErrAbortHandler)
	})
	defer func() {
		r := recover()
		if r == nil {
			assert.Fail(t, "expecting `http.ErrAbortHandler`, got `nil`")
		} else {
			if err, ok := r.(error); ok {
				assert.ErrorIs(t, err, http.ErrAbortHandler)
			} else {
				assert.Fail(t, "not of error type")
			}
		}
	}()

	hErr := h(c)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, hErr.Error(), "PANIC RECOVER")
}

func TestRecoverWithConfig(t *testing.T) {
	var testCases = []struct {
		name             string
		givenNoPanic     bool
		whenConfig       RecoverConfig
		expectErrContain string
		expectErr        string
	}{
		{
			name:             "ok, default config",
			whenConfig:       DefaultRecoverConfig,
			expectErrContain: "[PANIC RECOVER] testPANIC goroutine",
		},
		{
			name:             "ok, no panic",
			givenNoPanic:     true,
			whenConfig:       DefaultRecoverConfig,
			expectErrContain: "",
		},
		{
			name: "ok, DisablePrintStack",
			whenConfig: RecoverConfig{
				DisablePrintStack: true,
			},
			expectErr: "testPANIC",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)

			config := tc.whenConfig
			h := RecoverWithConfig(config)(func(c *echo.Context) error {
				if tc.givenNoPanic {
					return nil
				}
				panic("testPANIC")
			})

			err := h(c)

			if tc.expectErrContain != "" {
				assert.Contains(t, err.Error(), tc.expectErrContain)
			} else if tc.expectErr != "" {
				assert.Contains(t, err.Error(), tc.expectErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, http.StatusOK, rec.Code) // status is still untouched. err is returned from middleware chain
		})
	}
}

func TestRecover_NegativeStackSize(t *testing.T) {
	middleware, err := (RecoverConfig{StackSize: -1}).ToMiddleware()
	assert.Error(t, err)
	assert.Nil(t, middleware)
	assert.Panics(t, func() { RecoverWithConfig(RecoverConfig{StackSize: -1}) })
}

func TestRecover_NegativeDefaultStackSize(t *testing.T) {
	original := DefaultRecoverConfig.StackSize
	t.Cleanup(func() { DefaultRecoverConfig.StackSize = original })
	DefaultRecoverConfig.StackSize = -1

	middleware, err := (RecoverConfig{}).ToMiddleware()
	assert.Error(t, err)
	assert.Nil(t, middleware)
	assert.Panics(t, func() { RecoverWithConfig(RecoverConfig{}) })
}
