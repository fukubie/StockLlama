package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/notnil/chess"
)

type sample struct {
	Games   []rawGame `json:"games"`
	Fetched int64     `json:"fetched"`
	File    bool      `json:"file,omitempty"`
}

// sampleTTL is how long a saved sample is reused before it is stale.
const sampleTTL = 24 * time.Hour

// pruneSamples removes saved samples in dir/games that are older than
// sampleTTL. Files it cannot read or parse are left alone.
func pruneSamples(dir string) {
	paths, _ := filepath.Glob(filepath.Join(dir, "games", "*.json"))
	for _, path := range paths {
		var saved sample
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &saved) == nil && time.Since(time.Unix(saved.Fetched, 0)) >= sampleTTL {
			_ = os.Remove(path)
		}
	}
}

// recent returns the saved sample for username when it is fresh, otherwise
// downloads recent games from Chess.com. A sample saved from a file import is
// reused only when allowFile is set, so imports never stand in for downloads.
func (a *app) recent(ctx context.Context, username string, allowFile bool) ([]rawGame, bool, error) {
	if !usernameRE.MatchString(username) {
		return nil, false, fmt.Errorf("enter a valid username")
	}
	path := filepath.Join(a.dir, "games", strings.ToLower(username)+".json")
	var saved sample
	if data, e := os.ReadFile(path); e == nil && json.Unmarshal(data, &saved) == nil && len(saved.Games) > 0 && (allowFile || !saved.File) && time.Since(time.Unix(saved.Fetched, 0)) < sampleTTL {
		return saved.Games, true, nil
	}
	games, err := fetchGames(ctx, apiClient, "https://api.chess.com/pub/player", username, 8)
	if err != nil {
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
func recommendedGames(games []rawGame) int {
	budget := 0
	count := 0
	for _, raw := range games {
		option, err := chess.PGN(strings.NewReader(raw.PGN))
		if err != nil {
			continue
		}
		work := min(24, (len(chess.NewGame(option).Moves())+1)/2) * 20
		if count > 0 && budget+work > 1200 {
			break
		}
		budget += work
		count++
		if count == 3 {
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

// Analyse searches with the shared play engine and starts it on first use.
// Callers must not hold a.mu. a.mu and a.engineMu are never held together.
func (a *app) Analyse(fen string, ms int) (evaluation, error) {
	a.mu.Lock()
	path, opt := a.settings.Engine, a.settings.engineOptions()
	a.mu.Unlock()
	a.engineMu.Lock()
	defer a.engineMu.Unlock()
	if a.playEngine != nil && (a.playPath != path || a.playOptions != opt) {
		a.playEngine.Close()
		a.playEngine = nil
	}
	if a.playEngine == nil {
		e, err := startEngine(path, opt)
		if err != nil {
			return evaluation{}, err
		}
		a.playEngine, a.playPath, a.playOptions = e, path, opt
	}
	value, err := a.playEngine.Analyse(fen, ms)
	if err != nil {
		a.playEngine.Close()
		a.playEngine = nil
	}
	return value, err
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
	return &profileSummaryResponse{Username: p.Username, Games: p.Games, AnalysedMoves: p.Analysed, PuzzleCount: len(p.Puzzles), Openings: p.Openings, Record: p.Record, Notes: report(p)}
}
