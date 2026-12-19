package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("STOCKLLAMA_TEST_OLLAMA") == "1" && len(os.Args) == 2 && os.Args[1] == "serve" {
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestStartOllamaAgainAfterChildExits(t *testing.T) {
	t.Setenv("STOCKLLAMA_TEST_OLLAMA", "1")
	folder := t.TempDir()
	if err := os.Mkdir(filepath.Join(folder, "manifests"), 0700); err != nil {
		t.Fatal(err)
	}
	name := "ollama"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(folder, name), os.O_CREATE|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	if copyErr != nil {
		t.Fatal(copyErr)
	}

	a := newApp(t.TempDir())
	t.Cleanup(a.stopOllama)
	a.settings = settings{Provider: "ollama", Endpoint: "http://127.0.0.1:11435", Folder: folder}
	start := func() (int, []byte) {
		return request(t, a, http.MethodPost, "/api/ollama/start", nil)
	}
	if status, body := start(); status != http.StatusOK {
		t.Fatalf("first start returned %d: %s", status, body)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status, _ := start()
		if status == http.StatusOK {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the app still refuses to start Ollama after the child exited")
}

func TestMovesOK(t *testing.T) {
	const (
		start   = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
		castles = "r3k2r/8/8/8/8/8/8/R3K2R w KQkq - 0 1"
		promote = "8/P6k/8/8/8/8/8/K7 w - - 0 1"
		knights = "4k3/8/8/8/8/5N2/8/1N2K3 w - - 0 1"
		capture = "4k3/8/8/3p4/4P3/8/8/4K3 w - - 0 1"
	)
	for _, test := range []struct {
		name, fen, reply string
		allowed          []string
		want             bool
	}{
		{"allowed move", start, "Play Nf3 to develop", []string{"Nf3", "e4"}, true},
		{"allowed moves in punctuation", start, "**Nf3**, (e4) or \"Nf3\". _Nf3_ 1.e4 1...Nf3!", []string{"Nf3", "e4"}, true},
		{"illegal move", start, "Play Qh7", []string{"Nf3"}, false},
		{"illegal move in the list", start, "Play Qh7", []string{"Qh7"}, false},
		{"legal move outside the list", start, "Play d4", []string{"Nf3", "e4"}, false},
		{"one bad move after a good one", start, "Nf3 d4", []string{"Nf3"}, false},
		{"bad move in parentheses", start, "Develop (Nc3)", []string{"Nf3"}, false},
		{"bad move in underscores", start, "Play _Nc3_", []string{"Nf3"}, false},
		{"bad move after a move number", start, "Play 1.d4", []string{"Nf3"}, false},
		{"bad move after dots", start, "Expect 1...Nf6", []string{"Nf3"}, false},
		{"bare square counts as a pawn move", start, "The knight on f3 is strong", []string{"Nf3"}, false},
		{"no move", start, "Develop a piece and castle early", []string{"Nf3"}, true},
		{"empty reply", start, "", nil, true},
		{"ordinary words and numbers", start, "Be calm, a bad cabbage had 2 heads. Add 16 at +0.3 on a 1-0 win", nil, true},
		{"short castling", castles, "Play O-O.", []string{"O-O"}, true},
		{"long castling", castles, "Play O-O-O.", []string{"O-O-O"}, true},
		{"long castling is not short", castles, "Play O-O-O", []string{"O-O"}, false},
		{"short castling is not long", castles, "Play O-O", []string{"O-O-O"}, false},
		{"castling with zeros", castles, "Play 0-0", []string{"O-O-O"}, false},
		{"check mark", castles, "Play Rxh8+", []string{"Rxh8+"}, true},
		{"check mark omitted", castles, "Play Rxh8", []string{"Rxh8+"}, true},
		{"check mark added", start, "Play Nf3+", []string{"Nf3"}, true},
		{"promotion", promote, "Play a8=Q", []string{"a8=Q"}, true},
		{"other promotion", promote, "Play a8=N", []string{"a8=Q"}, false},
		{"promotion without a piece", promote, "Play a8", []string{"a8=Q"}, false},
		{"pawn capture", capture, "Play exd5", []string{"exd5"}, true},
		{"pawn capture outside the list", capture, "Play exd5", []string{"e5"}, false},
		{"disambiguated move", knights, "Play Nbd2", []string{"Nbd2"}, true},
		{"other knight", knights, "Play Nfd2", []string{"Nbd2"}, false},
		{"ambiguous move", knights, "Play Nd2", []string{"Nbd2"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			g, err := gameAt(test.fen)
			if err != nil {
				t.Fatal(err)
			}
			if got := movesOK(test.reply, g.Position(), test.allowed); got != test.want {
				t.Fatalf("movesOK(%q, %v) = %v, want %v", test.reply, test.allowed, got, test.want)
			}
		})
	}
}
