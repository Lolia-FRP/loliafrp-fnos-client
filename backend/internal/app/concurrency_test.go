package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoliaFRP/loliafrp-fnos/backend/internal/repository"
)

func TestSlowOverviewDoesNotBlockLocalTunnelControl(t *testing.T) {
	s, _ := setup(t)
	authorizeFixture(t, s, "1000")
	entered, release := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/info" {
			close(entered)
			<-release
		}
		fmt.Fprint(w, `{"code":200,"data":{}}`)
	}))
	defer upstream.Close()
	s.api.Base = upstream.URL
	h := s.Handler()
	overview := make(chan int, 1)
	go func() { overview <- call(h, "GET", "/overview", "1000", "false", "{}").Code }()
	defer func() {
		close(release)
		if status := <-overview; status != http.StatusOK {
			t.Errorf("overview status: %d", status)
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("overview did not reach upstream")
	}
	stop := make(chan int, 1)
	go func() { stop <- call(h, "POST", "/tunnels/"+strings.Repeat("a", 32)+"/stop", "1000", "false", "{}").Code }()
	select {
	case status := <-stop:
		if status != http.StatusOK {
			t.Fatalf("stop status: %d", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("local stop waited for the upstream overview request")
	}
}

func TestConcurrentRequestsShareRotatedToken(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if err := s.store.SaveCredentials(ctx, "1000", "lolia", repository.Credentials{AccessToken: "expired", RefreshToken: "original"}); err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refreshes.Add(1) != 1 || r.FormValue("refresh_token") != "original" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`)
	}))
	defer upstream.Close()
	s.opts.APIBase = upstream.URL
	start := make(chan struct{})
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			<-start
			token, err := s.token(ctx, "1000")
			if err == nil && token != "new-access" {
				err = fmt.Errorf("unexpected access token: %q", token)
			}
			results <- err
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}
