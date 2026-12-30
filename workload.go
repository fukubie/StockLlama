package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type sample struct {
	Games   []rawGame `json:"games"`
	Fetched int64     `json:"fetched"`
	File    bool      `json:"file,omitempty"`
}

// sampleTTL is how long a saved sample is reused before it is stale.
const sampleTTL = 24 * time.Hour

// pruneSamples removes saved samples in dir/games and its site folders that
// are older than sampleTTL. Files it cannot read or parse are left alone.
func pruneSamples(dir string) {
	paths, _ := filepath.Glob(filepath.Join(dir, "games", "*.json"))
	nested, _ := filepath.Glob(filepath.Join(dir, "games", "*", "*.json"))
	for _, path := range append(paths, nested...) {
		var saved sample
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &saved) == nil && time.Since(time.Unix(saved.Fetched, 0)) >= sampleTTL {
			_ = os.Remove(path)
		}
	}
}

// samplePath is where the recent-games sample for username on site is saved.
func samplePath(dir, site, username string) string {
	return filepath.Join(dir, "games", site, strings.ToLower(username)+".json")
}

// recent returns the saved sample for username on site ("chesscom" or
// "lichess") when it is fresh, otherwise downloads recent games from that
// site. A sample saved from a file import is reused only when allowFile is
// set, so imports never stand in for downloads.
func (a *app) recent(ctx context.Context, site, username string, allowFile bool) ([]rawGame, bool, error) {
	fetch, base := fetchGames, "https://api.chess.com/pub/player"
	switch site {
	case "chesscom":
	case "lichess":
		fetch, base = fetchLichessGames, "https://lichess.org"
	default:
		return nil, false, fmt.Errorf("unknown site")
	}
	if !usernameRE.MatchString(username) {
		return nil, false, fmt.Errorf("enter a valid username")
	}
	path := samplePath(a.dir, site, username)
	var saved sample
	if data, e := os.ReadFile(path); e == nil && json.Unmarshal(data, &saved) == nil && len(saved.Games) > 0 && (allowFile || !saved.File) && time.Since(time.Unix(saved.Fetched, 0)) < sampleTTL {
		return saved.Games, true, nil
	}
	games, err := fetch(ctx, apiClient, base, username, maxAnalyseGames)
	if err != nil {
		if len(games) > 0 && ctx.Err() == nil {
			// Only an older month failed. Do not save the short sample, so the next fetch tries again.
			return games, false, nil
		}
		return nil, false, err
	}
	if len(games) == 0 {
		return nil, false, fmt.Errorf("no recent standard games found")
	}
	if err = atomicJSON(path, sample{games, time.Now().Unix(), false}); err != nil {
		return nil, false, fmt.Errorf("cannot save recent games")
	}
	return games, false, nil
}

// maxAnalyseGames caps the /api/learn limit and the games kept in a sample.
const maxAnalyseGames = 50

// recommendedGames is how many games to analyse by default: up to 20 readable ones.
func recommendedGames(games []rawGame) int {
	count := 0
	for _, raw := range games {
		if _, err := readPGN(raw.PGN); err != nil {
			continue
		}
		count++
		if count == 20 {
			break
		}
	}
	return max(1, count)
}

// startEngine starts an engine for play or analysis. Tests replace it with a fake.
var startEngine = func(path string, opt engineOptions) (searchEngine, error) {
	e, err := newEngine(path, opt)
	if err != nil {
		return nil, err
	}
	return e, nil
}

// Analyse searches with the shared play engine.
func (a *app) Analyse(fen string, ms int) (v evaluation, err error) {
	err = a.withEngine(func(e searchEngine) error { v, err = e.Analyse(fen, ms); return err })
	return v, err
}

// TopMoves lists up to n UCI moves, best first, with the shared play engine.
func (a *app) TopMoves(fen string, ms, n int) (moves []string, err error) {
	err = a.withEngine(func(e searchEngine) error { moves, err = e.TopMoves(fen, ms, n); return err })
	return moves, err
}

// LimitedMove picks a move at about the given rating with the shared play engine.
func (a *app) LimitedMove(fen string, ms, rating int) (move string, err error) {
	err = a.withEngine(func(e searchEngine) error { move, err = e.LimitedMove(fen, ms, rating); return err })
	return move, err
}

// withEngine runs search with the shared play engine and starts it on first use.
// Callers must not hold a.mu. a.mu and a.engineMu are never held together.
func (a *app) withEngine(search func(searchEngine) error) error {
	a.mu.Lock()
	path, opt := a.settings.Engine, a.settings.engineOptions()
	a.mu.Unlock()
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if a.playEngine != nil && (a.playPath != path || a.playOptions != opt) {
		slog.Info("engine restarting", "reason", "settings changed")
		a.playEngine.Close()
		a.playEngine = nil
	}
	if a.playEngine == nil {
		e, err := startEngine(path, opt)
		if err != nil {
			return err
		}
		a.playEngine, a.playPath, a.playOptions = e, path, opt
	}
	err := search(a.playEngine)
	if err != nil {
		// Searches return only fixed text and pipe errors, so err is safe to log.
		slog.Error("engine search failed, restarting on next use", "cause", err)
		a.playEngine.Close()
		a.playEngine = nil
	}
	return err
}

// closeEngine stops the play engine. Callers must not hold a.mu.
func (a *app) closeEngine() {
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if a.playEngine != nil {
		a.playEngine.Close()
		a.playEngine = nil
	}
}

type profileSummaryResponse struct {
	AnalysedMoves int            `json:"analysed_moves"`
	Games         int            `json:"games"`
	Headline      string         `json:"headline"`
	Leaks         []string       `json:"leaks"`
	Notes         string         `json:"notes"`
	Openings      map[string]int `json:"openings"`
	PuzzleCount   int            `json:"puzzle_count"`
	Record        map[string]int `json:"record"`
	Username      string         `json:"username"`
}

func profileSummary(p *profile) *profileSummaryResponse {
	if p == nil {
		return nil
	}
	headline, bullets := leaks(p)
	return &profileSummaryResponse{Username: p.Username, Games: p.Games, AnalysedMoves: p.Analysed, PuzzleCount: len(p.Puzzles), Openings: p.Openings, Record: p.Record, Notes: report(p), Headline: headline, Leaks: bullets}
}
