package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func startTestServer(t *testing.T, handler http.Handler) (*http.Server, net.Listener) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}, listener
}

func TestServeUntilDoneLetsInFlightRequestFinish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server, listener := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveUntilDone(ctx, server, listener, 5*time.Second) }()

	status := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String())
		if err != nil {
			status <- -1
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		t.Fatalf("returned before the in-flight request finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-status; got != http.StatusNoContent {
		t.Fatalf("in-flight request status = %d", got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := net.DialTimeout("tcp", listener.Addr().String(), 200*time.Millisecond); err == nil {
		t.Fatal("listener still accepts connections after shutdown")
	}
}

func TestServeUntilDoneForcesCloseAfterTimeout(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	server, listener := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntilDone(ctx, server, listener, 50*time.Millisecond) }()
	clientErr := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			resp.Body.Close()
		}
		clientErr <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context deadline exceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not give up after the timeout")
	}
	select {
	case err := <-clientErr:
		if err == nil {
			t.Fatal("blocked request succeeded instead of being closed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked request was not closed after the shutdown timeout")
	}
}

func TestServeUntilDoneReturnsServeError(t *testing.T) {
	server, listener := startTestServer(t, http.NotFoundHandler())
	listener.Close()
	if err := serveUntilDone(context.Background(), server, listener, time.Second); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("err = %v, want net.ErrClosed", err)
	}
}

func TestShutdownWaitsForCancelledJob(t *testing.T) {
	a := newApp(t.TempDir())
	started := make(chan struct{})
	a.mu.Lock()
	err := a.begin("test", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		return ctx.Err()
	})
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if !a.shutdown(5 * time.Second) {
		t.Fatal("shutdown timed out waiting for a job that stopped on cancel")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job.Busy {
		t.Fatal("shutdown returned before the job finished")
	}
}

func TestShutdownGivesUpOnStuckJob(t *testing.T) {
	a := newApp(t.TempDir())
	release := make(chan struct{})
	defer close(release)
	a.mu.Lock()
	err := a.begin("test", func(context.Context) error {
		<-release
		return nil
	})
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if a.shutdown(50 * time.Millisecond) {
		t.Fatal("shutdown reported a stuck job as finished")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %v, want about the timeout", elapsed)
	}
}

// TestShutdownStopsRealJobs starts each kind of background job through its
// handler and checks that shutdown cancels it and waits for it to return.
func TestShutdownStopsRealJobs(t *testing.T) {
	shutdownStops := func(t *testing.T, a *app, path string, body any, running <-chan struct{}, unblock func()) {
		t.Helper()
		if code, out := request(t, a, "POST", path, body); code != 200 {
			t.Fatal(code, string(out))
		}
		<-running
		finished := make(chan bool, 1)
		go func() { finished <- a.shutdown(5 * time.Second) }()
		unblock()
		if !<-finished {
			t.Fatal("shutdown timed out")
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.job.Busy || a.job.Message != "Cancelled" || a.job.Error != "" {
			t.Fatalf("job after shutdown = %+v", a.job)
		}
	}
	for path, body := range map[string]any{"/api/learn": map[string]any{"username": "Target"}, "/api/engine/install": nil} {
		t.Run(path, func(t *testing.T) {
			started := make(chan struct{})
			useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}))
			shutdownStops(t, newApp(t.TempDir()), path, body, started, func() {})
		})
	}
	t.Run("analysis", func(t *testing.T) {
		e := &slowEngine{searching: make(chan struct{}, 2), release: make(chan struct{})}
		old := startEngine
		startEngine = func(string, engineOptions) (searchEngine, error) { return e, nil }
		t.Cleanup(func() { startEngine = old })
		pgn := strings.Split(demo, "1. e4")[0] + "1. e4 e5 1-0"
		body := map[string]any{"username": "Target", "filename": "games.pgn", "content": pgn}
		// Release the search only once shutdown has cancelled the job's context.
		a := newApp(t.TempDir())
		shutdownStops(t, a, "/api/learn", body, e.searching, func() { <-a.ctx.Done(); close(e.release) })
		if len(e.searching) != 0 {
			t.Fatal("another search started after shutdown")
		}
	})
}
