package s3

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func buildAWSChunkedBody(t *testing.T, chunks []string, trailers map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, c := range chunks {
		b.WriteString("")
		b.WriteString(hexSize(int64(len(c))))
		b.WriteString("\r\n")
		b.WriteString(c)
		b.WriteString("\r\n")
	}
	b.WriteString("0\r\n")
	for k, v := range trailers {
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteString("\r\n")
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

func hexSize(n int64) string {
	const hex = "0123456789abcdef"
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{hex[n&0xf]}, out...)
		n >>= 4
	}
	return string(out)
}

func TestAWSChunkedReader_DecodesChunksAndTrailers(t *testing.T) {
	body := buildAWSChunkedBody(t, []string{"hello ", "world"}, map[string]string{
		"x-amz-checksum-crc32": "AAAAAA==",
	})
	r := newAWSChunkedReader(bytes.NewReader(body))
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "hello world" {
		t.Fatalf("decoded body = %q, want %q", got, "hello world")
	}
	if got := r.trailers.Get("x-amz-checksum-crc32"); got != "AAAAAA==" {
		t.Fatalf("trailer crc32 = %q", got)
	}
}

func TestAWSChunkedReader_SignedChunks(t *testing.T) {
	body := []byte("5;chunk-signature=abc123\r\nhello\r\n0;chunk-signature=def456\r\nx-amz-trailer-signature:sig\r\n\r\n")
	r := newAWSChunkedReader(bytes.NewReader(body))
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("decoded body = %q", got)
	}
}

func TestChunkedUploadMiddleware_KnownDecodedLength(t *testing.T) {
	payload := strings.Repeat("abcdef", 100)
	encoded := buildAWSChunkedBody(t, []string{payload[:300], payload[300:]}, map[string]string{
		"x-amz-checksum-crc32": "AAAAAA==",
	})
	var seenBody []byte
	var seenCL int64
	var seenSha, seenEncoding string
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody, _ = io.ReadAll(r.Body)
		seenCL = r.ContentLength
		seenSha = r.Header.Get("X-Amz-Content-Sha256")
		seenEncoding = r.Header.Get("Content-Encoding")
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", bytes.NewReader(encoded))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Decoded-Content-Length", "600")
	req.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if string(seenBody) != payload {
		t.Fatalf("decoded body length = %d, want %d", len(seenBody), len(payload))
	}
	if seenCL != int64(len(payload)) {
		t.Fatalf("ContentLength = %d, want %d", seenCL, len(payload))
	}
	if seenSha != "UNSIGNED-PAYLOAD" {
		t.Fatalf("X-Amz-Content-Sha256 = %q", seenSha)
	}
	if seenEncoding != "" {
		t.Fatalf("Content-Encoding = %q, want empty", seenEncoding)
	}
}

func TestChunkedUploadMiddleware_MissingDecodedLengthSpools(t *testing.T) {
	payload := "spool-me"
	encoded := buildAWSChunkedBody(t, []string{payload}, nil)
	var seenBody []byte
	var seenCL int64
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody, _ = io.ReadAll(r.Body)
		seenCL = r.ContentLength
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", bytes.NewReader(encoded))
	req.ContentLength = -1
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if string(seenBody) != payload || seenCL != int64(len(payload)) {
		t.Fatalf("body=%q cl=%d", seenBody, seenCL)
	}
}

func TestChunkedUploadMiddleware_PlainChunkedGetsContentLength(t *testing.T) {
	var seenBody []byte
	var seenCL int64
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenBody, _ = io.ReadAll(r.Body)
		seenCL = r.ContentLength
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", strings.NewReader("plain-chunked-body"))
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	if string(seenBody) != "plain-chunked-body" || seenCL != int64(len("plain-chunked-body")) {
		t.Fatalf("body=%q cl=%d", seenBody, seenCL)
	}
}

func TestChunkedUploadMiddleware_PassthroughNormalRequest(t *testing.T) {
	called := false
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.Header.Get("Content-Encoding") != "" {
			t.Fatal("headers should not be rewritten")
		}
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", strings.NewReader("abc"))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("next not called")
	}
}

func TestChunkedUploadMiddlewareDropsTrailerHeader(t *testing.T) {
	raw := "1\r\na\r\n0\r\nx-amz-checksum-crc32:abc\r\n\r\n"
	var gotBody, gotTrailer, gotEncodedLen string
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotTrailer = r.Header.Get("X-Amz-Trailer")
		gotEncodedLen = r.Header.Get("X-Amz-Decoded-Content-Length")
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", strings.NewReader(raw))
	req.Header.Set("Content-Encoding", "aws-chunked")
	req.Header.Set("X-Amz-Decoded-Content-Length", "1")
	req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if gotBody != "a" {
		t.Fatalf("decoded body = %q, want %q", gotBody, "a")
	}
	if gotTrailer != "" {
		t.Fatalf("X-Amz-Trailer should be removed, got %q", gotTrailer)
	}
	if gotEncodedLen != "" {
		t.Fatalf("X-Amz-Decoded-Content-Length should be removed, got %q", gotEncodedLen)
	}
}

func TestChunkedUploadMiddlewareDropsUntrustedTrailers(t *testing.T) {
	raw := "1\r\na\r\n0\r\nX-Amz-Copy-Source: /other-bucket/key\r\nx-amz-checksum-crc32: abc\r\n\r\n"
	var gotBody, gotCopySource string
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCopySource = r.Header.Get("X-Amz-Copy-Source")
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", strings.NewReader(raw))
	req.Header.Set("Content-Encoding", "aws-chunked")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if gotBody != "a" {
		t.Fatalf("decoded body = %q, want %q", gotBody, "a")
	}
	if gotCopySource != "" {
		t.Fatalf("trailer must not inject X-Amz-Copy-Source, got %q", gotCopySource)
	}
}

func TestChunkedUploadMiddlewareRejectsOversizeSpool(t *testing.T) {
	oldLimit := maxChunkedSpoolBytes
	maxChunkedSpoolBytes = 4
	t.Cleanup(func() { maxChunkedSpoolBytes = oldLimit })

	nextCalled := false
	handler := chunkedUploadMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	raw := "5\r\nabcde\r\n0\r\n\r\n"
	req := httptest.NewRequest(http.MethodPut, "/bucket/key", strings.NewReader(raw))
	req.Header.Set("Content-Encoding", "aws-chunked")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversize spool, got %d", rec.Code)
	}
	if nextCalled {
		t.Fatal("next handler must not run for oversize spool")
	}
}
