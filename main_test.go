package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/notnil/chess"
)

func request(t *testing.T, a *app, method, path string, body any) (int, []byte) {
	t.Helper()
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, bytes.NewReader(data))
	r.Header.Set("X-StockLlama", a.token)
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}
func TestHealthReportsVersion(t *testing.T) {
	code, body := request(t, newApp(t.TempDir()), "GET", "/health", nil)
	var got map[string]any
	if err := json.Unmarshal(body, &got); code != 200 || err != nil || got["ready"] != true || got["version"] != version {
		t.Fatalf("/health = %d %s, want ready and version %q", code, body, version)
	}
}
func TestAppShutdownCancelsContext(t *testing.T) {
	a := newApp(t.TempDir())
	if err := a.ctx.Err(); err != nil {
		t.Fatalf("context before shutdown: %v", err)
	}
	a.shutdown(time.Second)
	if err := a.ctx.Err(); err != context.Canceled {
		t.Fatalf("context after shutdown: %v, want %v", err, context.Canceled)
	}
}

func TestSecurity(t *testing.T) {
	a := newApp(t.TempDir())
	for _, tc := range []struct {
		name, host, origin, token string
		status                    int
	}{
		{"valid", "127.0.0.1:8765", "http://127.0.0.1:8765", a.token, 200},
		{"IPv4 default port", "127.0.0.1", "http://127.0.0.1", a.token, 200},
		{"localhost default port", "localhost", "http://localhost", a.token, 200},
		{"IPv6 default port", "[::1]", "http://[::1]", a.token, 200},
		{"foreign host without port", "evil.invalid", "", a.token, 403},
		{"missing host", "", "", a.token, 403},
		{"no token", "127.0.0.1:8765", "", "", 403},
		{"foreign origin", "127.0.0.1:8765", "https://evil.invalid", a.token, 403},
		{"DNS rebinding", "evil.invalid:8765", "", a.token, 403},
		{"localhost", "localhost:8765", "http://localhost:8765", a.token, 200},
		{"IPv6 loopback", "[::1]:8765", "http://[::1]:8765", a.token, 200},
		{"different loopback origin", "localhost:8765", "http://127.0.0.1:8765", a.token, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/settings", strings.NewReader(`{"provider":"builtin"}`))
			r.Host = tc.host
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("X-StockLlama", tc.token)
			w := httptest.NewRecorder()
			a.handler().ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	for _, path := range []string{"/", "/api/settings"} {
		t.Run("headers "+path, func(t *testing.T) {
			r := httptest.NewRequest("GET", path, nil)
			r.Host = "127.0.0.1:8765"
			r.Header.Set("X-StockLlama", a.token)
			w := httptest.NewRecorder()
			a.handler().ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			for k, v := range map[string]string{
				"Referrer-Policy":              "no-referrer",
				"Cross-Origin-Opener-Policy":   "same-origin",
				"Cross-Origin-Resource-Policy": "same-origin",
			} {
				if got := w.Header().Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
		})
	}
}
func TestWriteJSONLogsEncodeError(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	writeJSON(httptest.NewRecorder(), make(chan int))
	if !strings.Contains(logs.String(), "writeJSON:") {
		t.Fatalf("encode error not logged: %q", logs.String())
	}
}
func TestCorruptSettingsLogWarning(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, tc := range []struct {
		name, data, want string
	}{
		{"parse", `{"provider": "api", "apiKey": "test-secret-in-file"`, "could not be parsed"},
		{"invalid", `{"provider": "bogus", "endpoint": "test-secret-in-file"}`, "is invalid"},
		{"valid", `{"provider": "builtin"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			a := newApp(dir)
			got := logs.String()
			if tc.want == "" {
				if got != "" {
					t.Fatalf("unexpected log output: %q", got)
				}
				return
			}
			if !strings.Contains(got, "settings.json") || !strings.Contains(got, tc.want) {
				t.Fatalf("missing warning, got %q", got)
			}
			if strings.Contains(got, "test-secret-in-file") {
				t.Fatalf("warning leaked file contents: %q", got)
			}
			if a.settings != defaultSettings() {
				t.Fatalf("settings = %+v, want defaults", a.settings)
			}
		})
	}
}
func TestNewAppLoadsSavedEnginePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	relative := filepath.Join("engines", "stockfish-x")
	absolute := filepath.Join(dir, relative)
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"relative", relative, absolute},
		{"absolute", absolute, absolute},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := defaultSettings()
			settings.Engine = tc.path
			if err := atomicJSON(filepath.Join(dir, "settings.json"), settings); err != nil {
				t.Fatal(err)
			}
			if got := newApp(dir).settings.Engine; got != tc.want {
				t.Fatalf("engine = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSecretsNeverPersistOrReturn(t *testing.T) {
	dir := t.TempDir()
	a := newApp(dir)
	s := defaultSettings()
	s.APIKey = "test-super-secret-key"
	status, data := request(t, a, "POST", "/api/settings", s)
	if status != 200 {
		t.Fatal(string(data))
	}
	status, data = request(t, a, "GET", "/api/state", nil)
	if status != 200 || bytes.Contains(data, []byte(s.APIKey)) {
		t.Fatal("key leaked in state")
	}
	saved, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if bytes.Contains(saved, []byte(s.APIKey)) {
		t.Fatal("key written to disk")
	}
	if newApp(dir).settings.APIKey != "" {
		t.Fatal("key survived restart")
	}
	status, _ = request(t, a, "POST", "/api/settings", map[string]any{"provider": "builtin", "clear_key": true})
	if status != 200 || a.settings.APIKey != "" {
		t.Fatal("forget key failed")
	}
}
func TestProfileSaveLoadExport(t *testing.T) {
	a := newApp(t.TempDir())
	p := fixture(t)
	if err := a.saveProfile(p); err != nil {
		t.Fatal(err)
	}
	status, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"})
	if status != 200 || a.current == nil {
		t.Fatal(string(data))
	}
	status, data = request(t, a, "GET", "/api/export", nil)
	var copy profile
	if json.Unmarshal(data, &copy) != nil || status != 200 || copy.Username != p.Username {
		t.Fatal(string(data))
	}
	if len(a.profiles()) != 1 {
		t.Fatal(a.profiles())
	}
	status, _ = request(t, a, "POST", "/api/load", map[string]string{"username": "../settings"})
	if status != 400 {
		t.Fatal("accepted traversal")
	}
}
func TestLoadMissingPlayer(t *testing.T) {
	a := newApp(t.TempDir())
	code, _ := request(t, a, "POST", "/api/load", map[string]string{"username": "absent"})
	if code != 404 {
		t.Fatal(code)
	}
}
func TestDeleteProfile(t *testing.T) {
	a := newApp(t.TempDir())
	if err := a.saveProfile(fixture(t)); err != nil {
		t.Fatal(err)
	}
	games := filepath.Join(a.dir, "games", "chesscom", "target.json")
	if err := atomicJSON(games, sample{}); err != nil {
		t.Fatal(err)
	}
	if status, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"}); status != 200 {
		t.Fatal(string(data))
	}
	status, data := request(t, a, "POST", "/api/delete", map[string]string{"username": "Target"})
	if status != 200 || a.current != nil || len(a.profiles()) != 0 {
		t.Fatal(status, string(data))
	}
	if _, err := os.Stat(games); !os.IsNotExist(err) {
		t.Fatal("games file not removed")
	}
	if status, _ = request(t, a, "POST", "/api/delete", map[string]string{"username": "target"}); status != 404 {
		t.Fatal(status)
	}
	if status, _ = request(t, a, "POST", "/api/delete", map[string]string{"username": "../etc"}); status != 400 {
		t.Fatal("accepted traversal")
	}
}
func TestNoProfileEndpoints(t *testing.T) {
	a := newApp(t.TempDir())
	for _, path := range []string{"coach", "play", "drill"} {
		t.Run(path, func(t *testing.T) {
			code, _ := request(t, a, "POST", "/api/"+path, map[string]any{})
			if code != 400 {
				t.Fatal(code)
			}
		})
	}
}
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
func expectKeys(t *testing.T, name string, got map[string]any, want ...string) {
	t.Helper()
	if keys := sortedKeys(got); !slices.Equal(keys, want) {
		t.Fatalf("%s keys = %v, want %v", name, keys, want)
	}
}
func TestStateJSONKeys(t *testing.T) {
	a := newApp(t.TempDir())
	if err := a.saveProfile(fixture(t)); err != nil {
		t.Fatal(err)
	}
	state := func() map[string]any {
		t.Helper()
		status, data := request(t, a, "GET", "/api/state", nil)
		var got map[string]any
		if status != 200 || json.Unmarshal(data, &got) != nil {
			t.Fatal(status, string(data))
		}
		return got
	}
	top := []string{"board", "engine_installed", "engine_release", "engine_release_pinned", "has_key", "job", "profile", "profiles", "settings"}
	got := state()
	expectKeys(t, "no profile state", got, top...)
	if profile, ok := got["profile"]; !ok || profile != nil {
		t.Fatalf("profile = %v, want null", profile)
	}
	if status, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"}); status != 200 {
		t.Fatal(status, string(data))
	}
	got = state()
	expectKeys(t, "state", got, top...)
	board, ok := got["board"].(map[string]any)
	if !ok {
		t.Fatalf("board = %T, want object", got["board"])
	}
	expectKeys(t, "board", board, "check", "fen", "history", "human", "last_move", "legal", "message", "outcome", "turn")
	if history, ok := board["history"].([]any); !ok || len(history) != 0 || board["last_move"] != "" {
		t.Fatalf("history = %v, last_move = %v, want [] and empty", board["history"], board["last_move"])
	}
	profile, ok := got["profile"].(map[string]any)
	if !ok {
		t.Fatalf("profile = %T, want object", got["profile"])
	}
	expectKeys(t, "profile", profile, "analysed_moves", "games", "headline", "leaks", "notes", "openings", "puzzle_count", "record", "username")
	if leaks, ok := profile["leaks"].([]any); !ok || len(leaks) != 0 || profile["headline"] != "" {
		t.Fatalf("headline = %v, leaks = %v, want empty and []", profile["headline"], profile["leaks"])
	}

	p := fixture(t)
	drill := puzzle{FEN: chess.StartingPosition().String(), Best: "e2e4", Loss: 200, Phase: "opening", Kind: "hanging_piece"}
	p.Puzzles = []puzzle{drill, drill}
	if err := a.saveProfile(p); err != nil {
		t.Fatal(err)
	}
	if status, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"}); status != 200 {
		t.Fatal(status, string(data))
	}
	profile, ok = state()["profile"].(map[string]any)
	if !ok {
		t.Fatal("profile missing after reload")
	}
	wantLeaks := []any{"You lose the most points in the opening (2/2 mistakes)", "2 mistakes were hung pieces"}
	if leaks, ok := profile["leaks"].([]any); !ok || !slices.Equal(leaks, wantLeaks) || profile["headline"] != "Hung pieces in the opening" {
		t.Fatalf("headline = %v, leaks = %v", profile["headline"], profile["leaks"])
	}
}

// TestStateEngineRelease also covers #157: an install from an older
// stockfishTag reports an update until the engine is installed again.
func TestStateEngineRelease(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir("engines", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("engines", "Stockfish-RELEASE.txt"), []byte("sf_old"), 0600); err != nil {
		t.Fatal(err)
	}
	installed, err := filepath.Abs(localEngine())
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(dir)
	for _, tc := range []struct{ name, engine, want string }{
		{"installed by the app", installed, "sf_old"},
		{"custom engine", filepath.Join(dir, "custom", "stockfish"), ""},
		{"custom engine in engines", filepath.Join(filepath.Dir(installed), "stockfish-custom"), ""},
		{"no engine", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.settings.Engine = tc.engine
			code, data := request(t, a, "GET", "/api/state", nil)
			var got map[string]any
			if err := json.Unmarshal(data, &got); code != 200 || err != nil || got["engine_release"] != tc.want || got["engine_release_pinned"] != stockfishTag {
				t.Fatalf("/api/state = %d %s, want release %q and pinned %q", code, data, tc.want, stockfishTag)
			}
		})
	}
	path, err := installArchive(t, ".zip", zipArchive("stockfish/stockfish-test", "engine"))
	if err != nil || !strings.EqualFold(path, installed) {
		t.Fatalf("install = %q, %v, want %q", path, err, installed)
	}
	a.settings.Engine = installed
	code, data := request(t, a, "GET", "/api/state", nil)
	var got stateResponse
	if err := json.Unmarshal(data, &got); code != 200 || err != nil || got.EngineRelease != stockfishTag {
		t.Fatalf("/api/state after reinstall = %d %s, want release %q", code, data, stockfishTag)
	}
}
func TestDrillWrongCorrectReveal(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Loss: 200}}
	for _, tc := range []struct {
		name, move                string
		reveal, correct, solution bool
	}{{"initial", "", false, false, false}, {"wrong", "d4", false, false, false}, {"correct", "e4", false, true, true}, {"reveal", "", true, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": tc.move, "reveal": tc.reveal})
			var v map[string]any
			json.Unmarshal(data, &v)
			if code != 200 || v["correct"] != tc.correct || (v["solution"] != nil) != tc.solution {
				t.Fatal(code, string(data))
			}
			want := []string{"correct", "fen", "legal", "loss", "message", "next"}
			if tc.solution {
				want = append(want, "solution")
			}
			if tc.correct {
				want = slices.Insert(want, 2, "last_move")
			}
			want = append(want, "solved_count", "win_drop")
			if got := slices.Sorted(maps.Keys(v)); !slices.Equal(got, want) {
				t.Fatalf("keys = %v, want %v", got, want)
			}
		})
	}
	code, _ := request(t, a, "POST", "/api/drill", map[string]any{"index": -1})
	if code != 400 {
		t.Fatal(code)
	}
}

func TestDrillCorrectCaptureStaysOnBoard(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	// White queen on e4 can capture the pawn on d5.
	fen := "4k3/8/8/3p4/4Q3/8/8/4K3 w - - 0 1"
	a.current.Puzzles = []puzzle{{FEN: fen, Best: "e4d5", Loss: 200}}
	code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": "e4e5"})
	var wrong drillResponse
	if err := json.Unmarshal(data, &wrong); code != 200 || err != nil || wrong.Correct || wrong.Fen != fen || len(wrong.Legal) == 0 || wrong.LastMove != "" {
		t.Fatalf("wrong move = %d %s, want original position ready for another try", code, data)
	}
	code, data = request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": "e4d5"})
	var got drillResponse
	if err := json.Unmarshal(data, &got); code != 200 || err != nil || !got.Correct {
		t.Fatalf("correct capture = %d %s", code, data)
	}
	if got.LastMove != "e4d5" || len(got.Legal) != 0 || got.Solution != "Qxd5" {
		t.Fatalf("correct capture = %+v, want last_move e4d5, no legal moves, solution Qxd5", got)
	}
	if !strings.HasPrefix(got.Fen, "4k3/8/8/3Q4/8/8/8/4K3 ") {
		t.Fatalf("fen after capture = %q, want queen on d5 and pawn gone", got.Fen)
	}
}

func TestDrillSendsTags(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Phase: "middlegame", Kind: "hanging_piece", WinDrop: 18}}
	code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0})
	var got drillResponse
	if err := json.Unmarshal(data, &got); code != 200 || err != nil || got.Phase != "middlegame" || got.Kind != "hanging_piece" || got.WinDrop != 18 {
		t.Fatalf("/api/drill = %d %s, want phase middlegame, kind hanging_piece and win_drop 18", code, data)
	}
}
func TestDrillProgressIsSaved(t *testing.T) {
	a := newApp(t.TempDir())
	p := fixture(t)
	p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4"}, {FEN: chess.StartingPosition().String(), Best: "d2d4"}}
	if err := a.saveProfile(p); err != nil {
		t.Fatal(err)
	}
	if code, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"}); code != 200 {
		t.Fatal(code, string(data))
	}
	for _, tc := range []struct {
		name, move   string
		reveal       bool
		code, seen   int
		solvedOnDisk bool
	}{
		{"fetch", "", false, 200, 0, false},
		{"reveal", "", true, 200, 0, false},
		{"illegal", "e2e5", false, 400, 0, false},
		{"unparseable", "nonsense", false, 400, 0, false},
		{"wrong", "d2d4", false, 200, 1, false},
		{"correct", "e2e4", false, 200, 2, true},
		{"wrong after solved", "d2d4", false, 200, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": tc.move, "reveal": tc.reveal})
			if code != tc.code {
				t.Fatal(code, string(data))
			}
			data, err := os.ReadFile(profilePath(a.dir, "", "target"))
			if err != nil {
				t.Fatal(err)
			}
			var saved profile
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			if q := saved.Puzzles[0]; q.Seen != tc.seen || q.Solved != tc.solvedOnDisk {
				t.Fatalf("saved seen = %d, solved = %v, want %d, %v", q.Seen, q.Solved, tc.seen, tc.solvedOnDisk)
			}
			if q := saved.Puzzles[1]; q.Seen != 0 || q.Solved {
				t.Fatalf("other drill changed: %+v", q)
			}
		})
	}
	if code, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"}); code != 200 || a.current.Puzzles[0].Seen != 3 || !a.current.Puzzles[0].Solved {
		t.Fatal(code, string(data))
	}
}
func TestDrillSaveFailureKeepsProgress(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4"}}
	// A file where the profiles folder belongs makes every save fail.
	if err := os.WriteFile(filepath.Join(a.dir, "profiles"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": "e2e4"})
	if q := a.current.Puzzles[0]; code != 400 || q.Seen != 0 || q.Solved {
		t.Fatal(code, string(data), q)
	}
}

// TestDrillDuringHint lets the race detector check that saving progress is
// safe while a hint reads the same drills.
func TestDrillDuringHint(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4"}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			request(t, a, "POST", "/api/hint", map[string]any{"mode": "drill", "index": 0})
		}
	}()
	for range 20 {
		if code, data := request(t, a, "POST", "/api/drill", map[string]any{"index": 0, "move": "e2e4"}); code != 200 {
			t.Error(code, string(data))
		}
	}
	<-done
}
func TestCorruptedDrillFENReturnsError(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = []puzzle{{FEN: "not a fen", Best: "e2e4", Loss: 200}}
	for _, path := range []string{"/api/hint", "/api/coach", "/api/drill"} {
		t.Run(path, func(t *testing.T) {
			code, data := request(t, a, "POST", path, map[string]any{"mode": "drill", "index": 0})
			if code != 400 || !strings.Contains(string(data), "drill position is invalid") {
				t.Fatal(code, string(data))
			}
		})
	}
}
func TestFailedEngineRollsBackHumanMove(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.settings.Engine = "missing-engine"
	before := a.game.FEN()
	code, _ := request(t, a, "POST", "/api/play", map[string]string{"move": "e4"})
	if code != 400 || a.game.FEN() != before {
		t.Fatal("human move was not rolled back")
	}
}
func TestBoardHistory(t *testing.T) {
	a := newApp(t.TempDir())
	for _, uci := range []string{"e2e4", "c7c5"} {
		m, err := legalMove(a.game.Position(), uci)
		if err != nil {
			t.Fatal(err)
		}
		a.game.Move(m)
	}
	status, data := request(t, a, "GET", "/api/state", nil)
	var got struct {
		Board struct {
			History  []map[string]string `json:"history"`
			LastMove string              `json:"last_move"`
		} `json:"board"`
	}
	if status != 200 || json.Unmarshal(data, &got) != nil {
		t.Fatal(status, string(data))
	}
	want := []map[string]string{
		{"san": "e4", "uci": "e2e4", "fen": "rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq e3 0 1"},
		{"san": "c5", "uci": "c7c5", "fen": "rnbqkbnr/pp1ppppp/8/2p5/4P3/8/PPPP1PPP/RNBQKBNR w KQkq c6 0 2"},
	}
	if len(got.Board.History) != len(want) {
		t.Fatalf("history = %v, want %v", got.Board.History, want)
	}
	for i := range want {
		if !maps.Equal(got.Board.History[i], want[i]) {
			t.Fatalf("history[%d] = %v, want %v", i, got.Board.History[i], want[i])
		}
	}
	if got.Board.LastMove != "c7c5" {
		t.Fatalf("last_move = %q, want c7c5", got.Board.LastMove)
	}
}

func TestBoardCheck(t *testing.T) {
	start := chess.StartingPosition().String()
	for _, tc := range []struct {
		name  string
		fen   string
		moves []string
		want  string
	}{
		{"start", start, nil, ""},
		{"after a quiet move", start, []string{"e2e4"}, ""},
		{"after a checking move", start, []string{"e2e4", "f7f5", "d1h5"}, "e8"},
		{"check blocked", start, []string{"e2e4", "f7f5", "d1h5", "g7g6"}, ""},
		{"checkmate", start, []string{"f2f3", "e7e5", "g2g4", "d8h4"}, "e1"},
		{"check by a pinned knight", "4k3/8/8/8/8/2n5/3K4/4R3 b - - 0 1", []string{"c3e4"}, "d2"},
		{"king blocks its own bishop", "5b2/3k4/8/8/8/K7/8/8 b - - 0 1", []string{"d7e7"}, ""},
		{"promotion", "4k3/P7/8/8/8/8/8/4K3 w - - 0 1", []string{"a7a8q"}, "e8"},
		{"stalemate", "7k/8/6K1/8/8/8/5Q2/8 w - - 0 1", []string{"f2f7"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp(t.TempDir())
			game, err := gameAt(tc.fen)
			if err != nil {
				t.Fatal(err)
			}
			a.game = game
			for _, uci := range tc.moves {
				m, err := legalMove(a.game.Position(), uci)
				if err != nil {
					t.Fatal(err)
				}
				a.game.Move(m)
			}
			if got := a.board("").Check; got != tc.want {
				t.Fatalf("check = %q, want %q", got, tc.want)
			}
		})
	}
}
func TestPlayColor(t *testing.T) {
	for _, tc := range []struct {
		color  string
		status int
		human  chess.Color
		moves  int
	}{
		{"white", 200, chess.White, 0},
		{"", 200, chess.White, 0},
		{"black", 200, chess.Black, 1},
		{"purple", 400, chess.Black, 1},
		{"White", 400, chess.Black, 1},
	} {
		t.Run(tc.color, func(t *testing.T) {
			a := newApp(t.TempDir())
			a.current = fixture(t)
			a.game.Move(a.game.ValidMoves()[0])
			a.human = chess.Black
			code, data := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": tc.color})
			if code != tc.status || a.human != tc.human || len(a.game.Moves()) != tc.moves {
				t.Fatal(code, string(data), a.human, len(a.game.Moves()))
			}
			if code == 400 && !strings.Contains(string(data), "color must be white or black") {
				t.Fatal(string(data))
			}
		})
	}
}
func TestInvalidMoveDoesNotChangeBoard(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	code, _ := request(t, a, "POST", "/api/play", map[string]string{"move": "e2e5"})
	if code != 400 || len(a.game.Moves()) != 0 {
		t.Fatal(code)
	}
}
func TestBusyJobCannotOverlap(t *testing.T) {
	a := newApp(t.TempDir())
	a.job.Busy = true
	if e := a.begin("second", func(context.Context) error { return nil }); e == nil {
		t.Fatal("overlapped jobs")
	}
	code, _ := request(t, a, "POST", "/api/settings", defaultSettings())
	if code != 400 {
		t.Fatal("settings changed during a task")
	}
}
func TestImportSavedProfileOffline(t *testing.T) {
	a := newApp(t.TempDir())
	p := fixture(t)
	data, _ := json.Marshal(p)
	a.settings.Engine = "missing-engine"
	if err := a.learn(context.Background(), "chesscom", "", nil, 0, "saved.json", string(data)); err != nil {
		t.Fatal(err)
	}
	if a.current.Username != "Target" {
		t.Fatal("not loaded")
	}
}
func TestIndexAnd404(t *testing.T) {
	a := newApp(t.TempDir())
	code, data := request(t, a, "GET", "/", nil)
	if code != 200 || !bytes.Contains(data, []byte(a.token)) || bytes.Contains(data, []byte("__TOKEN__")) {
		t.Fatal("index not served")
	}
	code, _ = request(t, a, "GET", "/unknown", nil)
	if code != 404 {
		t.Fatal(code)
	}
}
func TestStylesheet(t *testing.T) {
	a := newApp(t.TempDir())
	r := httptest.NewRequest("GET", "http://127.0.0.1:8765/app.css", nil)
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") || w.Body.String() != stylesheet {
		t.Fatal(w.Code, w.Header().Get("Content-Type"))
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !slices.Contains(strings.Split(csp, "; "), "style-src 'self'") || strings.Contains(csp, "'unsafe-inline'") {
		t.Fatalf("CSP must allow only the same-origin stylesheet: %q", csp)
	}
	if !strings.Contains(page, `<link rel="stylesheet" href="/app.css">`) || strings.Contains(page, "<style") || strings.Contains(page, "style=") {
		t.Fatal("index.html must link /app.css and have no inline styles")
	}
}
func TestSounds(t *testing.T) {
	a := newApp(t.TempDir())
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:8765"+path, nil))
		return w
	}
	for _, name := range []string{"Move", "Capture", "Check", "GenericNotify"} {
		w := get("/sounds/" + name + ".mp3")
		if w.Code != 200 || w.Header().Get("Content-Type") != "audio/mpeg" || !strings.HasPrefix(w.Body.String(), "ID3") {
			t.Fatalf("%s.mp3 = %d %q", name, w.Code, w.Header().Get("Content-Type"))
		}
	}
	for _, path := range []string{"/sounds/Unknown.mp3", "/sounds/", "/sounds/README.md", "/sounds/..%2findex.html"} {
		if w := get(path); w.Code != 404 {
			t.Fatalf("%s = %d", path, w.Code)
		}
	}
}
func TestThemeScript(t *testing.T) {
	a := newApp(t.TempDir())
	r := httptest.NewRequest("GET", "http://127.0.0.1:8765/theme.js", nil)
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") || w.Body.Len() == 0 {
		t.Fatalf("theme.js = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !slices.Contains(strings.Split(csp, "; "), "script-src 'self'") || strings.Contains(csp, "'unsafe-inline'") {
		t.Fatalf("CSP must allow only same-origin scripts: %q", csp)
	}
	script := strings.Index(page, `<script src="/theme.js"></script>`)
	body := strings.Index(page, "<body>")
	if script < 0 || body < 0 || script >= body {
		t.Fatal("theme script must run synchronously before the body")
	}
}
func TestSettingsValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		s     settings
		valid bool
	}{{"offline", settings{Provider: "builtin"}, true}, {"local", settings{Provider: "ollama", Endpoint: "http://127.0.0.1:11434"}, true}, {"HTTPS", settings{Provider: "api", Endpoint: "https://example.com/v1"}, true}, {"HTTP remote", settings{Provider: "api", Endpoint: "http://example.com/v1"}, false}, {"embedded credentials", settings{Provider: "api", Endpoint: "https://secret@example.com/v1"}, false}, {"query credential", settings{Provider: "api", Endpoint: "https://example.com?key=secret"}, false}, {"remote ollama", settings{Provider: "ollama", Endpoint: "https://example.com"}, false}, {"invalid provider", settings{Provider: "unknown"}, false},
		{"default engine options", settings{Provider: "builtin", EngineThreads: 0, EngineHashMB: 0}, true},
		{"lowest engine options", settings{Provider: "builtin", EngineThreads: 1, EngineHashMB: 1}, true},
		{"highest engine options", settings{Provider: "builtin", EngineThreads: maxEngineThreads, EngineHashMB: maxEngineHashMB}, true},
		{"negative threads", settings{Provider: "builtin", EngineThreads: -1}, false},
		{"too many threads", settings{Provider: "builtin", EngineThreads: maxEngineThreads + 1}, false},
		{"negative hash", settings{Provider: "builtin", EngineHashMB: -1}, false},
		{"hash too large", settings{Provider: "builtin", EngineHashMB: maxEngineHashMB + 1}, false},
		{"API provider checks threads", settings{Provider: "api", Endpoint: "https://example.com/v1", EngineThreads: maxEngineThreads + 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (validSettings(tc.s) == nil) != tc.valid {
				t.Fatal(tc.s)
			}
		})
	}
}
func TestEnginePathValidation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "stockfish")
	if err := os.WriteFile(file, nil, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		status     int
	}{
		{"empty", "", 200},
		{"existing file", file, 200},
		{"missing file", filepath.Join(dir, "missing"), 400},
		{"directory", dir, 400},
		{"relative path", "stockfish", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp(t.TempDir())
			a.settings.Engine = "unchanged"
			code, data := request(t, a, "POST", "/api/settings", settings{Provider: "builtin", Engine: tc.path})
			if code != tc.status {
				t.Fatal(code, string(data))
			}
		})
	}
	// A saved path that predates validation still saves when left unchanged.
	a := newApp(t.TempDir())
	a.settings.Engine = filepath.Join("engines", "stockfish-local")
	if code, data := request(t, a, "POST", "/api/settings", settings{Provider: "builtin", Engine: a.settings.Engine}); code != 200 {
		t.Fatal(code, string(data))
	}
}
func TestDiskModelDiscovery(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"registry.ollama.ai/library/llama3.1/8b", "registry.ollama.ai/library/qwen3/latest"} {
		path := filepath.Join(root, "manifests", filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(path), 0700)
		os.WriteFile(path, []byte("{}"), 0600)
	}
	models := diskModels(root)
	if strings.Join(models, ",") != "llama3.1:8b,qwen3:latest" {
		t.Fatal(models)
	}
}
func TestModelFolderUsesDefaultStoreForInstallFolder(t *testing.T) {
	store := t.TempDir()
	t.Setenv("OLLAMA_MODELS", store)
	install := t.TempDir()
	name := "ollama"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	os.WriteFile(filepath.Join(install, name), nil, 0600)
	if got := modelFolder(install); got != store {
		t.Fatalf("modelFolder(%q) = %q, want %q", install, got, store)
	}
}
func TestOllamaDiscoveryAndCoach(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			fmt.Fprint(w, `{"models":[{"name":"local:8b"}]}`)
			return
		}
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		if in["model"] != "local:8b" {
			t.Error(in)
		}
		fmt.Fprint(w, `{"response":"Practice tactical replies."}`)
	}))
	defer server.Close()
	s := settings{Provider: "ollama", Endpoint: server.URL, Model: "local:8b"}
	names, _ := detectModels(context.Background(), s)
	if len(names) != 1 || names[0] != "local:8b" {
		t.Fatal(names)
	}
	answer, e := coach(context.Background(), fixture(t), s)
	if e != nil || answer != "Practice tactical replies" {
		t.Fatal(answer, e)
	}
}
func TestAPIDiscoveryAndCoach(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-key" {
			t.Error("missing key")
		}
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"coach-model"}]}`)
		case "/v1/chat/completions":
			fmt.Fprint(w, `{"choices":[{"message":{"content":"Review your openings."}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := settings{Provider: "api", Endpoint: server.URL + "/v1", Model: "coach-model", APIKey: "private-key"}
	names, _ := detectModels(context.Background(), s)
	if len(names) != 1 || names[0] != "coach-model" {
		t.Fatal(names)
	}
	answer, e := coach(context.Background(), fixture(t), s)
	if e != nil || answer != "Review your openings" {
		t.Fatal(answer, e)
	}
}
func TestProviderErrorRedacted(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, "private-key echoed by remote")
	}))
	defer server.Close()
	s := settings{Provider: "api", Endpoint: server.URL, Model: "m", APIKey: "private-key"}
	_, e := coach(context.Background(), fixture(t), s)
	if e == nil || strings.Contains(e.Error(), "private-key") {
		t.Fatal(e)
	}
}
func TestProviderRedirectDoesNotForwardKey(t *testing.T) {
	called := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	s := settings{Provider: "api", Endpoint: source.URL, Model: "m", APIKey: "key"}
	if _, e := coach(context.Background(), fixture(t), s); e == nil || called {
		t.Fatal("followed redirect")
	}
}
func TestBuiltinCoachAndMissingModel(t *testing.T) {
	p := fixture(t)
	s := settings{Provider: "builtin"}
	answer, e := coach(context.Background(), p, s)
	if e != nil || !strings.Contains(answer, "Target") {
		t.Fatal(e)
	}
	s = settings{Provider: "ollama", Endpoint: "http://127.0.0.1:1"}
	if _, e = coach(context.Background(), p, s); e == nil {
		t.Fatal("missing model accepted")
	}
}
func TestInvalidEngine(t *testing.T) {
	if e, err := newEngine("no-such-stockfish", engineOptions{}); err == nil {
		e.Close()
		t.Fatal("missing executable accepted")
	}
}

func TestLearnEndpointRestoresOfflineProfile(t *testing.T) {
	a := newApp(t.TempDir())
	data, _ := json.Marshal(fixture(t))
	code, body := request(t, a, "POST", "/api/learn", map[string]any{"filename": "player.json", "content": string(data)})
	if code != 200 {
		t.Fatal(string(body))
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.mu.Lock()
		busy, failure, p := a.job.Busy, a.job.Error, a.current
		a.mu.Unlock()
		if !busy {
			if failure != "" || p == nil {
				t.Fatal(failure)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("offline import stalled")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPreviewReportsExistingProfile(t *testing.T) {
	a := newApp(t.TempDir())
	p := fixture(t)
	data, _ := json.Marshal(p)
	input := map[string]any{"filename": "player.json", "content": string(data)}
	for _, want := range []bool{false, true} {
		code, body := request(t, a, "POST", "/api/preview", input)
		var got map[string]bool
		if err := json.Unmarshal(body, &got); code != 200 || err != nil || !got["profile"] || got["exists"] != want {
			t.Fatalf("/api/preview = %d %s, want profile and exists %v", code, body, want)
		}
		if err := a.saveProfile(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMalformedEndpointBodies(t *testing.T) {
	a := newApp(t.TempDir())
	for _, endpoint := range []string{"settings", "learn", "load", "play", "drill"} {
		t.Run(endpoint, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://127.0.0.1:8765/api/"+endpoint, strings.NewReader("{"))
			r.Header.Set("X-StockLlama", a.token)
			w := httptest.NewRecorder()
			a.handler().ServeHTTP(w, r)
			if w.Code != 400 {
				t.Fatal(w.Code)
			}
		})
	}
}

func TestModelAndCoachEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"models":[{"name":"test:small"}]}`) }))
	defer server.Close()
	a := newApp(t.TempDir())
	a.settings = settings{Provider: "ollama", Endpoint: server.URL}
	code, data := request(t, a, "POST", "/api/models", map[string]any{})
	if code != 200 || !strings.Contains(string(data), "test:small") {
		t.Fatal(string(data))
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"message", "models"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("models response lost key %q: %s", key, data)
		}
	}
	if len(got) != 2 {
		t.Fatal("models response has unexpected keys", string(data))
	}
	if want := `{"message":"Connected. Models discovered from the running service.","models":["test:small"]}`; strings.TrimSpace(string(data)) != want {
		t.Fatal(string(data))
	}
	a.current = fixture(t)
	a.settings.Provider = "builtin"
	code, data = request(t, a, "POST", "/api/coach", map[string]any{})
	if code != 200 || !strings.Contains(string(data), "Target") {
		t.Fatal(string(data))
	}
}

func TestOllamaStartValidation(t *testing.T) {
	for _, s := range []settings{{Provider: "builtin"}, {Provider: "ollama", Endpoint: "http://127.0.0.1:11434"}, {Provider: "ollama", Endpoint: "http://127.0.0.1:11435", Folder: t.TempDir()}} {
		if cmd, e := startOllama(s); e == nil {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatal("accepted invalid Ollama configuration")
		}
	}
}

func TestDiskDiscoveryFallback(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "manifests", "registry.ollama.ai", "library", "local", "small")
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte("{}"), 0600)
	s := settings{Provider: "ollama", Endpoint: "http://127.0.0.1:1", Folder: root}
	names, message := detectModels(context.Background(), s)
	if len(names) != 1 || names[0] != "local:small" || !strings.Contains(message, "disk") {
		t.Fatal(names, message)
	}
}

func TestInvalidProviderResponses(t *testing.T) {
	for _, body := range []string{"not json", `{"choices":[]}`, `{"choices":[{"message":{"content":""}}]}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		_, err := coach(context.Background(), fixture(t), settings{Provider: "api", Endpoint: server.URL, Model: "test"})
		server.Close()
		if err == nil {
			t.Fatal("accepted empty/invalid model response")
		}
	}
}

func TestRealSparringEndpoints(t *testing.T) {
	path := os.Getenv("STOCKLLAMA_TEST_ENGINE")
	if path == "" {
		t.Skip("set STOCKLLAMA_TEST_ENGINE")
	}
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.settings.Engine = path
	code, data := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "black"})
	if code != 200 || !strings.Contains(string(data), "learned") {
		t.Fatal(code, string(data))
	}
	code, data = request(t, a, "POST", "/api/play", map[string]any{"move": "e5"})
	if code != 200 || len(a.game.Moves()) != 3 {
		t.Fatal(code, string(data))
	}
	a.current.Moves = map[string]map[string]int{}
	code, data = request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "black"})
	if code != 200 || !strings.Contains(string(data), "Stockfish fallback") {
		t.Fatal(code, string(data))
	}
}
func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true, "evil.example": false, "localhost.evil.example": false, "": false} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}
func TestCheckAddr(t *testing.T) {
	for address, ok := range map[string]bool{"127.0.0.1:8765": true, "localhost:8765": true, "[::1]:8765": true, "0.0.0.0:8765": false, "[::]:8765": false, ":8765": false, "127.0.0.1": false} {
		if err := checkAddr(address); (err == nil) != ok {
			t.Errorf("checkAddr(%q) = %v, want ok %v", address, err, ok)
		}
	}
}

// slowEngine blocks each search until the test sends on release.
type slowEngine struct {
	searching, release chan struct{}
	closed             atomic.Bool
}

func (e *slowEngine) Analyse(fen string, ms int) (evaluation, error) {
	e.searching <- struct{}{}
	<-e.release
	g, err := gameAt(fen)
	if err != nil {
		return evaluation{}, err
	}
	return evaluation{Move: g.ValidMoves()[0].String()}, nil
}
func (e *slowEngine) LimitedMove(fen string, ms, _ int) (string, error) {
	v, err := e.Analyse(fen, ms)
	return v.Move, err
}
func (e *slowEngine) TopMoves(string, int, int) ([]string, error) { return nil, nil }
func (e *slowEngine) Close()                                      { e.closed.Store(true) }

func expectQuickState(t *testing.T, a *app) {
	t.Helper()
	for _, path := range []string{"/api/state", "/api/progress"} {
		got := make(chan int, 1)
		go func() { code, _ := request(t, a, "GET", path, nil); got <- code }()
		select {
		case code := <-got:
			if code != 200 {
				t.Fatal(path, code)
			}
		// 2 s so loaded CI runners do not flake; the real hang is unbounded.
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked while the engine was busy", path)
		}
	}
}
func TestSlowEngineDoesNotBlockState(t *testing.T) {
	starting, started := make(chan struct{}), make(chan struct{})
	e := &slowEngine{searching: make(chan struct{}), release: make(chan struct{})}
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { starting <- struct{}{}; <-started; return e, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	p := fixture(t)
	p.Moves = map[string]map[string]int{}
	a.current = p
	a.settings.Engine = "fake-stockfish"

	done := make(chan int, 1)
	go func() {
		code, _ := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "black"})
		done <- code
	}()
	<-starting
	expectQuickState(t, a)
	close(started)
	<-e.searching
	expectQuickState(t, a)
	e.release <- struct{}{}
	if code := <-done; code != 200 || len(a.game.Moves()) != 1 {
		t.Fatal("play failed", code)
	}

	go func() { code, _ := request(t, a, "POST", "/api/hint", map[string]any{}); done <- code }()
	<-e.searching
	expectQuickState(t, a)
	e.release <- struct{}{}
	if code := <-done; code != 200 {
		t.Fatal("hint failed", code)
	}
}

type countEngine struct{ closed int }

func (e *countEngine) Analyse(fen string, ms int) (evaluation, error) {
	g, _ := gameAt(fen)
	return evaluation{Move: g.ValidMoves()[0].String()}, nil
}
func (e *countEngine) LimitedMove(fen string, ms, _ int) (string, error) {
	v, err := e.Analyse(fen, ms)
	return v.Move, err
}
func (e *countEngine) TopMoves(fen string, ms, n int) ([]string, error) {
	g, _ := gameAt(fen)
	var moves []string
	for _, m := range g.ValidMoves()[:min(n, len(g.ValidMoves()))] {
		moves = append(moves, m.String())
	}
	return moves, nil
}
func (e *countEngine) Close() { e.closed++ }

func TestPlayGameChangedDuringSearch(t *testing.T) {
	e := &slowEngine{searching: make(chan struct{}), release: make(chan struct{})}
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return e, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	p := fixture(t)
	p.Moves = map[string]map[string]int{}
	a.current = p
	a.settings.Engine = "fake"
	type res struct {
		code int
		body []byte
	}
	done := make(chan res, 1)
	go func() {
		c, b := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "black"})
		done <- res{c, b}
	}()
	<-e.searching
	if c, _ := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "white"}); c != 200 {
		t.Fatal("reset", c)
	}
	e.release <- struct{}{}
	r := <-done
	if r.code != 400 || !strings.Contains(string(r.body), "game changed") || len(a.game.Moves()) != 0 {
		t.Fatal(r.code, string(r.body), len(a.game.Moves()))
	}
}

func TestUndo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		human chess.Color
		moves []string
		keep  int
	}{
		{"no moves", chess.White, nil, 0},
		{"one full move", chess.White, []string{"e2e4", "e7e5"}, 0},
		{"keeps earlier moves", chess.White, []string{"e2e4", "e7e5", "g1f3", "b8c6"}, 2},
		{"black keeps the engine opening", chess.Black, []string{"e2e4"}, 1},
		{"black full move", chess.Black, []string{"e2e4", "e7e5", "g1f3"}, 1},
		{"human mates", chess.Black, []string{"f2f3", "e7e5", "g2g4", "d8h4"}, 3},
		{"engine mates", chess.White, []string{"f2f3", "e7e5", "g2g4", "d8h4"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp(t.TempDir())
			a.human = tc.human
			want := a.board("")
			for i, uci := range tc.moves {
				m, err := legalMove(a.game.Position(), uci)
				if err != nil {
					t.Fatal(err)
				}
				a.game.Move(m)
				if i+1 == tc.keep {
					want = a.board("")
				}
			}
			code, data := request(t, a, "POST", "/api/undo", map[string]any{})
			var got boardResponse
			if code != 200 || json.Unmarshal(data, &got) != nil {
				t.Fatal(code, string(data))
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("board = %+v, want %+v", got, want)
			}
		})
	}
}

func TestUndoDuringSearch(t *testing.T) {
	e := &slowEngine{searching: make(chan struct{}), release: make(chan struct{})}
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return e, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	p := fixture(t)
	p.Moves = map[string]map[string]int{}
	a.current = p
	a.settings.Engine = "fake"
	done := make(chan int, 1)
	go func() {
		code, _ := request(t, a, "POST", "/api/play", map[string]string{"move": "e4"})
		done <- code
	}()
	<-e.searching
	undo, _ := request(t, a, "POST", "/api/undo", map[string]any{})
	e.release <- struct{}{}
	if play := <-done; undo != 200 || play != 400 || len(a.game.Moves()) != 0 {
		t.Fatal(undo, play, len(a.game.Moves()))
	}
}

func TestEnginePathChangeRestarts(t *testing.T) {
	var started []string
	var engines []*countEngine
	old := startEngine
	startEngine = func(p string, _ engineOptions) (searchEngine, error) {
		started = append(started, p)
		e := &countEngine{}
		engines = append(engines, e)
		return e, nil
	}
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	a.settings.Engine = "one"
	fen := "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
	a.Analyse(fen, 1)
	a.Analyse(fen, 1)
	a.settings.Engine = "two"
	a.Analyse(fen, 1)
	if len(started) != 2 || started[1] != "two" || engines[0].closed != 1 {
		t.Fatal(started, engines[0].closed)
	}
	a.closeEngine()
	if engines[1].closed != 1 {
		t.Fatal("not closed")
	}
}

func TestEngineOptionsChangeRestarts(t *testing.T) {
	var started []engineOptions
	var engines []*countEngine
	old := startEngine
	startEngine = func(_ string, opt engineOptions) (searchEngine, error) {
		started = append(started, opt)
		e := &countEngine{}
		engines = append(engines, e)
		return e, nil
	}
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	a.settings.Engine = "one"
	fen := "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
	a.Analyse(fen, 1)
	a.Analyse(fen, 1)
	a.settings.EngineThreads, a.settings.EngineHashMB = 4, 256
	a.Analyse(fen, 1)
	want := []engineOptions{{Threads: 1, HashMB: 16}, {Threads: 4, HashMB: 256}}
	if !slices.Equal(started, want) || engines[0].closed != 1 {
		t.Fatal(started, engines[0].closed)
	}
	a.closeEngine()
}

func TestImportUsesEngineOptions(t *testing.T) {
	var got []engineOptions
	old := startEngine
	startEngine = func(_ string, opt engineOptions) (searchEngine, error) {
		got = append(got, opt)
		return nil, fmt.Errorf("no engine")
	}
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	a.settings.EngineThreads, a.settings.EngineHashMB = 8, 512
	if err := a.learn(context.Background(), "chesscom", "Target", nil, 0, "games.pgn", demo); err == nil {
		t.Fatal("import succeeded without an engine")
	}
	if !slices.Equal(got, []engineOptions{{Threads: 8, HashMB: 512}}) {
		t.Fatal(got)
	}
}

func TestSettingsSaveKeepsEngineOptions(t *testing.T) {
	a := newApp(t.TempDir())
	if a.settings.EngineThreads != 1 || a.settings.EngineHashMB != 16 {
		t.Fatalf("defaults = %d threads, %d MB", a.settings.EngineThreads, a.settings.EngineHashMB)
	}
	s := defaultSettings()
	s.EngineThreads, s.EngineHashMB = 4, 256
	if code, body := request(t, a, "POST", "/api/settings", s); code != 200 {
		t.Fatal(code, string(body))
	}
	// The settings form does not send the engine options.
	form := map[string]any{"provider": "builtin", "endpoint": s.Endpoint, "model": "", "folder": s.Folder, "engine": s.Engine, "api_key": "", "clear_key": false, "use_gpu": true}
	if code, body := request(t, a, "POST", "/api/settings", form); code != 200 {
		t.Fatal(code, string(body))
	}
	if a.settings.EngineThreads != 4 || a.settings.EngineHashMB != 256 {
		t.Fatalf("form save reset options to %d threads, %d MB", a.settings.EngineThreads, a.settings.EngineHashMB)
	}
	if got := newApp(a.dir).settings; got.EngineThreads != 4 || got.EngineHashMB != 256 {
		t.Fatalf("reload = %d threads, %d MB", got.EngineThreads, got.EngineHashMB)
	}
	for _, bad := range []map[string]any{{"provider": "builtin", "engine_threads": maxEngineThreads + 1}, {"provider": "builtin", "engine_hash_mb": -1}, {"provider": "builtin", "engine_threads": "4"}} {
		if code, _ := request(t, a, "POST", "/api/settings", bad); code != 400 {
			t.Fatalf("%v saved with code %d", bad, code)
		}
	}
	if a.settings.EngineThreads != 4 || a.settings.EngineHashMB != 256 {
		t.Fatal("rejected save changed settings")
	}
}

func TestNewAppRejectsSavedEngineOptionsOutOfBounds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"provider":"builtin","engine_threads":1000,"engine_hash_mb":64}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := newApp(dir).settings; got != defaultSettings() {
		t.Fatalf("settings = %+v, want defaults", got)
	}
}

func TestNewAppPrunesStaleSamples(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "games", "stale.json")
	fresh := filepath.Join(dir, "games", "fresh.json")
	staleSite := filepath.Join(dir, "games", "lichess", "stale.json")
	for _, path := range []string{stale, staleSite} {
		if err := atomicJSON(path, sample{Fetched: time.Now().Add(-25 * time.Hour).Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := atomicJSON(fresh, sample{Fetched: time.Now().Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	newApp(dir)
	for _, path := range []string{stale, staleSite} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale sample %s was kept: %v", path, err)
		}
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh sample was removed: %v", err)
	}
}

// profileJSON returns p as JSON with its site field set to site.
func profileJSON(t *testing.T, p *profile, site string) []byte {
	t.Helper()
	data, err := json.Marshal(p)
	var fields map[string]any
	if err == nil {
		err = json.Unmarshal(data, &fields)
	}
	if err != nil {
		t.Fatal(err)
	}
	fields["site"] = site
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// loadedSite loads a saved player and returns the site of the loaded profile.
func loadedSite(t *testing.T, a *app, body map[string]string) string {
	t.Helper()
	if status, data := request(t, a, "POST", "/api/load", body); status != 200 {
		t.Fatal(body, status, string(data))
	}
	status, data := request(t, a, "GET", "/api/export", nil)
	var exported struct {
		Site string `json:"site"`
	}
	if status != 200 || json.Unmarshal(data, &exported) != nil {
		t.Fatal(status, string(data))
	}
	return exported.Site
}

func TestSameNameOnBothSitesSavesTwoPlayers(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	siteTransport(t)
	a := newApp(t.TempDir())
	for _, site := range []string{"chesscom", "lichess"} {
		if code, data := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "site": site, "limit": 1}); code != 200 {
			t.Fatal(site, code, string(data))
		}
		if j := waitJob(t, a); j.Error != "" {
			t.Fatalf("%s job = %+v", site, j)
		}
	}
	for path, site := range map[string]string{"target.json": "chesscom", filepath.Join("lichess", "target.json"): "lichess"} {
		data, err := os.ReadFile(filepath.Join(a.dir, "profiles", path))
		var saved map[string]any
		if err != nil || json.Unmarshal(data, &saved) != nil || saved["site"] != site {
			t.Fatal(path, err, saved["site"])
		}
	}
	if got, want := a.profiles(), []string{"target", "target (Lichess)"}; !slices.Equal(got, want) {
		t.Fatalf("profiles = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		body map[string]string
		want string
	}{
		{map[string]string{"username": "target"}, "chesscom"},
		{map[string]string{"username": "Target", "site": "chesscom"}, "chesscom"},
		{map[string]string{"username": "target", "site": "lichess"}, "lichess"},
	} {
		if got := loadedSite(t, a, tc.body); got != tc.want {
			t.Fatalf("load %v gave site %q, want %q", tc.body, got, tc.want)
		}
	}
}

func TestImportedLichessProfileKeepsItsSite(t *testing.T) {
	a := newApp(t.TempDir())
	if err := a.saveProfile(fixture(t)); err != nil {
		t.Fatal(err)
	}
	if err := a.learn(context.Background(), "chesscom", "", nil, 0, "saved.json", string(profileJSON(t, fixture(t), "lichess"))); err != nil {
		t.Fatal(err)
	}
	if got, want := a.profiles(), []string{"target", "target (Lichess)"}; !slices.Equal(got, want) {
		t.Fatalf("profiles = %q, want %q", got, want)
	}
	if got := loadedSite(t, a, map[string]string{"username": "target"}); got != "" {
		t.Fatalf("imported player site = %q, want none", got)
	}
}

// The app imports a games file by previewing it and then learning without a
// file name, so the player is learned from the saved sample as Chess.com.
func TestImportedGamesFileSavedAsChessCom(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	if code, data := request(t, a, "POST", "/api/preview", map[string]any{"username": "Target", "filename": "games.pgn", "content": demo}); code != 200 {
		t.Fatal(code, string(data))
	}
	if code, data := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "limit": 1}); code != 200 {
		t.Fatal(code, string(data))
	}
	if j := waitJob(t, a); j.Error != "" {
		t.Fatalf("job = %+v", j)
	}
	data, err := os.ReadFile(filepath.Join(a.dir, "profiles", "target.json"))
	var saved map[string]any
	if err != nil || json.Unmarshal(data, &saved) != nil || saved["site"] != "chesscom" || saved["accounts"] != nil {
		t.Fatal(err, saved["site"], saved["accounts"])
	}
	if got, want := a.profiles(), []string{"target"}; !slices.Equal(got, want) {
		t.Fatalf("profiles = %q, want %q", got, want)
	}
}

// linkedGame is a synthetic game with the given extra tags and players.
func linkedGame(tags, white, black, date string) rawGame {
	return rawGame{PGN: tags + "[White \"" + white + "\"]\n[Black \"" + black + "\"]\n[UTCDate \"" + date + "\"]\n[UTCTime \"12:00:00\"]\n[Result \"1-0\"]\n\n1. e4 e5 2. Nf3 Nc6 1-0"}
}

func TestLearnFromLinkedAccounts(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	// A file game has no URL, so it is stored under both accounts with the same ID.
	shared := linkedGame("", "Alpha", "Beta", "2026.10.03")
	chesscom := []rawGame{linkedGame("[Link \"https://www.chess.com/game/live/1\"]\n", "Alpha", "Someone", "2026.10.01"), shared}
	lichess := []rawGame{linkedGame("[Site \"https://lichess.org/AbCd1234\"]\n", "Other", "Beta", "2026.10.02"), shared}
	if _, err := addToStore(a.dir, "chesscom", "Alpha", chesscom); err != nil {
		t.Fatal(err)
	}
	if _, err := addToStore(a.dir, "lichess", "Beta", lichess); err != nil {
		t.Fatal(err)
	}
	accounts := []map[string]string{{"site": "chesscom", "username": "Alpha"}, {"site": "lichess", "username": "Beta"}}
	if code, data := request(t, a, "POST", "/api/learn", map[string]any{"accounts": accounts, "limit": 50}); code != 200 {
		t.Fatal(code, string(data))
	}
	j := waitJob(t, a)
	if j.Error != "" {
		t.Fatalf("job = %+v", j)
	}
	if j.Message != "Ready" {
		t.Fatalf("message = %q with games for both accounts, want Ready", j.Message)
	}
	data, err := os.ReadFile(filepath.Join(a.dir, "profiles", "alpha.json"))
	var saved profile
	if err != nil || json.Unmarshal(data, &saved) != nil {
		t.Fatal(err, string(data))
	}
	want := []account{{"chesscom", "Alpha"}, {"lichess", "Beta"}}
	if saved.Games != 3 || saved.Skipped != 0 || saved.Username != "Alpha" || saved.Site != "chesscom" || !slices.Equal(saved.Accounts, want) {
		t.Fatalf("saved = %d games, %d skipped, %q on %q, accounts %v; want 3 games of Alpha on chesscom from %v", saved.Games, saved.Skipped, saved.Username, saved.Site, saved.Accounts, want)
	}
	// Beta lost the Lichess game as Black; the shared game counts once, for Alpha.
	if saved.Record["white_win"] != 2 || saved.Record["black_loss"] != 1 {
		t.Fatalf("record = %v, want 2 white wins and 1 black loss", saved.Record)
	}
}

func TestLearnWarnsAboutUnsyncedAccount(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	alpha, beta := account{"chesscom", "Alpha"}, account{"lichess", "Beta"}
	for _, tc := range []struct {
		synced []account
		want   string
	}{
		{[]account{alpha}, "No stored games for Beta on Lichess, so sync that account and build again to include them"},
		{[]account{beta}, "No stored games for Alpha on Chess.com, so sync that account and build again to include them"},
		{nil, "Task failed"},
	} {
		a := newApp(t.TempDir())
		for _, ac := range tc.synced {
			if _, err := addToStore(a.dir, ac.Site, ac.Username, []rawGame{linkedGame("", "Alpha", "Beta", "2026.10.03")}); err != nil {
				t.Fatal(err)
			}
		}
		if code, data := request(t, a, "POST", "/api/learn", map[string]any{"accounts": []account{alpha, beta}, "limit": 50}); code != 200 {
			t.Fatal(code, string(data))
		}
		j := waitJob(t, a)
		if j.Message != tc.want || (j.Error == "") != (tc.synced != nil) || (a.current == nil) != (tc.synced == nil) {
			t.Fatalf("synced %v: job = %+v, want message %q", tc.synced, j, tc.want)
		}
	}
}

func TestLearnRejectsInvalidAccounts(t *testing.T) {
	a := newApp(t.TempDir())
	ok := map[string]string{"site": "lichess", "username": "Beta"}
	for name, body := range map[string]map[string]any{
		"empty":          {"accounts": []any{}},
		"three":          {"accounts": []any{ok, ok, ok}},
		"no site":        {"accounts": []any{map[string]string{"username": "Beta"}}},
		"unknown site":   {"accounts": []any{map[string]string{"site": "fide", "username": "Beta"}}},
		"bad username":   {"accounts": []any{map[string]string{"site": "lichess", "username": "../x"}}},
		"not a list":     {"accounts": "Beta"},
		"with file":      {"accounts": []any{ok}, "filename": "games.pgn", "content": demo},
		"too many games": {"accounts": []any{ok}, "limit": 51},
	} {
		if code, data := request(t, a, "POST", "/api/learn", body); code == 200 {
			t.Fatalf("%s: status %d %s, want an error", name, code, data)
		}
	}
	if a.job.Busy {
		t.Fatal("an invalid request started a job")
	}
}

func TestProfileSavedBeforeSitesStillLoads(t *testing.T) {
	a := newApp(t.TempDir())
	data, err := json.Marshal(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"site"`)) {
		t.Fatal("legacy profile should have no site field")
	}
	if err := atomicWrite(filepath.Join(a.dir, "profiles", "target.json"), data); err != nil {
		t.Fatal(err)
	}
	if got, want := a.profiles(), []string{"target"}; !slices.Equal(got, want) {
		t.Fatalf("profiles = %q, want %q", got, want)
	}
	for _, body := range []map[string]string{{"username": "target"}, {"username": "target", "site": "chesscom"}} {
		if got := loadedSite(t, a, body); got != "" {
			t.Fatalf("load %v gave site %q", body, got)
		}
	}
	if status, _ := request(t, a, "POST", "/api/load", map[string]string{"username": "target", "site": "lichess"}); status != 404 {
		t.Fatal("loaded a Chess.com player as a Lichess player")
	}
}

func TestUnknownProfileSiteRejected(t *testing.T) {
	a := newApp(t.TempDir())
	if err := atomicWrite(filepath.Join(a.dir, "profiles", "target.json"), profileJSON(t, fixture(t), "fide")); err != nil {
		t.Fatal(err)
	}
	status, data := request(t, a, "POST", "/api/load", map[string]string{"username": "target"})
	if status != 400 || a.current != nil {
		t.Fatal("loaded a profile with an unknown site", status, string(data))
	}
	for _, site := range []string{"fide", "Lichess", "../x"} {
		for _, endpoint := range []string{"load", "delete"} {
			status, data := request(t, a, "POST", "/api/"+endpoint, map[string]string{"username": "target", "site": site})
			if status != 400 || !strings.Contains(string(data), "unknown site") {
				t.Fatal(endpoint, site, status, string(data))
			}
		}
	}
	if _, err := os.Stat(filepath.Join(a.dir, "profiles", "target.json")); err != nil {
		t.Fatal("delete with an unknown site removed a file", err)
	}
	if _, _, err := importData("saved.json", profileJSON(t, fixture(t), "fide")); err == nil {
		t.Fatal("imported a profile with an unknown site")
	}
}

func TestDeleteKeepsSameNameOnOtherSite(t *testing.T) {
	a := newApp(t.TempDir())
	for _, site := range []string{"chesscom", "lichess"} {
		if err := a.learn(context.Background(), "chesscom", "", nil, 0, "saved.json", string(profileJSON(t, fixture(t), site))); err != nil {
			t.Fatal(err)
		}
		if err := atomicJSON(samplePath(a.dir, site, "target"), sample{}); err != nil {
			t.Fatal(err)
		}
	}
	chesscomSample, lichessSample := samplePath(a.dir, "chesscom", "target"), samplePath(a.dir, "lichess", "target")
	if got := loadedSite(t, a, map[string]string{"username": "target"}); got != "chesscom" {
		t.Fatal(got)
	}
	status, data := request(t, a, "POST", "/api/delete", map[string]string{"username": "Target", "site": "lichess"})
	if status != 200 || a.current == nil {
		t.Fatal("deleting the Lichess player closed the Chess.com player", status, string(data))
	}
	if got, want := a.profiles(), []string{"target"}; !slices.Equal(got, want) {
		t.Fatalf("profiles = %q, want %q", got, want)
	}
	if _, err := os.Stat(lichessSample); !os.IsNotExist(err) {
		t.Fatal("Lichess games file not removed")
	}
	if _, err := os.Stat(chesscomSample); err != nil {
		t.Fatal("Chess.com games file removed with the Lichess player", err)
	}
	if status, _ = request(t, a, "POST", "/api/delete", map[string]string{"username": "target", "site": "lichess"}); status != 404 {
		t.Fatal(status)
	}
	status, data = request(t, a, "POST", "/api/delete", map[string]string{"username": "target"})
	if status != 200 || a.current != nil || len(a.profiles()) != 0 {
		t.Fatal(status, string(data))
	}
	if _, err := os.Stat(chesscomSample); !os.IsNotExist(err) {
		t.Fatal("Chess.com games file not removed")
	}
}

func downloadGames(t *testing.T, a *app, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("GET", "http://127.0.0.1:8765/api/games.pgn?"+query, nil)
	r.Header.Set("X-StockLlama", a.token)
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	return w
}

func TestDownloadStoredGames(t *testing.T) {
	a := newApp(t.TempDir())
	want := []rawGame{storeGame("AbCd1234"), storeGame("EfGh5678")}
	if _, err := addToStore(a.dir, "lichess", "Target", want); err != nil {
		t.Fatal(err)
	}
	w := downloadGames(t, a, "site=lichess&username=Target")
	if w.Code != 200 {
		t.Fatalf("status = %d %s, want 200", w.Code, w.Body)
	}
	if got := w.Header().Get("Content-Type"); got != "application/x-chess-pgn" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := w.Header().Get("Content-Disposition"); got != `attachment; filename="lichess-Target.pgn"` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	got, err := parsePGN(w.Body.String())
	if err != nil || len(got) != len(want) {
		t.Fatalf("parsePGN = %d games, %v; want %d", len(got), err, len(want))
	}
	for i := range want {
		if got[i].PGN != want[i].PGN {
			t.Fatalf("game %d PGN = %q, want %q", i, got[i].PGN, want[i].PGN)
		}
	}
}

func TestDownloadStoredGamesRejectsBadParameters(t *testing.T) {
	a := newApp(t.TempDir())
	if _, err := addToStore(a.dir, "lichess", "Target", []rawGame{storeGame("AbCd1234")}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"",
		"site=lichess",
		"username=Target",
		"site=&username=Target",
		"site=lichess&username=",
		"site=fide&username=Target",
		"site=Lichess&username=Target",
		"site=..&username=Target",
		"site=lichess/..&username=Target",
		"site=lichess%2F..&username=Target",
		"site=lichess&username=../x",
		"site=lichess&username=..%2F..%2Fsettings",
		"site=lichess&username=lichess/target",
		"site=lichess&username=..%5Ctarget",
		"site=lichess&username=target.pgn",
	} {
		if w := downloadGames(t, a, query); w.Code != 400 {
			t.Errorf("%q: status = %d %s, want 400", query, w.Code, w.Body)
		}
	}
}

func TestDownloadStoredGamesMissingAccount(t *testing.T) {
	a := newApp(t.TempDir())
	if _, err := addToStore(a.dir, "lichess", "Other", []rawGame{storeGame("AbCd1234")}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"site=lichess&username=Target", "site=chesscom&username=Other"} {
		w := downloadGames(t, a, query)
		if w.Code != 404 || !strings.Contains(w.Body.String(), "no stored games") {
			t.Errorf("%q: status = %d %s, want 404 with no stored games", query, w.Code, w.Body)
		}
	}
}

func TestSyncEndpoint(t *testing.T) {
	game := func(id string) string {
		return "[Event \"Synthetic\"]\n[Site \"https://lichess.org/" + id + "\"]\n[White \"Alpha\"]\n[Black \"Beta\"]\n[UTCDate \"2026.10.01\"]\n[UTCTime \"12:00:00\"]\n\n1. e4 e5 2. Nf3 Nc6 1-0"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, game("Synced01")+"\n\n"+game("Synced02")+"\n")
	}))
	defer server.Close()
	// Send the requests meant for lichess.org to the fake site.
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(server.URL, "http://")
		return http.DefaultTransport.RoundTrip(r)
	}))
	a := newApp(t.TempDir())
	if _, err := addToStore(a.dir, "lichess", "target", []rawGame{{PGN: game("Stored01")}}); err != nil {
		t.Fatal(err)
	}
	if code, body := request(t, a, "POST", "/api/sync", map[string]string{"site": "lichess", "username": "target"}); code != 200 {
		t.Fatal(code, string(body))
	}
	waitJob(t, a)
	_, body := request(t, a, "GET", "/api/state", nil)
	var state stateResponse
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatal(err)
	}
	if j := state.Job; j.Busy || j.Error != "" || j.Message != "Added 2 games (3 stored)" {
		t.Fatalf("job after sync = %+v", j)
	}
}

func TestSyncEndpointReportsUnfinishedSync(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, syncGame("Synced01", "10:00:00")+syncGame("Synced02", "11:00:00")[:120])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(server.URL, "http://")
		return http.DefaultTransport.RoundTrip(r)
	}))
	a := newApp(t.TempDir())
	if code, body := request(t, a, "POST", "/api/sync", map[string]string{"site": "lichess", "username": "target"}); code != 200 {
		t.Fatal(code, string(body))
	}
	waitJob(t, a)
	a.mu.Lock()
	j := a.job
	a.mu.Unlock()
	if want := "Added 1 games (1 stored) but the sync is not finished, so sync again to continue"; j.Busy || j.Error != "" || j.Message != want {
		t.Fatalf("job after a cut-off sync = %+v, want message %q", j, want)
	}
}

func TestSyncEndpointRejectsBadInput(t *testing.T) {
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request to %s", r.URL)
		return nil, fmt.Errorf("offline")
	}))
	a := newApp(t.TempDir())
	for _, in := range []map[string]string{
		{"site": "", "username": "target"},
		{"site": "fics", "username": "target"},
		{"site": "lichess", "username": ""},
		{"site": "chesscom", "username": "bad/user"},
	} {
		if code, _ := request(t, a, "POST", "/api/sync", in); code != 400 {
			t.Fatalf("sync %v returned %d; want 400", in, code)
		}
		a.mu.Lock()
		j := a.job
		a.mu.Unlock()
		if j.Busy || j.Message != "" {
			t.Fatalf("sync %v started a job: %+v", in, j)
		}
	}
}
