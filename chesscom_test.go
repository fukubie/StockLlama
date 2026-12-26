package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// chessComGame is a synthetic Chess.com game played in the given YYYY.MM month.
func chessComGame(id, month, rules string) rawGame {
	return rawGame{Rules: rules, PGN: "[Event \"Synthetic\"]\n[Link \"https://www.chess.com/game/live/" + id + "\"]\n[White \"Alpha\"]\n[Black \"Beta\"]\n[UTCDate \"" + month + ".15\"]\n\n1. e4 e5 2. Nf3 Nc6 1-0"}
}

// chessComServer serves the archives for 2026-09 to 2026-11 with the given games
// per month and records every requested path.
func chessComServer(t *testing.T, months map[string][]rawGame) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		base := server.URL + "/target/games"
		if r.URL.Path == "/target/games/archives" {
			fmt.Fprintf(w, `{"archives":[%q,%q,%q,"https://evil.invalid/target/games/2026/12"]}`, base+"/2026/09", base+"/2026/10", base+"/2026/11")
			return
		}
		games := months[strings.TrimPrefix(r.URL.Path, "/target/games/")]
		json.NewEncoder(w).Encode(map[string][]rawGame{"games": games})
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(paths)
	}
}

func TestSyncChessComEmptyStoreFetchesEveryMonth(t *testing.T) {
	server, paths := chessComServer(t, map[string][]rawGame{
		"2026/09": {chessComGame("1", "2026.09", "chess")},
		"2026/10": {chessComGame("2", "2026.10", "chess"), chessComGame("3", "2026.10", "chess960")},
		"2026/11": {chessComGame("4", "2026.11", "chess"), chessComGame("5", "2026.11", "crazyhouse")},
	})
	dir := t.TempDir()
	added, err := syncChessCom(context.Background(), server.Client(), server.URL, dir, "Target")
	if err != nil || added != 3 {
		t.Fatalf("syncChessCom = %d, %v; want 3 standard games", added, err)
	}
	want := []string{"/target/games/archives", "/target/games/2026/09", "/target/games/2026/10", "/target/games/2026/11"}
	if got := paths(); !slices.Equal(got, want) {
		t.Fatalf("requested %v, want %v", got, want)
	}
	stored, err := loadStore(dir, "chesscom", "target")
	if err != nil || len(stored) != 3 {
		t.Fatalf("stored %d games, %v; want 3", len(stored), err)
	}
	for _, g := range stored {
		if id := gameID(g.PGN); strings.HasSuffix(id, "/3") || strings.HasSuffix(id, "/5") {
			t.Fatalf("stored variant game %s", id)
		}
	}
}

func TestSyncChessComFetchesFromNewestStoredMonth(t *testing.T) {
	dir := t.TempDir()
	if _, err := addToStore(dir, "chesscom", "target", []rawGame{chessComGame("1", "2026.09", "chess"), chessComGame("2", "2026.10", "chess")}); err != nil {
		t.Fatal(err)
	}
	server, paths := chessComServer(t, map[string][]rawGame{
		"2026/09": {chessComGame("1", "2026.09", "chess")},
		"2026/10": {chessComGame("2", "2026.10", "chess"), chessComGame("3", "2026.10", "chess")},
		"2026/11": {chessComGame("4", "2026.11", "chess")},
	})
	added, err := syncChessCom(context.Background(), server.Client(), server.URL, dir, "target")
	if err != nil || added != 2 {
		t.Fatalf("syncChessCom = %d, %v; want the 2 new games", added, err)
	}
	want := []string{"/target/games/archives", "/target/games/2026/10", "/target/games/2026/11"}
	if got := paths(); !slices.Equal(got, want) {
		t.Fatalf("requested %v, want %v", got, want)
	}
}

func TestSyncChessComErrorNamesChessCom(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer s.Close()
	_, err := syncChessCom(context.Background(), s.Client(), s.URL, t.TempDir(), "target")
	if err == nil || !strings.Contains(err.Error(), "chess.com returned 403") {
		t.Fatalf("err = %v; want a chess.com error", err)
	}
}

func TestSyncChessComGamesWithNoMoves(t *testing.T) {
	unplayed := chessComGame("2", "2026.09", "chess")
	unplayed.PGN = strings.Replace(unplayed.PGN, "1. e4 e5 2. Nf3 Nc6 ", "", 1)
	played := chessComGame("1", "2026.09", "chess")
	server, _ := chessComServer(t, map[string][]rawGame{"2026/09": {unplayed, played}})
	for _, tc := range []struct {
		name, file string
		added      int
	}{
		{"new account", "", 1},
		{"stored with a played game", unplayed.PGN + "\n\n" + played.PGN + "\n", 0},
		{"stored alone", unplayed.PGN + "\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "" {
				path, err := storePath(dir, "chesscom", "target")
				if err != nil {
					t.Fatal(err)
				}
				if err := atomicWrite(path, []byte(tc.file)); err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []int{tc.added, 0} {
				added, err := syncChessCom(context.Background(), server.Client(), server.URL, dir, "target")
				if err != nil || added != want {
					t.Fatalf("syncChessCom = %d, %v; want %d", added, err, want)
				}
			}
			games, _, err := storedGames(dir, []account{{"chesscom", "target"}})
			if err != nil || len(games) != 1 {
				t.Fatalf("storedGames = %d games, %v; want 1", len(games), err)
			}
		})
	}
}
