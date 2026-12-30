// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

//go:build windows

package middleware

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsIgnorableOpenFileError_Windows(t *testing.T) {
	assert.True(t, isIgnorableOpenFileError(&fs.PathError{Op: "open", Path: "a", Err: errWindowsInvalidName}))
	assert.True(t, isIgnorableOpenFileError(&fs.PathError{Op: "open", Path: "a", Err: errWindowsFilenameExceedRange}))
}
