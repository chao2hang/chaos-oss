package _189pc

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

type requestRoundTripFunc func(*http.Request) (*http.Response, error)

func (f requestRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func headerValue(r *http.Request, name string) string {
	for k, v := range r.Header {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func jsonResponse(body string) *http.Response {
	header := make(http.Header)
	header.Set("Content-Type", "application/json;charset=UTF-8")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestRequestConcurrentInvalidSessionRefreshesOnce(t *testing.T) {
	var refreshes atomic.Int32
	client := resty.New().SetTimeout(2 * time.Second)
	client.SetTransport(requestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/getSessionForPC.action") {
			refreshes.Add(1)
			time.Sleep(50 * time.Millisecond)
			return jsonResponse(`{"res_code":0,"sessionKey":"newkey","sessionSecret":"0123456789abcdef"}`), nil
		}
		if headerValue(req, "SessionKey") != "newkey" {
			return jsonResponse(`{"res_code":"InvalidSessionKey","res_message":"InvalidSessionKey"}`), nil
		}
		return jsonResponse(`{"res_code":0}`), nil
	}))

	y := &Cloud189PC{client: client}
	y.installTokenInfo(&AppSessionResp{
		AccessToken:  "at",
		RefreshToken: "rt",
		UserSessionResp: UserSessionResp{
			SessionKey:    "oldkey",
			SessionSecret: "0123456789abcdef",
		},
	})

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := y.request(API_URL+"/test.action", http.MethodGet, nil, nil, nil); err != nil {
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
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("expected a single session refresh, got %d", got)
	}
	if got := y.getTokenInfo().SessionKey; got != "newkey" {
		t.Fatalf("session key not updated: %q", got)
	}
}

func TestRequestStopsAfterRefreshStillInvalid(t *testing.T) {
	var refreshes atomic.Int32
	client := resty.New().SetTimeout(2 * time.Second)
	client.SetTransport(requestRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/getSessionForPC.action") {
			refreshes.Add(1)
			return jsonResponse(`{"res_code":0,"sessionKey":"newkey","sessionSecret":"0123456789abcdef"}`), nil
		}
		return jsonResponse(`{"res_code":"InvalidSessionKey","res_message":"InvalidSessionKey"}`), nil
	}))

	y := &Cloud189PC{client: client}
	y.installTokenInfo(&AppSessionResp{
		AccessToken:  "at",
		RefreshToken: "rt",
		UserSessionResp: UserSessionResp{
			SessionKey:    "oldkey",
			SessionSecret: "0123456789abcdef",
		},
	})

	done := make(chan error, 1)
	go func() {
		_, err := y.request(API_URL+"/test.action", http.MethodGet, nil, nil, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error when session remains invalid after refresh")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request did not terminate after refresh retry")
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("expected exactly one refresh attempt, got %d", got)
	}
}
