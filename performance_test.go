package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/notnil/chess"
)

type budgetEngine struct {
	calls   int
	budgets []int
}

func (e *budgetEngine) Analyse(fen string, ms int) (evaluation, error) {
	e.calls++
	e.budgets = append(e.budgets, ms)
	g, _ := gameAt(fen)
	moves := g.ValidMoves()
	v := evaluation{}
	if len(moves) > 0 {
		v.Move = moves[0].String()
	}
	return v, nil
}
func TestRepeatedPositionsReuseAnalysis(t *testing.T) {
	e := &budgetEngine{}
	p, err := buildProfile(context.Background(), []rawGame{{PGN: demo}, {PGN: demo}}, "Target", e, nil)
	if err != nil || p.Games != 2 {
		t.Fatal(p, err)
	}
	if e.calls > 8 {
		t.Fatalf("searched shared positions again %d", e.calls)
	}
	for _, ms := range e.budgets {
		if ms > 10 {
			t.Fatal("analysis exceeded fast search budget")
		}
	}
}

// longGame is a 60-move game with Target as the given colour.
func longGame(t *testing.T, color string) rawGame {
	t.Helper()
	g := chess.NewGame()
	for i := range 120 {
		moves := g.ValidMoves()
		if len(moves) == 0 {
			t.Fatal("game ended early at ply", i)
		}
		if err := g.Move(moves[i%len(moves)]); err != nil {
			t.Fatal(err)
		}
	}
	other := map[string]string{"White": "Black", "Black": "White"}[color]
	return rawGame{PGN: fmt.Sprintf("[%s \"Target\"]\n[%s \"Other\"]\n%s", color, other, g)}
}
func TestEveryMoveAnalysedAndAccurateProgress(t *testing.T) {
	for _, color := range []string{"White", "Black"} {
		t.Run(color, func(t *testing.T) {
			last, total := 0, 0
			p, err := buildProfile(context.Background(), []rawGame{longGame(t, color)}, "Target", &budgetEngine{}, func(done, n int, _ string) {
				if done < last || done > n {
					t.Fatal("invalid progress")
				}
				last, total = done, n
			})
			if err != nil {
				t.Fatal(err)
			}
			if p.Analysed != 60 || last != 60 || total != 60 {
				t.Fatal(p.Analysed, last, total)
			}
		})
	}
}
func TestLateGamesInFullBuildStayCached(t *testing.T) {
	long := longGame(t, "White")
	games := make([]rawGame, 50)
	for i := range games {
		// A different move number makes every position distinct; the last game repeats the one before.
		games[i].PGN = fmt.Sprintf("[FEN \"rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 %d\"]\n%s", 1+100*min(i, 48), long.PGN)
	}
	e := &fakeEngine{}
	if _, err := buildProfile(context.Background(), games, "Target", e, nil); err != nil {
		t.Fatal(err)
	}
	if want := 49 * 120; e.calls != want {
		t.Fatalf("searched %d positions, want %d", e.calls, want)
	}
}
func TestProgressMessageCountsGamesAndPositions(t *testing.T) {
	head := strings.Split(demo, "1. e4")[0]
	short := rawGame{PGN: head + "1. e4 e5 2. Nf3 1-0"}
	variant := rawGame{PGN: "[Variant \"Atomic\"]\n" + short.PGN}
	games := []rawGame{short, {PGN: demo, Rules: "chess960"}, variant, short, variant}
	var got []string
	_, err := buildProfile(context.Background(), games, "Target", &budgetEngine{}, func(done, total int, message string) {
		got = append(got, fmt.Sprintf("%d/%d %s", done, total, message))
	})
	if err != nil {
		t.Fatal(err)
	}
	// Skipped games keep their number but add no positions.
	want := []string{
		"0/8 Analysing game 1 of 5, 0 positions",
		"1/8 Analysing game 1 of 5, 1 positions",
		"2/8 Analysing game 1 of 5, 2 positions",
		"3/8 Analysing game 4 of 5, 3 positions",
		"4/8 Analysing game 4 of 5, 4 positions",
		"8/8 Analysing game 5 of 5, 4 positions",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("progress = %q, want %q", got, want)
	}
}
func TestRecommendationSkipsUnreadableGames(t *testing.T) {
	if r := recommendedGames([]rawGame{{PGN: demo}, {PGN: "1. e4 e4"}, {PGN: demo}}); r != 2 {
		t.Fatalf("recommended %d games, want 2", r)
	}
	if r := recommendedGames([]rawGame{{PGN: "1. e4 e4"}}); r != 1 {
		t.Fatalf("recommended %d games, want at least 1", r)
	}
}

// demoGamesTransport answers Chess.com and Lichess requests with n demo games.
func demoGamesTransport(t *testing.T, n int) {
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := strings.Repeat(demo+"\n\n", n)
		if r.URL.Host == "api.chess.com" {
			game := `{"pgn":` + strconv.Quote(demo) + `,"end_time":1}`
			body = `{"games":[` + strings.TrimSuffix(strings.Repeat(game+",", n), ",") + `]}`
			if strings.HasSuffix(r.URL.Path, "/archives") {
				body = `{"archives":["https://api.chess.com/pub/player/target/games/2026/01"]}`
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}))
}
func TestPreviewRecommendsUpToTwentyGames(t *testing.T) {
	for _, tc := range []struct{ games, available, recommended int }{{5, 5, 5}, {20, 20, 20}, {21, 21, 20}, {60, 50, 20}} {
		for name, input := range map[string]map[string]string{
			"chesscom": {"username": "Target"},
			"lichess":  {"username": "Target", "site": "lichess"},
			"file":     {"username": "Target", "filename": "games.pgn", "content": strings.Repeat(demo+"\n\n", tc.games)},
		} {
			t.Run(fmt.Sprintf("%s/%d games", name, tc.games), func(t *testing.T) {
				demoGamesTransport(t, tc.games)
				code, data := request(t, newApp(t.TempDir()), "POST", "/api/preview", input)
				var got previewResponse
				if err := json.Unmarshal(data, &got); code != 200 || err != nil {
					t.Fatal(code, string(data), err)
				}
				if got.Available != tc.available || got.Recommended != tc.recommended {
					t.Fatalf("preview = %+v, want %d available and %d recommended", got, tc.available, tc.recommended)
				}
			})
		}
	}
}
func TestLearnLimit(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	demoGamesTransport(t, 60)
	stored := make([]rawGame, 60)
	for i := range stored {
		stored[i] = linkedGame(fmt.Sprintf("[Link \"https://www.chess.com/game/live/%d\"]\n", i+1), "Target", "Other", "2026.10.01")
	}
	for name, input := range map[string]map[string]any{
		"username": {"username": "Target"},
		"accounts": {"accounts": []account{{"chesscom", "Target"}}},
	} {
		// Without a limit, learn uses the recommended number of games.
		for limit, want := range map[int]int{0: 20, 1: 1, 50: 50, 51: 0} {
			t.Run(fmt.Sprintf("%s/%d", name, limit), func(t *testing.T) {
				a := newApp(t.TempDir())
				if _, err := addToStore(a.dir, "chesscom", "Target", stored); err != nil {
					t.Fatal(err)
				}
				body := maps.Clone(input)
				body["limit"] = limit
				code, data := request(t, a, "POST", "/api/learn", body)
				if want == 0 {
					if code != 400 || !strings.Contains(string(data), "1–50 games") {
						t.Fatalf("learn = %d %s, want 400 naming the limit", code, data)
					}
					return
				}
				if code != 200 {
					t.Fatal(code, string(data))
				}
				if j := waitJob(t, a); j.Error != "" || a.current == nil || a.current.Games != want {
					t.Fatalf("job = %+v, want a profile of %d games", j, want)
				}
			})
		}
	}
}
func TestCachedGamesWorkOffline(t *testing.T) {
	a := newApp(t.TempDir())
	path := filepath.Join(a.dir, "games", "chesscom", "target.json")
	atomicJSON(path, sample{[]rawGame{{PGN: demo}}, time.Now().Unix(), false})
	games, cached, err := a.recent(context.Background(), "chesscom", "Target", false)
	if err != nil || !cached || len(games) != 1 {
		t.Fatal(games, cached, err)
	}
	code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target"})
	if code != 200 || !strings.Contains(string(data), `"recommended":1`) {
		t.Fatal(code, string(data))
	}
}
func TestPreviewImportKeepsChessComCacheClean(t *testing.T) {
	a := newApp(t.TempDir())
	code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target", "filename": "games.pgn", "content": demo})
	if code != 200 {
		t.Fatal(string(data))
	}
	games, cached, err := a.recent(context.Background(), "chesscom", "Target", true)
	if err != nil || !cached || len(games) != 1 || games[0].PGN != demo {
		t.Fatal("analysis did not reuse the imported sample", games, cached, err)
	}
	calls := 0
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		body := `{"games":[{"pgn":"downloaded","end_time":1}]}`
		if strings.HasSuffix(r.URL.Path, "/archives") {
			body = `{"archives":["https://api.chess.com/pub/player/target/games/2026/01"]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	code, data = request(t, a, "POST", "/api/preview", map[string]string{"username": "Target"})
	if code != 200 || !strings.Contains(string(data), `"cached":false`) || calls != 2 {
		t.Fatal("Chess.com fetch reused the imported file", code, string(data), calls)
	}
	games, cached, err = a.recent(context.Background(), "chesscom", "Target", true)
	if err != nil || !cached || len(games) != 1 || games[0].PGN != "downloaded" {
		t.Fatal("analysis did not use the downloaded sample", games, cached, err)
	}
}
func TestRecentKeepsSitesApart(t *testing.T) {
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"games":[{"pgn":"chesscom","end_time":1}]}`
		switch {
		case r.URL.Host == "lichess.org":
			body = demo
		case strings.HasSuffix(r.URL.Path, "/archives"):
			body = `{"archives":["https://api.chess.com/pub/player/alex/games/2026/01"]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}))
	a := newApp(t.TempDir())
	for site, pgn := range map[string]string{"chesscom": "chesscom", "lichess": demo} {
		games, cached, err := a.recent(context.Background(), site, "Alex", false)
		if err != nil || cached || len(games) != 1 || games[0].PGN != pgn {
			t.Fatal(site, games, cached, err)
		}
		var saved sample
		data, err := os.ReadFile(filepath.Join(a.dir, "games", site, "alex.json"))
		if err != nil || json.Unmarshal(data, &saved) != nil || len(saved.Games) != 1 || saved.Games[0].PGN != pgn {
			t.Fatal(site, string(data), err)
		}
	}
}
func TestRecentKeepsNewerGamesWhenOlderMonthFails(t *testing.T) {
	failing, requests := "/2026/01", 0
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		status, body := 200, `{"games":[{"pgn":"synthetic","end_time":1}]}`
		if strings.HasSuffix(r.URL.Path, "/archives") {
			base := "https://api.chess.com/pub/player/target/games"
			body = fmt.Sprintf(`{"archives":[%q,%q]}`, base+"/2026/01", base+"/2026/02")
		} else if strings.HasSuffix(r.URL.Path, failing) {
			status = 500
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}))
	a := newApp(t.TempDir())
	// The short sample is not saved, so the second call downloads again.
	for i := 1; i <= 2; i++ {
		games, cached, err := a.recent(context.Background(), "chesscom", "Target", false)
		if err != nil || cached || len(games) != 1 || requests != 3*i {
			t.Fatal(len(games), cached, requests, err)
		}
	}
	failing = "/2026/02"
	if _, _, err := a.recent(context.Background(), "chesscom", "Target", false); err == nil {
		t.Fatal("want an error when the newest month fails")
	}
	failing = "none"
	if games, _, err := a.recent(context.Background(), "chesscom", "Target", false); err != nil || len(games) != 2 {
		t.Fatal(len(games), err)
	}
}
func TestRecentRejectsUnknownSite(t *testing.T) {
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request to %s", r.URL)
		return nil, fmt.Errorf("no network")
	}))
	a := newApp(t.TempDir())
	for _, site := range []string{"", "fide", "Lichess"} {
		if _, _, err := a.recent(context.Background(), site, "alex", false); err == nil || err.Error() != "unknown site" {
			t.Fatal(site, err)
		}
	}
}

// siteTransport answers Chess.com and Lichess game requests and records the hosts asked.
func siteTransport(t *testing.T) *[]string {
	var hosts []string
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hosts = append(hosts, r.URL.Host)
		body := `{"games":[{"pgn":` + strconv.Quote(demo) + `,"end_time":1}]}`
		switch {
		case r.URL.Host == "lichess.org":
			body = demo
		case strings.HasSuffix(r.URL.Path, "/archives"):
			body = `{"archives":["https://api.chess.com/pub/player/target/games/2026/01"]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}))
	return &hosts
}
func TestPreviewSite(t *testing.T) {
	for _, tc := range []struct{ site, host, dir string }{{"", "api.chess.com", "chesscom"}, {"chesscom", "api.chess.com", "chesscom"}, {"lichess", "lichess.org", "lichess"}} {
		t.Run(tc.site, func(t *testing.T) {
			hosts := siteTransport(t)
			a := newApp(t.TempDir())
			code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target", "site": tc.site})
			if code != 200 || !strings.Contains(string(data), `"available":1`) {
				t.Fatal(code, string(data))
			}
			if len(*hosts) == 0 || (*hosts)[0] != tc.host {
				t.Fatal("fetched from", *hosts)
			}
			if _, err := os.Stat(filepath.Join(a.dir, "games", tc.dir, "target.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestLearnSite(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	for _, tc := range []struct{ site, host string }{{"", "api.chess.com"}, {"lichess", "lichess.org"}} {
		t.Run(tc.site, func(t *testing.T) {
			hosts := siteTransport(t)
			a := newApp(t.TempDir())
			code, data := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "site": tc.site, "limit": 1})
			if code != 200 {
				t.Fatal(code, string(data))
			}
			if j := waitJob(t, a); j.Error != "" || a.current == nil || a.current.Games != 1 {
				t.Fatalf("job = %+v", j)
			}
			if len(*hosts) == 0 || (*hosts)[0] != tc.host {
				t.Fatal("fetched from", *hosts)
			}
		})
	}
}

// Most players have fewer public games than the limit: learning still builds a
// profile from what there is, and no games at all gives a clear message.
func TestLearnFewerGamesThanLimit(t *testing.T) {
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return &countEngine{}, nil }
	t.Cleanup(func() { startEngine = old })
	for _, site := range []string{"chesscom", "lichess"} {
		for _, n := range []int{3, 0} {
			t.Run(fmt.Sprintf("%s/%d games", site, n), func(t *testing.T) {
				demoGamesTransport(t, n)
				a := newApp(t.TempDir())
				if n == 0 {
					code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target", "site": site})
					if code != 400 || !strings.Contains(string(data), "no recent standard games found") {
						t.Fatalf("preview = %d %s, want 400 with a clear message", code, data)
					}
				}
				code, data := request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "site": site, "limit": 50})
				if code != 200 {
					t.Fatal(code, string(data))
				}
				j := waitJob(t, a)
				if n == 0 {
					if j.Error != "no recent standard games found" || a.current != nil {
						t.Fatalf("job = %+v, want a clear no-games error", j)
					}
					return
				}
				if j.Error != "" || a.current == nil || a.current.Games != n {
					t.Fatalf("job = %+v, want a profile of %d games", j, n)
				}
			})
		}
	}
}
func TestUnknownSiteEndpoints(t *testing.T) {
	useTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request to %s", r.URL)
		return nil, fmt.Errorf("no network")
	}))
	a := newApp(t.TempDir())
	code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target", "site": "fide"})
	if code != 400 || !strings.Contains(string(data), "unknown site") {
		t.Fatal(code, string(data))
	}
	code, data = request(t, a, "POST", "/api/learn", map[string]any{"username": "Target", "site": "fide", "limit": 1})
	if code != 200 {
		t.Fatal(code, string(data))
	}
	if j := waitJob(t, a); j.Error != "unknown site" {
		t.Fatalf("job = %+v", j)
	}
}
func TestPrivatePathsAndSmallState(t *testing.T) {
	a := newApp(t.TempDir())
	a.settings.Folder = "private-user-folders"
	a.settings.Engine = "private-engine-location"
	a.current = fixture(t)
	code, data := request(t, a, "GET", "/api/state", nil)
	if code != 200 || strings.Contains(string(data), "private-user") || strings.Contains(string(data), "private-engine") || strings.Contains(string(data), `"moves"`) {
		t.Fatal("state exposed private paths or full learned move data")
	}
	code, data = request(t, a, "GET", "/api/settings", nil)
	if code != 200 || !strings.Contains(string(data), "private-user-folders") {
		t.Fatal("owner cannot view settings")
	}
	for _, endpoint := range []string{"state", "settings", "progress", "export", "hardware"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8765/api/"+endpoint, nil)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal("anonymous settings access", endpoint)
		}
	}
}
func TestLightweightProgressEndpoint(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.job = job{Busy: true, Percent: 53, Message: "Analysing moves"}
	code, data := request(t, a, "GET", "/api/progress", nil)
	if code != 200 || len(data) > 250 || !strings.Contains(string(data), `"percent":53`) {
		t.Fatal(code, string(data))
	}
}
func TestAdviceMatchesHistoricalMistake(t *testing.T) {
	p := fixture(t)
	g := chess.NewGame()
	for _, san := range []string{"e4", "e5", "Qh5", "Nc6", "Bc4", "Nf6"} {
		g.MoveStr(san)
	}
	p.Puzzles = []puzzle{{FEN: g.FEN(), Best: "h5f7", Played: "g8f6", Loss: 1000}}
	e := &budgetEngine{}
	text, err := positionAdvice(p, g.Position(), e)
	if err != nil || !strings.Contains(text, "Qxf7#") || !strings.Contains(text, "mate") || !strings.Contains(text, "saved game") || e.calls != 0 {
		t.Fatal(text, err)
	}
}
func TestAdviceReturnsNormalStockfishMove(t *testing.T) {
	e := &budgetEngine{}
	text, err := positionAdvice(fixture(t), chess.StartingPosition(), e)
	if err != nil || !strings.Contains(text, "Play ") || e.calls != 1 {
		t.Fatal(text, err)
	}
}
func TestShortCoachText(t *testing.T) {
	s := shortText(strings.Repeat("A word. → More: words; — ", 20))
	if len(strings.Fields(s)) > 40 || strings.ContainsAny(s, ".·:;→←↓…—") {
		t.Fatal(s)
	}
}
func TestGPUOptionAffectsOllamaPayload(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Options   map[string]int `json:"options"`
					KeepAlive string         `json:"keep_alive"`
				}
				json.NewDecoder(r.Body).Decode(&payload)
				n, present := payload.Options["num_gpu"]
				if enabled && present || !enabled && (!present || n != 0) {
					t.Error("GPU preference was ignored")
				}
				if payload.Options["num_predict"] > 80 || payload.KeepAlive != "30s" {
					t.Error("unbounded model resource settings")
				}
				fmt.Fprint(w, `{"response":"Play e4"}`)
			}))
			defer server.Close()
			_, err := coach(context.Background(), fixture(t), settings{Provider: "ollama", Endpoint: server.URL, Model: "local", UseGPU: enabled})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestGPUActiveRequiresSelectedModelVRAM(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"local","size_vram":1024}]}`)
	}))
	defer server.Close()
	s := settings{Provider: "ollama", Endpoint: server.URL, Model: "local"}
	g := gpuUsage(context.Background(), s)
	if !g.Active {
		t.Fatal("missed active GPU")
	}
	s.Model = "other"
	if gpuUsage(context.Background(), s).Active {
		t.Fatal("claimed GPU use for unloaded model")
	}
}
func TestNoPersonalPathsInSharedUI(t *testing.T) {
	for _, name := range []string{"ui/index.html", "ui/app.js", "README.md", "CONTRIBUTING.md"} {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(string(data)), `c:\users\`) || strings.Contains(strings.ToLower(string(data)), "/users/") {
			t.Fatal("shared content has a user directory", name)
		}
	}
}
func TestLearnedMoveNeedsNoEngineProcess(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.settings.Engine = "not-installed"
	code, data := request(t, a, "POST", "/api/play", map[string]any{"reset": true, "color": "black"})
	if code != 200 || a.playEngine != nil || !strings.Contains(string(data), "learned") {
		t.Fatal(code, string(data))
	}
}
func TestPreviewResponseKeys(t *testing.T) {
	a := newApp(t.TempDir())
	atomicJSON(filepath.Join(a.dir, "games", "chesscom", "target.json"), sample{[]rawGame{{PGN: demo}}, time.Now().Unix(), false})
	code, data := request(t, a, "POST", "/api/preview", map[string]string{"username": "Target"})
	if code != 200 {
		t.Fatal(code, string(data))
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"available", "cached", "recommended"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("preview response lost key %q: %s", key, data)
		}
	}
	if len(got) != 3 {
		t.Fatal("preview response has unexpected keys", string(data))
	}
	if want := `{"available":1,"cached":true,"recommended":1}`; strings.TrimSpace(string(data)) != want {
		t.Fatal(string(data))
	}
}
