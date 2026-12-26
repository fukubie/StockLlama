package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitJob waits for the running job to end and returns its final state.
func waitJob(t *testing.T, a *app) job {
	t.Helper()
	done := make(chan struct{})
	go func() { a.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("job did not stop")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.job
}

func expectCancelled(t *testing.T, a *app) {
	t.Helper()
	if j := waitJob(t, a); j.Busy || j.Message != "Cancelled" || j.Error != "" {
		t.Fatalf("job after cancel = %+v", j)
	}
}

func TestCancelWithoutJob(t *testing.T) {
	if code, body := request(t, newApp(t.TempDir()), "POST", "/api/cancel", nil); code != http.StatusConflict {
		t.Fatal(code, string(body))
	}
}

func TestCancelAnalysis(t *testing.T) {
	// This game takes two searches, so the second case cancels during the last one.
	tags := strings.Split(demo, "1. e4")[0]
	pgn := tags + "1. e4 e5 1-0"
	// Each game has two moves by the target and reaches new positions, so the cache cannot skip it.
	var fifty strings.Builder
	for i := range 50 {
		white, black := 'a'+i%8, 'a'+i/8
		fmt.Fprintf(&fifty, "%s1. %c3 %c6 2. %c4 1-0\n\n", tags, white, black, white)
	}
	for name, tc := range map[string]struct {
		pgn                 string
		search, done, total int // cancel during this search, with done of total moves analysed
	}{
		"first search":       {pgn, 1, 0, 1},
		"last search":        {pgn, 2, 0, 1},
		"middle of 50 games": {fifty.String(), 55, 45, 100},
	} {
		t.Run(name, func(t *testing.T) {
			e := &slowEngine{searching: make(chan struct{}, 2), release: make(chan struct{})}
			old := startEngine
			startEngine = func(string, engineOptions) (searchEngine, error) { return e, nil }
			t.Cleanup(func() { startEngine = old })
			a := newApp(t.TempDir())
			saved := fixture(t)
			if err := a.saveProfile(saved); err != nil {
				t.Fatal(err)
			}
			a.current = saved
			path := filepath.Join(a.dir, "profiles", "target.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			if code, body := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "filename": "games.pgn", "content": tc.pgn}); code != 200 {
				t.Fatal(code, string(body))
			}
			for range tc.search - 1 {
				<-e.searching
				e.release <- struct{}{}
			}
			<-e.searching
			a.mu.Lock()
			j := a.job
			a.mu.Unlock()
			if !j.Busy || j.Done != tc.done || j.Total != tc.total {
				t.Fatalf("job before cancel = %+v, want %d of %d moves", j, tc.done, tc.total)
			}
			if code, body := request(t, a, "POST", "/api/cancel", nil); code != 200 {
				t.Fatal(code, string(body))
			}
			close(e.release)
			expectCancelled(t, a)
			if !e.closed.Load() {
				t.Fatal("cancelled analysis left the engine running")
			}
			if len(e.searching) != 0 {
				t.Fatal("another search started after cancel")
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) || a.current != saved {
				t.Fatal("cancelled analysis replaced the saved profile", err)
			}
			if code, _ := request(t, a, "POST", "/api/cancel", nil); code != http.StatusConflict {
				t.Fatal("cancel after the job ended returned", code)
			}

			data, _ := json.Marshal(saved)
			if code, body := request(t, a, "POST", "/api/learn", map[string]any{"filename": "player.json", "content": string(data)}); code != 200 {
				t.Fatal(code, string(body))
			}
			if j := waitJob(t, a); j.Message != "Ready" || j.Error != "" {
				t.Fatalf("job after a cancelled one = %+v", j)
			}
		})
	}
}

// A cancel during engine start wins over an error from the failed start, while
// a failed start without a cancel keeps its own error.
func TestCancelDuringEngineStart(t *testing.T) {
	for name, tc := range map[string]struct {
		cancel         bool
		message, error string
	}{
		"cancelled start": {cancel: true, message: "Cancelled"},
		"failed start":    {message: "Task failed", error: "stockfish timed out"},
	} {
		t.Run(name, func(t *testing.T) {
			starting, release := make(chan struct{}), make(chan struct{})
			old := startEngine
			startEngine = func(string, engineOptions) (searchEngine, error) {
				close(starting)
				<-release
				return nil, errors.New("stockfish timed out")
			}
			t.Cleanup(func() { startEngine = old })
			siteTransport(t)
			a := newApp(t.TempDir())
			if code, body := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "limit": 1}); code != 200 {
				t.Fatal(code, string(body))
			}
			<-starting
			if tc.cancel {
				if code, body := request(t, a, "POST", "/api/cancel", nil); code != 200 {
					t.Fatal(code, string(body))
				}
			}
			close(release)
			if j := waitJob(t, a); j.Busy || j.Message != tc.message || j.Error != tc.error {
				t.Fatalf("job = %+v, want %q with error %q", j, tc.message, tc.error)
			}
		})
	}
}

func TestCancelDownload(t *testing.T) {
	for path, body := range map[string]any{"/api/learn": map[string]any{"username": "Target"}, "/api/engine/install": nil} {
		t.Run(path, func(t *testing.T) {
			started := make(chan struct{})
			useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}))
			a := newApp(t.TempDir())
			if code, out := request(t, a, "POST", path, body); code != 200 {
				t.Fatal(code, string(out))
			}
			<-started
			if code, out := request(t, a, "POST", "/api/cancel", nil); code != 200 {
				t.Fatal(code, string(out))
			}
			expectCancelled(t, a)
		})
	}
}

func TestCancelKeepsRealErrors(t *testing.T) {
	for _, want := range []error{errors.New("disk full"), context.DeadlineExceeded} {
		a := newApp(t.TempDir())
		a.mu.Lock()
		err := a.begin("test", func(ctx context.Context) error { <-ctx.Done(); return want })
		a.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if code, body := request(t, a, "POST", "/api/cancel", nil); code != 200 {
			t.Fatal(code, string(body))
		}
		if j := waitJob(t, a); j.Message != "Task failed" || j.Error != want.Error() {
			t.Fatalf("job = %+v, want error %q", j, want)
		}
	}
}
