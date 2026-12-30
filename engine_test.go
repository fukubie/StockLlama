package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// deadEngine returns an engine whose stdin write side is already broken, which is
// what the callers see once Stockfish has exited.
func deadEngine(t *testing.T) *engine {
	t.Helper()
	pr, pw := io.Pipe()
	pr.Close()
	t.Cleanup(func() { pw.Close() })
	return &engine{in: pw, lines: make(chan string)}
}

func TestSendReportsWriteError(t *testing.T) {
	e := deadEngine(t)
	if err := e.send("uci"); err == nil {
		t.Fatal("send returned nil after the write failed")
	}
}

func TestAnalyseFailsFastWhenWriteFails(t *testing.T) {
	e := deadEngine(t)
	start := time.Now()
	if _, err := e.Analyse("startpos", 10); err == nil {
		t.Fatal("Analyse returned nil error after the write failed")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Analyse waited %v before reporting a dead engine", d)
	}
}

func TestNewEngineFailsWhenProcessExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	path := filepath.Join(t.TempDir(), "fake-stockfish")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := newEngine(path, engineOptions{}); err == nil {
		t.Fatal("newEngine succeeded with a process that exits immediately")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("newEngine waited %v for a process that already exited", d)
	}
}

// scriptedEngine returns an engine that answers every search with the given
// UCI lines, the way Stockfish prints info lines before bestmove.
func scriptedEngine(t *testing.T, lines ...string) *engine {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close(); pw.Close() })
	go io.Copy(io.Discard, pr)
	ch := make(chan string, len(lines))
	for _, l := range lines {
		ch <- l
	}
	return &engine{in: pw, lines: ch}
}

func TestAnalyseScoresMateByDistance(t *testing.T) {
	score := func(t *testing.T, info string) int {
		t.Helper()
		e := scriptedEngine(t, info, "bestmove e2e4")
		got, err := e.Analyse("startpos", 10)
		if err != nil {
			t.Fatal(err)
		}
		if got.Move != "e2e4" {
			t.Fatalf("Move = %q, want e2e4", got.Move)
		}
		return got.CP
	}
	mate1 := score(t, "info depth 10 score mate 1 pv e2e4")
	mate5 := score(t, "info depth 10 score mate 5 pv e2e4")
	mated1 := score(t, "info depth 10 score mate -1 pv e2e4")
	mated5 := score(t, "info depth 10 score mate -5 pv e2e4")
	mated0 := score(t, "info depth 0 score mate 0")
	cp := score(t, "info depth 10 score cp 950 pv e2e4")
	if mate1 <= mate5 {
		t.Errorf("mate 1 = %d, want higher than mate 5 = %d", mate1, mate5)
	}
	if mated1 >= mated5 {
		t.Errorf("mate -1 = %d, want lower than mate -5 = %d", mated1, mated5)
	}
	if mated0 != -10000 {
		t.Errorf("mate 0 = %d, want -10000", mated0)
	}
	if mate5 <= cp || mated5 >= -cp {
		t.Errorf("mate scores %d and %d should stay outside normal centipawn scores like %d", mate5, mated5, cp)
	}
	if cp != 950 {
		t.Errorf("cp 950 = %d, want 950", cp)
	}
}

// multiPVEngine is a fake Stockfish with the given legal moves, best first. It
// prints as many of them per depth as its current MultiPV value allows.
type multiPVEngine struct {
	legal   []string
	multiPV int
	dies    bool
	lines   chan string
}

func (f *multiPVEngine) Close() error { return nil }
func (f *multiPVEngine) Write(p []byte) (int, error) {
	s := string(p)
	fmt.Sscanf(s, "setoption name MultiPV value %d", &f.multiPV)
	if !strings.HasPrefix(s, "go ") {
		return len(p), nil
	}
	if f.dies {
		close(f.lines)
		return len(p), nil
	}
	n := min(f.multiPV, len(f.legal))
	if n == 0 {
		f.lines <- "info depth 0 score mate 0"
		f.lines <- "bestmove (none)"
		return len(p), nil
	}
	// The shallower depth ranks the same moves the other way round.
	for i := range n {
		f.lines <- fmt.Sprintf("info depth 9 multipv %d score cp %d pv %s a7a6", i+1, 90-i, f.legal[n-1-i])
	}
	f.lines <- "info depth 10 currmove a2a3 currmovenumber 1"
	for i := range n {
		f.lines <- fmt.Sprintf("info depth 10 multipv %d score cp %d pv %s a7a6", i+1, 50-i, f.legal[i])
	}
	f.lines <- "bestmove " + f.legal[0] + " ponder a7a6"
	return len(p), nil
}

func TestTopMoves(t *testing.T) {
	for _, tc := range []struct {
		name        string
		legal, want []string
	}{
		{"best first", []string{"e2e4", "d2d4", "g1f3", "c2c4"}, []string{"e2e4", "d2d4", "g1f3"}},
		{"fewer legal moves", []string{"g1h1", "g1h2"}, []string{"g1h1", "g1h2"}},
		{"no legal moves", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &multiPVEngine{legal: tc.legal, multiPV: 1, lines: make(chan string, 32)}
			e := &engine{in: f, lines: f.lines}
			got, err := e.TopMoves("startpos", 10, 3)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("TopMoves = %q, %v, want %q", got, err, tc.want)
			}
			if f.multiPV != 1 {
				t.Fatalf("MultiPV = %d after TopMoves, want 1", f.multiPV)
			}
			if len(tc.legal) == 0 {
				return
			}
			// With MultiPV left above 1, the last score would belong to a worse move.
			v, err := e.Analyse("startpos", 10)
			if err != nil || v != (evaluation{CP: 50, Move: tc.legal[0]}) {
				t.Fatalf("Analyse after TopMoves = %+v, %v", v, err)
			}
		})
	}
}

func TestTopMovesResetsMultiPVOnError(t *testing.T) {
	f := &multiPVEngine{multiPV: 1, dies: true, lines: make(chan string)}
	e := &engine{in: f, lines: f.lines}
	if got, err := e.TopMoves("startpos", 10, 3); err == nil || got != nil {
		t.Fatalf("TopMoves = %q, %v, want an error and no moves", got, err)
	}
	if f.multiPV != 1 {
		t.Fatalf("MultiPV = %d after a failed search, want 1", f.multiPV)
	}
}

func TestTopMovesFailsWhenWriteFails(t *testing.T) {
	if _, err := deadEngine(t).TopMoves("startpos", 10, 3); err == nil {
		t.Fatal("TopMoves returned nil error after the write failed")
	}
}

// uciEngine is a fake Stockfish that records its input and answers each search
// with the next reply. An empty reply stops it.
type uciEngine struct {
	sent    []string
	replies []string
	lines   chan string
}

func (f *uciEngine) Close() error { return nil }
func (f *uciEngine) Write(p []byte) (int, error) {
	s := strings.TrimSpace(string(p))
	f.sent = append(f.sent, s)
	if strings.HasPrefix(s, "go ") {
		if f.replies[0] == "" {
			close(f.lines)
		} else {
			f.lines <- f.replies[0]
		}
		f.replies = f.replies[1:]
	}
	return len(p), nil
}

func TestLimitedMove(t *testing.T) {
	for _, tc := range []struct{ rating, elo int }{{0, 1500}, {800, 1320}, {1320, 1320}, {1400, 1400}, {3190, 3190}, {3500, 3190}} {
		t.Run(fmt.Sprint(tc.rating), func(t *testing.T) {
			f := &uciEngine{replies: []string{"bestmove e2e4", "bestmove d2d4"}, lines: make(chan string, 1)}
			e := &engine{in: f, lines: f.lines}
			if got, err := e.LimitedMove("startpos", 10, tc.rating); err != nil || got != "e2e4" {
				t.Fatalf("LimitedMove = %q, %v, want e2e4", got, err)
			}
			if v, err := e.Analyse("startpos", 20); err != nil || v.Move != "d2d4" {
				t.Fatalf("Analyse = %+v, %v, want d2d4", v, err)
			}
			want := []string{
				fmt.Sprintf("setoption name UCI_Elo value %d", tc.elo),
				"setoption name UCI_LimitStrength value true",
				"position fen startpos",
				"go movetime 10",
				"setoption name UCI_LimitStrength value false",
				"position fen startpos",
				"go movetime 20",
			}
			if !slices.Equal(f.sent, want) {
				t.Fatalf("engine input = %q, want %q", f.sent, want)
			}
		})
	}
}

func TestLimitedMoveTurnsLimitOffOnError(t *testing.T) {
	f := &uciEngine{replies: []string{""}, lines: make(chan string)}
	e := &engine{in: f, lines: f.lines}
	if got, err := e.LimitedMove("startpos", 10, 1400); err == nil || got != "" {
		t.Fatalf("LimitedMove = %q, %v, want an error and no move", got, err)
	}
	if last := f.sent[len(f.sent)-1]; last != "setoption name UCI_LimitStrength value false" {
		t.Fatalf("last engine input = %q, want the limit turned off", last)
	}
}

func TestMateHelpers(t *testing.T) {
	for n := -20; n <= 20; n++ {
		cp := mateScore(n)
		if !isMateScore(cp) {
			t.Errorf("isMateScore(mateScore(%d)) = false, want true", n)
		}
		if got := mateDistance(cp); got != n {
			t.Errorf("mateDistance(mateScore(%d)) = %d, want %d", n, got, n)
		}
	}
	tests := []struct {
		name         string
		cp           int
		isMate       bool
		wantDistance int
	}{
		{"normal positive", 950, false, 0},
		{"normal negative", -950, false, 0},
		{"zero", 0, false, 0},
		{"just below threshold", 8999, false, 0},
		{"just above negative threshold", -8999, false, 0},
		{"threshold", 9000, true, 1000},
		{"negative threshold", -9000, true, -1000},
		{"mate in 1", 9999, true, 1},
		{"mated in 1", -9999, true, -1},
		{"already mated", -10000, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isMateScore(tt.cp); got != tt.isMate {
				t.Errorf("isMateScore(%d) = %v, want %v", tt.cp, got, tt.isMate)
			}
			if got := mateDistance(tt.cp); got != tt.wantDistance {
				t.Errorf("mateDistance(%d) = %d, want %d", tt.cp, got, tt.wantDistance)
			}
		})
	}
}

func TestWinPct(t *testing.T) {
	tests := []struct {
		name string
		cp   int
		want float64
	}{
		{"even", 0, 50},
		{"up 800", 800, 95.0},
		{"down 800", -800, 5.0},
		{"mate in 3", mateScore(3), 100},
		{"mated in 3", mateScore(-3), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := winPct(tt.cp); math.Abs(got-tt.want) > 0.1 {
				t.Errorf("winPct(%d) = %.2f, want about %.1f", tt.cp, got, tt.want)
			}
		})
	}
	for _, x := range []int{0, 50, 300, 999, 1500} {
		if got := winPct(x) + winPct(-x); math.Abs(got-100) > 1e-9 {
			t.Errorf("winPct(%d) + winPct(%d) = %v, want 100", x, -x, got)
		}
	}
}

func TestEnginePathReturnsAbsolutePathForBundledEngine(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("STOCKFISH_PATH", "")
	t.Setenv("PATH", t.TempDir())
	if err := os.Mkdir("engines", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("engines", "stockfish-x"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := enginePath()
	if !filepath.IsAbs(got) {
		t.Fatalf("enginePath() = %q, want an absolute path", got)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(dir, "engines", "stockfish-x"))
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(got); err != nil || resolved != want {
		t.Fatalf("enginePath() = %q (resolved %q, err %v), want %q", got, resolved, err, want)
	}
}

func TestEnginePathEmptyWhenNothingFound(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("STOCKFISH_PATH", "")
	t.Setenv("PATH", t.TempDir())
	if got := enginePath(); got != "" {
		t.Fatalf("enginePath() = %q, want empty string", got)
	}
}

func TestEnginePathReturnsAbsolutePathForRelativeEnv(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	name := "sf"
	if err := os.WriteFile(name, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STOCKFISH_PATH", "./"+name)
	got := enginePath()
	if !filepath.IsAbs(got) {
		t.Fatalf("enginePath() = %q, want an absolute path", got)
	}
	want, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("enginePath() = %q, want %q", got, want)
	}
}

func TestEnginePathReturnsAbsoluteEnvUnchanged(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(dir, "stockfish")
	if err := os.WriteFile(abs, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STOCKFISH_PATH", abs)
	got := enginePath()
	if got != abs {
		t.Fatalf("enginePath() = %q, want %q", got, abs)
	}
}

func TestNewEngineSendsThreadsAndHash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	for _, tc := range []struct {
		name string
		opt  engineOptions
		want []string
	}{
		{"defaults", engineOptions{}, []string{"setoption name Threads value 1", "setoption name Hash value 16"}},
		{"custom", engineOptions{Threads: 4, HashMB: 256}, []string{"setoption name Threads value 4", "setoption name Hash value 256"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "input.log")
			path := filepath.Join(dir, "fake-stockfish")
			script := "#!/bin/sh\nwhile read -r line; do\n  echo \"$line\" >> '" + log + "'\n  case \"$line\" in\n    uci) echo uciok ;;\n    isready) echo readyok ;;\n  esac\ndone\n"
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			e, err := newEngine(path, tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			e.Close()
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSpace(string(data)), "\n")
			if !slices.Equal(got, append(append([]string{"uci"}, tc.want...), "isready")) {
				t.Fatalf("engine input = %q", got)
			}
		})
	}
}
