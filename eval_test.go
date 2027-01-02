package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type evalEngine struct {
	countEngine
	calls, cp int
	err       error
}

func (e *evalEngine) Analyse(string, int) (evaluation, error) {
	e.calls++
	return evaluation{CP: e.cp}, e.err
}

func TestEval(t *testing.T) {
	const (
		white = "4k3/8/8/8/8/8/4P3/4K3 w - - 0 1"
		black = "4k3/8/8/8/8/8/4P3/4K3 b - - 0 1"
	)
	for _, tc := range []struct {
		name, fen string
		cp        int // from the side to move
		win       int
		label     string
		calls     int
	}{
		{"white ahead, white to move", white, 130, 62, "+1.3", 1},
		{"white ahead, black to move", black, -130, 62, "+1.3", 1},
		{"black ahead, white to move", white, -130, 38, "-1.3", 1},
		{"black ahead, black to move", black, 130, 38, "-1.3", 1},
		{"level", black, 0, 50, "0.0", 1},
		{"just above zero", white, 4, 50, "0.0", 1},
		{"just below zero", white, -4, 50, "0.0", 1},
		{"rounds away from zero", white, -5, 50, "-0.1", 1},
		{"white mates, white to move", white, mateScore(3), 100, "M3", 1},
		{"white mates, black to move", black, mateScore(-3), 100, "M3", 1},
		{"black mates, white to move", white, mateScore(-3), 0, "-M3", 1},
		{"black mates, black to move", black, mateScore(3), 0, "-M3", 1},
		{"white has mated", "R5k1/5ppp/8/8/8/8/8/6K1 b - - 0 1", 0, 100, "1-0", 0},
		{"black has mated", "6k1/8/8/8/8/8/5PPP/r5K1 w - - 0 1", 0, 0, "0-1", 0},
		{"stalemate", "7k/5Q2/6K1/8/8/8/8/8 b - - 0 1", 0, 50, "1/2-1/2", 0},
		{"bare kings", "4k3/8/8/8/8/8/8/4K3 w - - 0 1", 0, 50, "1/2-1/2", 0},
		{"75 moves without progress", "4k3/8/8/8/8/8/4P3/4K3 w - - 150 90", 0, 50, "1/2-1/2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &evalEngine{cp: tc.cp}
			old := startEngine
			startEngine = func(string, engineOptions) (searchEngine, error) { return engine, nil }
			t.Cleanup(func() { startEngine = old })
			code, data := request(t, newApp(t.TempDir()), "POST", "/api/eval", map[string]string{"fen": tc.fen})
			var got evalResponse
			if err := json.Unmarshal(data, &got); err != nil || code != 200 || got != (evalResponse{tc.win, tc.label}) || engine.calls != tc.calls {
				t.Fatalf("eval = %d %s, error %v, searches %d; want win %d, label %q, searches %d", code, data, err, engine.calls, tc.win, tc.label, tc.calls)
			}
		})
	}
}

func TestEvalRejectsABadFEN(t *testing.T) {
	engine := &evalEngine{}
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) { return engine, nil }
	t.Cleanup(func() { startEngine = old })
	a := newApp(t.TempDir())
	for _, fen := range []string{
		"",
		"not a position",
		"4k3/8/8/8/8/8/4P3/4K3 w - -",
		"8/8/8/8/8/8/4P3/4K3 w - - 0 1",
		"4k3/8/8/8/8/8/4P3/3KK3 w - - 0 1",
	} {
		code, data := request(t, a, "POST", "/api/eval", map[string]string{"fen": fen})
		if code != http.StatusBadRequest || !strings.Contains(errorBody(t, data), "position is invalid") || engine.calls != 0 {
			t.Errorf("eval %q = %d %s, searches %d; want 400 without a search", fen, code, data, engine.calls)
		}
	}
}

func TestEvalReportsStockfishErrors(t *testing.T) {
	body := map[string]string{"fen": "4k3/8/8/8/8/8/4P3/4K3 w - - 0 1"}
	a := newApp(t.TempDir())
	a.settings.Engine = ""
	code, data := request(t, a, "POST", "/api/eval", body)
	if code != http.StatusServiceUnavailable || !strings.Contains(errorBody(t, data), "stockfish not found") {
		t.Errorf("missing engine = %d %s, want 503 with stockfish not found", code, data)
	}
	old := startEngine
	startEngine = func(string, engineOptions) (searchEngine, error) {
		return &evalEngine{err: errors.New("stockfish search timed out")}, nil
	}
	t.Cleanup(func() { startEngine = old })
	code, data = request(t, a, "POST", "/api/eval", body)
	if code != http.StatusServiceUnavailable || !strings.Contains(errorBody(t, data), "timed out") {
		t.Errorf("failed search = %d %s, want 503 with timed out", code, data)
	}
}
