package main

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type evaluation struct {
	CP   int
	Move string
}
type analyser interface {
	Analyse(string, int) (evaluation, error)
}
type limitedMover interface {
	LimitedMove(string, int, int) (string, error)
}
type searchEngine interface {
	analyser
	limitedMover
	TopMoves(string, int, int) ([]string, error)
	Close()
}
type engine struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan string
	cancel context.CancelFunc
}

func enginePath() string {
	if p := os.Getenv("STOCKFISH_PATH"); p != "" {
		if abs, e := filepath.Abs(p); e == nil {
			return abs
		}
		return p
	}
	if p, e := exec.LookPath("stockfish"); e == nil {
		return p
	}
	found := ""
	filepath.WalkDir("engines", func(p string, d os.DirEntry, e error) error {
		if e == nil && !d.IsDir() && strings.Contains(strings.ToLower(d.Name()), "stockfish") && (strings.HasSuffix(p, ".exe") || filepath.Ext(p) == "") {
			found = p
		}
		return nil
	})
	if found != "" {
		if abs, e := filepath.Abs(found); e == nil {
			return abs
		}
	}
	return found
}

const (
	defaultEngineThreads = 1
	maxEngineThreads     = 128
	defaultEngineHashMB  = 16
	maxEngineHashMB      = 4096
)

// engineOptions holds the Stockfish Threads and Hash values. Zero means the default.
type engineOptions struct{ Threads, HashMB int }

func (s settings) engineOptions() engineOptions {
	return engineOptions{Threads: s.EngineThreads, HashMB: s.EngineHashMB}
}

func newEngine(path string, opt engineOptions) (*engine, error) {
	if path == "" {
		slog.Error("engine start failed", "cause", "no engine path set")
		return nil, fmt.Errorf("stockfish not found. Install it in Settings")
	}
	if abs, e := filepath.Abs(path); e == nil {
		if _, e = os.Stat(abs); e == nil {
			path = abs
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, path)
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		cancel()
		slog.Error("engine start failed", "cause", errorCause(err))
		return nil, fmt.Errorf("cannot start Stockfish: %w", err)
	}
	e := &engine{cmd, in, make(chan string, 256), cancel}
	go func() {
		defer close(e.lines)
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			select {
			case e.lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	err = e.send("uci")
	if err == nil {
		err = e.until("uciok")
	}
	if err == nil {
		err = e.send(fmt.Sprintf("setoption name Threads value %d", cmp.Or(opt.Threads, defaultEngineThreads)))
	}
	if err == nil {
		err = e.send(fmt.Sprintf("setoption name Hash value %d", cmp.Or(opt.HashMB, defaultEngineHashMB)))
	}
	if err == nil {
		err = e.send("isready")
	}
	if err == nil {
		err = e.until("readyok")
	}
	if err != nil {
		e.Close()
		// send and until return only fixed text and pipe errors, so err is safe to log.
		slog.Error("engine start failed", "cause", err)
		return nil, err
	}
	slog.Info("engine started")
	return e, nil
}
func (e *engine) send(s string) error {
	if _, err := fmt.Fprintln(e.in, s); err != nil {
		return fmt.Errorf("cannot write to Stockfish: %w", err)
	}
	return nil
}
func (e *engine) until(want string) error {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case s, ok := <-e.lines:
			if !ok {
				return fmt.Errorf("stockfish stopped unexpectedly")
			}
			if strings.HasPrefix(s, want) {
				return nil
			}
		case <-timer.C:
			return fmt.Errorf("stockfish timed out")
		}
	}
}
func (e *engine) Analyse(fen string, ms int) (evaluation, error) {
	result := evaluation{}
	best, err := e.search(fen, ms, func(f []string) {
		for i := 0; i+2 < len(f); i++ {
			if f[i] == "score" {
				n, _ := strconv.Atoi(f[i+2])
				if f[i+1] == "mate" {
					n = mateScore(n)
				}
				result.CP = n
			}
		}
	})
	result.Move = best
	return result, err
}

// TopMoves returns up to n distinct UCI moves for the position, best first. It
// returns fewer when fewer are legal, or when ms is too short to rank them all.
// It takes about n times the work of Analyse, so use it for one position at a
// time and never in a full-game scan. Like Analyse, it must not run at the same
// time as another search on e.
func (e *engine) TopMoves(fen string, ms, n int) ([]string, error) {
	defer e.send("setoption name MultiPV value 1")
	if err := e.send(fmt.Sprintf("setoption name MultiPV value %d", n)); err != nil {
		return nil, err
	}
	var moves []string
	_, err := e.search(fen, ms, func(f []string) {
		k, pv := slices.Index(f, "multipv"), slices.Index(f, "pv")
		if k < 0 || pv < k || pv+1 >= len(f) {
			return
		}
		// Stockfish prints the whole list again each time, starting at multipv 1.
		// Starting over there keeps moves from an older list out of the result.
		if f[k+1] == "1" {
			moves = nil
		}
		moves = append(moves, f[pv+1])
	})
	if err != nil {
		return nil, err
	}
	return moves, nil
}

// The UCI_Elo range of the pinned Stockfish, and the rating used for a player
// without one.
const (
	minElo     = 1320
	maxElo     = 3190
	defaultElo = 1500
)

// LimitedMove returns a move for the position at about the given rating, where 0
// means unknown. It turns the limit off again, so later searches on e use full
// strength. Like Analyse, it must not run at the same time as another search on e.
func (e *engine) LimitedMove(fen string, ms, rating int) (string, error) {
	elo := min(max(cmp.Or(rating, defaultElo), minElo), maxElo)
	defer e.send("setoption name UCI_LimitStrength value false")
	if err := e.send(fmt.Sprintf("setoption name UCI_Elo value %d", elo)); err != nil {
		return "", err
	}
	if err := e.send("setoption name UCI_LimitStrength value true"); err != nil {
		return "", err
	}
	return e.search(fen, ms, func([]string) {})
}

// search runs one search, passes the fields of each line before bestmove to
// info, and returns the best move.
func (e *engine) search(fen string, ms int, info func([]string)) (string, error) {
	if err := e.send("position fen " + fen); err != nil {
		return "", err
	}
	if err := e.send(fmt.Sprintf("go movetime %d", ms)); err != nil {
		return "", err
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-e.lines:
			if !ok {
				return "", fmt.Errorf("stockfish stopped unexpectedly")
			}
			f := strings.Fields(line)
			if len(f) > 1 && f[0] == "bestmove" {
				return f[1], nil
			}
			info(f)
		case <-timer.C:
			return "", fmt.Errorf("stockfish search timed out")
		}
	}
}

// mateScore turns a UCI "score mate N" into a centipawn-like value. Shorter
// mates score further from zero, so mate in 1 beats mate in 5 and being mated
// in 1 is worse than being mated in 5. "mate 0" means the side to move is
// already mated. The result stays far above any normal centipawn score.
func mateScore(n int) int {
	if n > 0 {
		return 10000 - n
	}
	return -10000 - n
}

// isMateScore reports whether cp came from mateScore. Normal centipawn scores
// stay well below 9000, so they never count as mate scores.
func isMateScore(cp int) bool {
	return cp >= 9000 || cp <= -9000
}

// winPct turns a centipawn score from the side to move's point of view into a
// win chance from 0 to 100, using the Lichess formula. Mate scores return
// exactly 100 or 0.
func winPct(cp int) float64 {
	if isMateScore(cp) {
		if cp > 0 {
			return 100
		}
		return 0
	}
	cp = min(max(cp, -1000), 1000)
	return 50 + 50*(2/(1+math.Exp(-0.00368208*float64(cp)))-1)
}

// mateDistance is the inverse of mateScore. It returns the number of moves to
// mate, positive when the side to move mates and negative or zero when it is
// mated. It returns 0 for scores that are not mate scores.
func mateDistance(cp int) int {
	switch {
	case !isMateScore(cp):
		return 0
	case cp > 0:
		return 10000 - cp
	default:
		return -10000 - cp
	}
}
func (e *engine) Close() { e.cancel(); e.in.Close(); e.cmd.Wait() }
