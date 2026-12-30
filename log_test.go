package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureLogs returns a buffer with the log output of the rest of the test.
// The default slog logger writes through the log package.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logs
}

func expectLogs(t *testing.T, logs *bytes.Buffer, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(logs.String(), w) {
			t.Errorf("log has no %q:\n%s", w, logs)
		}
	}
}

func TestLogsKeepSecretsOut(t *testing.T) {
	const apiKey, player, homeName = "test-key-do-not-log", "PrivatePlayer", "private-home"
	home := filepath.Join(t.TempDir(), homeName)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, "data")
	// A directory in place of the games file makes the read fail.
	if err := os.MkdirAll(filepath.Join(dir, "games", "chesscom", strings.ToLower(player)+".pgn"), 0o700); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(home, "stockfish.exe")
	if err := os.WriteFile(engine, []byte("not a program"), 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	a := newApp(dir)
	a.current = fixture(t)
	a.current.Username = player
	a.current.Puzzles = nil // so the hint needs the engine
	a.settings = settings{Provider: "api", Endpoint: server.URL + "/" + apiKey, Model: "test", APIKey: apiKey, Engine: engine}
	logs := captureLogs(t)

	if code, body := request(t, a, "POST", "/api/coach", map[string]any{}); code != http.StatusBadGateway {
		t.Fatal(code, string(body))
	}
	expectLogs(t, logs, "engine start failed", "request failed", "status=502", "cannot reach the selected model service")

	if code, body := request(t, a, "GET", "/api/games.pgn?site=chesscom&username="+player, nil); code != http.StatusInternalServerError {
		t.Fatal(code, string(body))
	}
	expectLogs(t, logs, "status=500", "/api/games.pgn")

	pgn := strings.ReplaceAll(demo, "Target", player)
	if code, body := request(t, a, "POST", "/api/learn", map[string]any{"username": player, "filename": "games.pgn", "content": pgn}); code != 200 {
		t.Fatal(code, string(body))
	}
	if j := waitJob(t, a); !strings.Contains(j.Error, homeName) {
		t.Fatalf("job error %q has no home path, so this test proves nothing", j.Error)
	}
	expectLogs(t, logs, "job started", "outcome=failed")

	useTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("%s %s", apiKey, home)
	}))
	if code, body := request(t, a, "POST", "/api/engine/install", nil); code != 200 {
		t.Fatal(code, string(body))
	}
	waitJob(t, a)
	expectLogs(t, logs, "engine install failed", `step="fetch release" cause="request failed"`)

	a.mu.Lock()
	err := a.begin("Test", func(context.Context) error {
		return fmt.Errorf("%s: %w", pgn, &os.PathError{Op: "open", Path: filepath.Join(home, apiKey), Err: os.ErrPermission})
	})
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, a)
	expectLogs(t, logs, "job=Test outcome=failed")

	for _, secret := range []string{apiKey, homeName, player, "1. e4"} {
		if strings.Contains(strings.ToLower(logs.String()), strings.ToLower(secret)) {
			t.Errorf("log contains %q:\n%s", secret, logs)
		}
	}
}

type failingEngine struct{ countEngine }

func (*failingEngine) Analyse(string, int) (evaluation, error) {
	return evaluation{}, errors.New("stockfish search timed out")
}

func (e *failingEngine) LimitedMove(fen string, ms, _ int) (string, error) {
	_, err := e.Analyse(fen, ms)
	return "", err
}

// A search that fails while limited must not leave a limited engine for hints.
func TestFailedLimitedMoveReplacesEngine(t *testing.T) {
	old := startEngine
	t.Cleanup(func() { startEngine = old })
	failed, fresh := &failingEngine{}, &countEngine{}
	engines := []searchEngine{failed, fresh}
	startEngine = func(string, engineOptions) (searchEngine, error) {
		e := engines[0]
		engines = engines[1:]
		return e, nil
	}
	a := newApp(t.TempDir())
	fen := a.game.FEN()
	if _, err := a.LimitedMove(fen, 1, 1400); err == nil {
		t.Fatal("search succeeded")
	}
	if _, err := a.Analyse(fen, 1); err != nil {
		t.Fatal(err)
	}
	if failed.closed != 1 || a.playEngine != fresh {
		t.Fatalf("failed engine closed %d times, want 1 and a new engine", failed.closed)
	}
}

func TestEngineRestartsAreLogged(t *testing.T) {
	old := startEngine
	t.Cleanup(func() { startEngine = old })
	startEngine = func(string, engineOptions) (searchEngine, error) { return &failingEngine{}, nil }
	a := newApp(t.TempDir())
	a.settings.Engine = "first"
	logs := captureLogs(t)
	fen := a.game.FEN()
	if _, err := a.TopMoves(fen, 1, 1); err != nil {
		t.Fatal(err)
	}
	a.settings.Engine = "second"
	if _, err := a.TopMoves(fen, 1, 1); err != nil {
		t.Fatal(err)
	}
	expectLogs(t, logs, `engine restarting reason="settings changed"`)
	if _, err := a.Analyse(fen, 1); err == nil {
		t.Fatal("search succeeded")
	}
	expectLogs(t, logs, "restarting on next use", "stockfish search timed out")
}

func TestAbandonedCoachRequestIsNotLoggedAsFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // so the server notices the disconnect
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.settings = settings{Provider: "api", Endpoint: server.URL, Model: "test"}
	logs := captureLogs(t)
	r := httptest.NewRequestWithContext(ctx, "POST", "http://127.0.0.1/api/coach", strings.NewReader("{}"))
	r.Header.Set("X-StockLlama", a.token)
	a.handler().ServeHTTP(httptest.NewRecorder(), r)
	if ctx.Err() == nil {
		t.Fatal("the model service was never called")
	}
	if strings.Contains(logs.String(), "request failed") {
		t.Errorf("abandoned request logged as a failure:\n%s", logs)
	}
}
