package promapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWithTokenSendsBearer(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()
	c := New(srv.URL, WithToken(func(context.Context) (string, error) { return "abc", nil }))
	if _, err := c.Query(context.Background(), "up"); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer abc" {
		t.Fatalf("Authorization %q", got)
	}
}

func TestWithTokenFailureAsksNothing(t *testing.T) {
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer srv.Close()
	c := New(srv.URL, WithToken(func(context.Context) (string, error) { return "", errors.New("no") }))
	if _, err := c.Query(context.Background(), "up"); err == nil {
		t.Fatal("want the sign-in error")
	}
	if asked {
		t.Fatal("asked Prometheus without a token")
	}
}

func TestTooLargeKnowsACostRefusalOrTimeoutFromARateLimit(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusTooManyRequests, `{"status":"error","error":"Request failed because Query cost=172153 exceeds max limit=15000 for GetRawTimeSeriesData manager."}`, true},
		{http.StatusUnprocessableEntity, `{"status":"error","errorType":"execution","error":"query processing would load too many samples into memory in query execution"}`, true},
		{http.StatusGatewayTimeout, `{"status":"error","errorType":"Gateway Timeout","error":"Failed to fetch response in time."}`, true},
		{http.StatusServiceUnavailable, `{"status":"error","errorType":"timeout","error":"query timed out in query execution"}`, true},
		{http.StatusUnprocessableEntity, `{"status":"error","errorType":"execution","error":"context deadline exceeded"}`, true},
		{http.StatusServiceUnavailable, `{"status":"error","error":"no healthy upstream"}`, false},
		{http.StatusTooManyRequests, `{"status":"error","error":"Too many requests, retry later"}`, false},
		{http.StatusInternalServerError, `{"status":"error","error":"query cost unknown"}`, false},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		_, err := New(srv.URL).Query(context.Background(), "up")
		srv.Close()
		if err == nil || TooLarge(err) != c.want {
			t.Errorf("%d %s: TooLarge = %v, want %v (%v)", c.status, c.body, TooLarge(err), c.want, err)
		}
	}
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer slow.Close()
	defer close(release)
	c := New(slow.URL)
	c.http.Timeout = 50 * time.Millisecond
	if _, err := c.Query(context.Background(), "up"); err == nil || !TooLarge(err) {
		t.Errorf("the client's own timeout: TooLarge = false (%v)", err)
	}
	if TooLarge(errors.New("query cost")) {
		t.Error("an error that is no answer is not a refusal")
	}
}
