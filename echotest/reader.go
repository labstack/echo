// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echotest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type loadBytesOpts func([]byte) []byte

// TrimNewlineEnd instructs LoadBytes to remove `\n` from the end of loaded file.
func TrimNewlineEnd(bytes []byte) []byte {
	bLen := len(bytes)
	if bLen > 1 && bytes[bLen-1] == '\n' {
		bytes = bytes[:bLen-1]
	}
	return bytes
}

// LoadBytes loads a file relative to the calling test file's directory.
// When the source path is not absolute (for example with -trimpath), it uses
// the test process's working directory, normally the package directory.
func LoadBytes(t *testing.T, name string, opts ...loadBytesOpts) []byte {
	_, callerFile, _, _ := runtime.Caller(1)
	bytes := loadBytes(t, callerFile, name)

	for _, f := range opts {
		bytes = f(bytes)
	}

	return bytes
}

func loadBytes(t *testing.T, callerFile, name string) []byte {
	if filepath.IsAbs(callerFile) {
		name = filepath.Join(filepath.Dir(callerFile), name)
	}
	bytes, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return bytes[:]
}
