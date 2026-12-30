// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
)

func TestContextStreamRestoresExistingContentType(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set(HeaderContentType, MIMETextPlainCharsetUTF8)
	c := NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

	err := c.Stream(http.StatusCreated, MIMEOctetStream, iotest.ErrReader(io.ErrUnexpectedEOF))

	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Header().Get(HeaderContentType))
}
