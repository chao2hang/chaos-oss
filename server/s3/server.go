// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for openlist
package s3

import (
	"context"
	"math/rand"
	"net/http"

	"github.com/itsHenry35/gofakes3"
)

// Make a new S3 Server to serve the remote
func NewServer(ctx context.Context) (h http.Handler, err error) {
	var newLogger logger
	faker := gofakes3.New(
		newBackend(),
		// gofakes3.WithHostBucket(!opt.pathBucketMode),
		gofakes3.WithLogger(newLogger),
		gofakes3.WithRequestID(rand.Uint64()),
		gofakes3.WithoutVersioning(),
		gofakes3.WithV4Auth(nil),
		gofakes3.WithIntegrityCheck(true), // Check Content-MD5 if supplied
	)

	// gatekeeper: per-key permissions + audit + metrics, wrapping the
	// redirect handler (so direct-link redirects are policed too). The
	// chunked middleware sits inside gatekeeper so SigV4 verification
	// sees the original streaming headers/body, then gofakes3 receives a
	// Content-Length-delimited decoded body.
	return gatekeeper(redirectHandler(chunkedUploadMiddleware(faker.Server()))), nil
}

// Stats returns a snapshot of the S3 gateway counters (admin API).
func Stats() StatsSnapshot {
	return s3Metrics.Snapshot()
}
