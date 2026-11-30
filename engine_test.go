package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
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
	if _, err := newEngine(path); err == nil {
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
