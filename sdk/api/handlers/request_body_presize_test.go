package handlers

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// firstReadRecorder records how much room the reader offered on the first Read.
type firstReadRecorder struct {
	io.Reader
	room int
}

func (r *firstReadRecorder) Read(p []byte) (int, error) {
	if r.room == 0 {
		r.room = len(p)
	}
	return r.Reader.Read(p)
}

func TestReadRawRequestBodyPresizesWithinBound(t *testing.T) {
	const small = 64 << 10
	for name, tc := range map[string]struct {
		size     int
		declared int64
		presized bool
	}{
		"exact":             {size: small, declared: small, presized: true},
		"at the bound":      {size: maxPresizedRequestBodyBytes, declared: maxPresizedRequestBodyBytes, presized: true},
		"longer than said":  {size: small + 5000, declared: small, presized: true},
		"unknown length":    {size: small, declared: -1},
		"over the bound":    {size: small, declared: maxPresizedRequestBodyBytes + 1},
		"huge declared":     {size: small, declared: 1 << 62},
		"zero with content": {size: small, declared: 0},
	} {
		t.Run(name, func(t *testing.T) {
			want := bytes.Repeat([]byte("0123456789abcdef"), tc.size/16+1)[:tc.size]
			body := &firstReadRecorder{Reader: bytes.NewReader(want)}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Request.Body = io.NopCloser(body)
			c.Request.ContentLength = tc.declared

			got, errRead := ReadRawRequestBody(c)
			if errRead != nil || !bytes.Equal(got, want) {
				t.Fatalf("read %d bytes, %v; want %d", len(got), errRead, len(want))
			}
			if presized := int64(body.room) >= tc.declared && tc.declared > 0; presized != tc.presized {
				t.Fatalf("first read had room for %d bytes with %d declared", body.room, tc.declared)
			}
		})
	}
}

func TestReadRawRequestBodyKeepsReadErrors(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, 100)))
	c.Request.Body = http.MaxBytesReader(w, c.Request.Body, 10)
	var maxBytesErr *http.MaxBytesError
	if _, errRead := ReadRawRequestBody(c); !errors.As(errRead, &maxBytesErr) {
		t.Fatalf("error = %v, want MaxBytesError", errRead)
	}

	c.Request.Body = nil
	if _, errRead := ReadRawRequestBody(c); errRead == nil {
		t.Fatal("nil body must be an error")
	}
}
