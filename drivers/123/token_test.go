package _123

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/go-resty/resty/v2"
)

func TestRequestWithContextSingleLoginOnConcurrent401(t *testing.T) {
	oldClient := base.RestyClient
	defer func() { base.RestyClient = oldClient }()

	var logins atomic.Int32
	client := resty.New().SetTimeout(2 * time.Second)
	client.SetTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/user/sign_in") {
			logins.Add(1)
			time.Sleep(50 * time.Millisecond)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"code":200,"data":{"token":"fresh"}}`)),
			}, nil
		}
		if req.Header.Get("Authorization") != "Bearer fresh" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"code":401,"message":"unauthorized"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	}))
	base.RestyClient = client

	d := &Pan123{Addition: Addition{Username: "user@example.com", Password: "pass", Platform: "web"}}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := d.RequestWithContext(context.Background(), UserInfo, http.MethodGet, nil, nil); err != nil {
				errCh <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("request failed: %v", err)
	}
	if got := logins.Load(); got != 1 {
		t.Fatalf("expected exactly 1 login after concurrent 401s, got %d", got)
	}
}
