package s3

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// awsChunkedReader decodes an AWS SigV4 streaming/chunked payload body:
//
//	<hex-size>[;chunk-signature=...]\r\n
//	<data>\r\n
//	...
//	0\r\n
//	[trailer-name: value\r\n]*
//	\r\n
//
// Both unsigned trailer uploads (STREAMING-UNSIGNED-PAYLOAD-TRAILER,
// which botocore/aws-cli use by default for checksummed uploads) and
// signed chunk streams use this framing. HTTP Transfer-Encoding chunking
// has already been removed by net/http before this reader sees the body.
type awsChunkedReader struct {
	br        *bufio.Reader
	remaining int64
	done      bool
	trailers  http.Header
	readErr   error
}

func newAWSChunkedReader(r io.Reader) *awsChunkedReader {
	return &awsChunkedReader{
		br:       bufio.NewReaderSize(r, 64*1024),
		trailers: make(http.Header),
	}
}

func (c *awsChunkedReader) Read(p []byte) (int, error) {
	if c.readErr != nil {
		return 0, c.readErr
	}
	for c.remaining == 0 {
		if c.done {
			return 0, io.EOF
		}
		line, err := c.br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && line == "" {
				c.done = true
				return 0, io.EOF
			}
			if !errors.Is(err, io.EOF) {
				c.readErr = err
				return 0, err
			}
		}
		line = strings.TrimRight(line, "\r\n")
		// Chunk extensions (most commonly chunk-signature=) follow ';'.
		if i := strings.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			if errors.Is(err, io.EOF) {
				c.done = true
				return 0, io.EOF
			}
			continue
		}
		size, parseErr := strconv.ParseInt(line, 16, 64)
		if parseErr != nil || size < 0 {
			c.readErr = fmt.Errorf("invalid aws-chunked chunk size %q", line)
			return 0, c.readErr
		}
		if size == 0 {
			if trailerErr := c.readTrailers(); trailerErr != nil {
				c.readErr = trailerErr
				return 0, trailerErr
			}
			c.done = true
			return 0, io.EOF
		}
		c.remaining = size
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.br.Read(p)
	c.remaining -= int64(n)
	if err != nil {
		if errors.Is(err, io.EOF) && c.remaining > 0 {
			err = io.ErrUnexpectedEOF
		}
		if err != io.EOF || c.remaining > 0 {
			c.readErr = err
			return n, err
		}
	}
	if c.remaining == 0 && n > 0 {
		// Consume the CRLF that terminates the chunk data. Delay any
		// error until the next Read so callers still receive n bytes.
		if err := c.consumeCRLF(); err != nil {
			c.readErr = err
		}
	}
	return n, nil
}

func (c *awsChunkedReader) consumeCRLF() error {
	b1, err := c.br.ReadByte()
	if err != nil {
		return fmt.Errorf("aws-chunked: reading chunk terminator: %w", err)
	}
	if b1 == '\n' {
		return nil
	}
	if b1 != '\r' {
		return fmt.Errorf("aws-chunked: invalid chunk terminator byte %q", b1)
	}
	b2, err := c.br.ReadByte()
	if err != nil {
		return fmt.Errorf("aws-chunked: reading chunk terminator: %w", err)
	}
	if b2 != '\n' {
		return fmt.Errorf("aws-chunked: invalid chunk terminator byte %q", b2)
	}
	return nil
}

func (c *awsChunkedReader) readTrailers() error {
	for {
		line, err := c.br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("aws-chunked: reading trailer: %w", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return nil
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return fmt.Errorf("aws-chunked: malformed trailer %q", line)
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		// Only accept checksum trailers. Other trailer names could
		// otherwise be promoted into request headers after gatekeeper
		// authorization (e.g. X-Amz-Copy-Source), enabling authz bypass.
		lname := strings.ToLower(name)
		if strings.HasPrefix(lname, "x-amz-checksum-") {
			c.trailers.Add(http.CanonicalHeaderKey(name), value)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

// awsChunkedBody adapts awsChunkedReader to io.ReadCloser.
type awsChunkedBody struct {
	r      *awsChunkedReader
	closer io.Closer
}

func (b *awsChunkedBody) Read(p []byte) (int, error) { return b.r.Read(p) }

func (b *awsChunkedBody) Close() error {
	if b.closer != nil {
		return b.closer.Close()
	}
	return nil
}

// isAWSChunkedRequest reports whether the request carries AWS chunked
// content encoding / streaming payload framing.
func isAWSChunkedRequest(r *http.Request) bool {
	ce := strings.ToLower(r.Header.Get("Content-Encoding"))
	for _, part := range strings.Split(ce, ",") {
		if strings.TrimSpace(part) == "aws-chunked" {
			return true
		}
	}
	if r.Header.Get("X-Amz-Decoded-Content-Length") != "" {
		return true
	}
	sha := strings.TrimSpace(r.Header.Get("X-Amz-Content-Sha256"))
	return strings.HasPrefix(sha, "STREAMING-")
}

// isStreamingPayloadRequest is used by the redirect path to avoid
// redirecting clients that must be decoded server-side.
func isStreamingPayloadRequest(r *http.Request) bool {
	if ce := strings.ToLower(r.Header.Get("Content-Encoding")); strings.Contains(ce, "aws-chunked") {
		return true
	}
	if r.Header.Get("X-Amz-Decoded-Content-Length") != "" {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(r.Header.Get("X-Amz-Content-Sha256")), "STREAMING-")
}

// chunkedUploadMiddleware normalizes aws-chunked and plain HTTP-chunked
// upload bodies into a Content-Length-delimited body before gofakes3 sees
// them. gofakes3 rejects requests without a Content-Length (and does not
// understand unsigned aws-chunked trailers), which made modern botocore
// clients fail with MissingContentLength.
//
// It runs AFTER gatekeeper's SigV4 verification (which signs the original
// headers and streaming payload marker), so rewriting Content-Encoding /
// X-Amz-Content-Sha256 here does not break authentication.
func chunkedUploadMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		needsDecode := isAWSChunkedRequest(r)
		needsLength := r.ContentLength < 0 && (r.Method == http.MethodPut || r.Method == http.MethodPost)
		if !needsDecode && !needsLength {
			next.ServeHTTP(w, r)
			return
		}

		cleanup, err := normalizeChunkedUpload(r, needsDecode)
		if err != nil {
			s3Error(w, "InvalidRequest", fmt.Sprintf("failed to decode upload body: %v", err), http.StatusBadRequest)
			return
		}
		if cleanup != nil {
			defer cleanup()
		}
		next.ServeHTTP(w, r)
	})
}

// maxChunkedSpoolBytes bounds bodies that must be buffered to learn their
// decoded length (S3 PutObject and UploadPart are capped at 5 GiB).
var maxChunkedSpoolBytes int64 = 5 << 30

func normalizeChunkedUpload(r *http.Request, awsChunked bool) (func(), error) {
	var body io.Reader = r.Body
	originalCloser := r.Body
	if awsChunked {
		dec := newAWSChunkedReader(r.Body)
		decodedLen := int64(-1)
		if v := strings.TrimSpace(r.Header.Get("X-Amz-Decoded-Content-Length")); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid X-Amz-Decoded-Content-Length %q", v)
			}
			decodedLen = n
		}
		if decodedLen >= 0 {
			// Known decoded length: stream directly and let gofakes3
			// consume the exact number of payload bytes.
			r.Body = &awsChunkedBody{r: dec, closer: originalCloser}
			r.ContentLength = decodedLen
			r.Header.Set("Content-Length", strconv.FormatInt(decodedLen, 10))
			r.TransferEncoding = nil
			r.Header.Del("Transfer-Encoding")
			sanitizeDecodedHeaders(r)
			return nil, nil
		}
		body = dec
	} else {
		body = originalCloser
	}

	// No decoded length advertised: spool the decoded payload to a temp
	// file so gofakes3 receives an exact Content-Length.
	tmp, err := os.CreateTemp("", "s3-chunked-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	cleanupOnErr := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	n, copyErr := io.Copy(tmp, io.LimitReader(body, maxChunkedSpoolBytes+1))
	if copyErr != nil {
		cleanupOnErr()
		return nil, copyErr
	}
	if n > maxChunkedSpoolBytes {
		cleanupOnErr()
		return nil, fmt.Errorf("chunked upload exceeds maximum spool size of %d bytes", maxChunkedSpoolBytes)
	}
	if awsChunked {
		if dec, ok := body.(*awsChunkedReader); ok {
			for k, vals := range dec.trailers {
				if !strings.HasPrefix(strings.ToLower(k), "x-amz-checksum-") {
					continue
				}
				for _, v := range vals {
					r.Header.Add(k, v)
				}
			}
		}
	}
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		cleanupOnErr()
		return nil, seekErr
	}
	_ = originalCloser.Close()
	r.Body = tmp
	r.ContentLength = n
	r.Header.Set("Content-Length", strconv.FormatInt(n, 10))
	r.TransferEncoding = nil
	r.Header.Del("Transfer-Encoding")
	if awsChunked {
		sanitizeDecodedHeaders(r)
	}
	return func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}, nil
}

func sanitizeDecodedHeaders(r *http.Request) {
	if ce := r.Header.Get("Content-Encoding"); ce != "" {
		var kept []string
		for _, part := range strings.Split(ce, ",") {
			part = strings.TrimSpace(part)
			if part == "" || strings.EqualFold(part, "aws-chunked") {
				continue
			}
			kept = append(kept, part)
		}
		if len(kept) == 0 {
			r.Header.Del("Content-Encoding")
		} else {
			r.Header.Set("Content-Encoding", strings.Join(kept, ", "))
		}
	}
	// Prevent gofakes3 from invoking its signed-stream chunk decoder on
	// an already decoded body. The payload hash was verified by the
	// gatekeeper before this middleware ran.
	r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	r.Header.Del("X-Amz-Decoded-Content-Length")
	r.Header.Del("X-Amz-Trailer")
}
