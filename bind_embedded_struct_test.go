// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

type embeddedPagination struct {
	Page int `query:"page" form:"page"`
	Size int `query:"size" form:"size"`
}

type embeddedFilter struct {
	embeddedPagination
}

type embeddedUnmarshaler struct {
	Page int `query:"page"`
}

func (*embeddedUnmarshaler) UnmarshalParam(string) error { return nil }

func TestBindUnexportedEmbeddedStruct(t *testing.T) {
	bind := func(req *http.Request, target any) error {
		return New().NewContext(req, httptest.NewRecorder()).Bind(target)
	}
	get := func(target any) error {
		return bind(httptest.NewRequest(http.MethodGet, "/?page=3&size=50", nil), target)
	}
	expected := embeddedPagination{Page: 3, Size: 50}

	t.Run("query", func(t *testing.T) {
		target := struct{ embeddedPagination }{}

		assert.NoError(t, get(&target))
		assert.Equal(t, expected, target.embeddedPagination)
	})

	t.Run("form", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("page=3&size=50"))
		req.Header.Set(HeaderContentType, MIMEApplicationForm)
		target := struct{ embeddedPagination }{}

		assert.NoError(t, bind(req, &target))
		assert.Equal(t, expected, target.embeddedPagination)
	})

	t.Run("nested", func(t *testing.T) {
		target := struct{ embeddedFilter }{}

		assert.NoError(t, get(&target))
		assert.Equal(t, expected, target.embeddedPagination)
	})

	t.Run("pointer", func(t *testing.T) {
		target := struct{ *embeddedPagination }{&embeddedPagination{}}

		assert.NoError(t, get(&target))
		assert.Equal(t, expected, *target.embeddedPagination)
	})

	t.Run("invalid value returns an error", func(t *testing.T) {
		target := struct{ embeddedFilter }{}

		err := bind(httptest.NewRequest(http.MethodGet, "/?page=abc", nil), &target)
		assert.ErrorContains(t, err, `page: strconv.ParseInt: parsing "abc": invalid syntax`)
	})

	t.Run("nil pointer is left nil", func(t *testing.T) {
		target := struct{ *embeddedPagination }{}

		assert.NoError(t, get(&target))
		assert.Nil(t, target.embeddedPagination)
	})

	t.Run("tagged embedded struct is still ignored", func(t *testing.T) {
		target := struct {
			embeddedPagination `query:"pagination"`
		}{}

		assert.NoError(t, get(&target))
		assert.Zero(t, target.embeddedPagination)
	})

	t.Run("BindUnmarshaler is not traversed", func(t *testing.T) {
		target := struct{ embeddedUnmarshaler }{}

		assert.NoError(t, get(&target))
		assert.Zero(t, target.Page)
	})
}
