package zia

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type closeRequest struct {
	method    string
	path      string
	sessionID string
}

func newCloseTestClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()

	baseURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	cfg := &Configuration{
		BaseURL:    baseURL,
		HTTPClient: server.Client(),
	}
	cfg.ZIA.Client.ZIACloud = "zscaler"
	cfg.ZIA.Client.ZIAUsername = "user@example.com"
	cfg.ZIA.Client.ZIAPassword = "example"
	cfg.ZIA.Client.ZIAApiKey = "0123456789ab"

	client, err := NewClient(cfg)
	require.NoError(t, err)
	return client
}

func TestClientCloseCancelsTickerAndLogsOut(t *testing.T) {
	requests := make(chan closeRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- closeRequest{
			method:    r.Method,
			path:      r.URL.Path,
			sessionID: r.Header.Get("JSessionID"),
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newCloseTestClient(t, server)

	client.Lock()
	client.session = &Session{JSessionID: "test-session"}
	client.sessionRefreshed = time.Now()
	client.Unlock()

	done := make(chan struct{})
	go func() {
		client.Close()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Client.Close deadlocked")
	}

	require.ErrorIs(t, client.ctx.Err(), context.Canceled)

	select {
	case request := <-requests:
		require.Equal(t, http.MethodDelete, request.method)
		require.Equal(t, ziaAPIAuthURL, request.path)
		require.Equal(t, "test-session", request.sessionID)
	default:
		t.Fatal("Client.Close returned without sending a logout request")
	}
}

func TestClientCloseWaitsForTickerRefreshBeforeLogout(t *testing.T) {
	requests := make(chan closeRequest, 3)
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseRefresh) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := closeRequest{
			method:    r.Method,
			path:      r.URL.Path,
			sessionID: r.Header.Get("JSessionID"),
		}
		requests <- request

		switch r.Method {
		case http.MethodPost:
			close(refreshStarted)
			<-releaseRefresh
			w.Header().Set("Set-Cookie", "JSESSIONID=refreshed-session; Path=/")
			_, _ = w.Write([]byte(`{"passwordExpiryTime":300}`))
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	client := newCloseTestClient(t, server)
	client.Lock()
	client.sessionTimeout = jSessionTimeoutOffset + 10*time.Millisecond
	client.Unlock()
	client.startSessionTicker(client.ctx)

	select {
	case <-refreshStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("session ticker did not start a refresh")
	}

	done := make(chan struct{})
	go func() {
		client.Close()
		close(done)
	}()

	require.Eventually(t, func() bool {
		return errors.Is(client.ctx.Err(), context.Canceled)
	}, time.Second, time.Millisecond)
	select {
	case <-done:
		t.Fatal("Client.Close returned before the active refresh completed")
	default:
	}

	releaseOnce.Do(func() { close(releaseRefresh) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Client.Close did not return after the active refresh completed")
	}

	first := <-requests
	require.Equal(t, http.MethodPost, first.method)
	require.Equal(t, "/api/v1"+ziaAPIAuthURL, first.path)

	second := <-requests
	require.Equal(t, http.MethodDelete, second.method)
	require.Equal(t, ziaAPIAuthURL, second.path)
	require.Equal(t, "refreshed-session", second.sessionID)

	select {
	case request := <-requests:
		t.Fatalf("unexpected request after close: %s %s", request.method, request.path)
	default:
	}
}

func TestClientCloseBeforeTickerFiresDoesNotAuthenticate(t *testing.T) {
	requests := make(chan closeRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- closeRequest{method: r.Method, path: r.URL.Path}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newCloseTestClient(t, server)
	client.Close()

	require.ErrorIs(t, client.ctx.Err(), context.Canceled)
	select {
	case request := <-requests:
		t.Fatalf("unexpected request during close: %s %s", request.method, request.path)
	default:
	}
}

func TestClientCloseConcurrentCallsLogoutOnce(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newCloseTestClient(t, server)
	client.Lock()
	client.session = &Session{JSessionID: "test-session"}
	client.sessionRefreshed = time.Now()
	client.Unlock()

	const callers = 32
	start := make(chan struct{})
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			<-start
			client.Close()
		}()
	}
	go func() {
		wg.Wait()
		close(done)
	}()

	close(start)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Client.Close calls did not return")
	}

	require.Equal(t, int32(1), deletes.Load())
}
