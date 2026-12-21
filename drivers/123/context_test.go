package _123

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/go-resty/resty/v2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type testCtxKey struct{}

func TestRequestWithContextPropagatesContext(t *testing.T) {
	oldClient := base.RestyClient
	defer func() { base.RestyClient = oldClient }()

	var got any
	client := resty.New().SetTimeout(time.Second)
	client.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		got = req.Context().Value(testCtxKey{})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	}))
	base.RestyClient = client

	ctx := context.WithValue(context.Background(), testCtxKey{}, "trace-ctx")
	if _, err := (&Pan123{}).RequestWithContext(ctx, UserInfo, http.MethodGet, nil, nil); err != nil {
		t.Fatalf("RequestWithContext returned error: %v", err)
	}
	if got != "trace-ctx" {
		t.Fatalf("request context not propagated: got %v", got)
	}
}

func TestRequestWithContextHonorsCanceledContext(t *testing.T) {
	oldClient := base.RestyClient
	defer func() { base.RestyClient = oldClient }()

	client := resty.New().SetTimeout(time.Second)
	client.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}))
	base.RestyClient = client

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := (&Pan123{}).RequestWithContext(ctx, Move, http.MethodPost, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
