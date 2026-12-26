package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func storeGame(id string) rawGame {
	return rawGame{PGN: "[Event \"Synthetic\"]\n[Site \"https://lichess.org/" + id + "\"]\n[White \"Alpha\"]\n[Black \"Beta\"]\n[UTCDate \"2026.10.01\"]\n[UTCTime \"12:00:00\"]\n\n1. e4 { first } e5 2. Nf3 Nc6 1-0"}
}

func TestLoadStoreMissingFile(t *testing.T) {
	games, err := loadStore(t.TempDir(), "lichess", "Target")
	if err != nil || len(games) != 0 {
		t.Fatalf("loadStore = %v, %v; want no games and no error", games, err)
	}
}

func TestAddToStoreSkipsStoredGames(t *testing.T) {
	dir := t.TempDir()
	a, b := storeGame("AbCd1234"), storeGame("EfGh5678")
	// The same game seen from the white side counts as already stored.
	aWhite := storeGame("AbCd1234/white")
	if added, err := addToStore(dir, "lichess", "Target", []rawGame{a, b, a}); err != nil || added != 2 {
		t.Fatalf("first add = %d, %v; want 2", added, err)
	}
	if added, err := addToStore(dir, "lichess", "Target", []rawGame{a, b, aWhite}); err != nil || added != 0 {
		t.Fatalf("second add = %d, %v; want 0", added, err)
	}
	games, err := loadStore(dir, "lichess", "target")
	if err != nil || len(games) != 2 {
		t.Fatalf("loadStore = %d games, %v; want 2", len(games), err)
	}
}

func TestAddToStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := []rawGame{storeGame("AbCd1234"), storeGame("EfGh5678")}
	if _, err := addToStore(dir, "lichess", "Target", want); err != nil {
		t.Fatal(err)
	}
	got, err := loadStore(dir, "lichess", "Target")
	if err != nil || len(got) != len(want) {
		t.Fatalf("loadStore = %d games, %v; want %d", len(got), err, len(want))
	}
	for i := range want {
		if got[i].PGN != want[i].PGN {
			t.Fatalf("game %d PGN = %q, want %q", i, got[i].PGN, want[i].PGN)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "games", "lichess", "target.pgn"))
	if err != nil || string(data) != want[0].PGN+"\n\n"+want[1].PGN+"\n" {
		t.Fatalf("store file = %q, %v; want games separated by a blank line", data, err)
	}
}

func TestAddToStoreFailedWriteKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := addToStore(dir, "lichess", "Target", []rawGame{storeGame("AbCd1234")}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "games", "lichess", "target.pgn")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	original := syncFile
	syncFile = func(*os.File) error { return errors.New("disk went away") }
	t.Cleanup(func() { syncFile = original })
	if _, err := addToStore(dir, "lichess", "Target", []rawGame{storeGame("EfGh5678")}); err == nil {
		t.Fatal("addToStore returned nil after Sync failed")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("store file changed after a failed write: %q, %v", after, err)
	}
}

func TestStoreRejectsPathTraversal(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ site, username string }{{"..", "Target"}, {"lichess", "../bad"}, {"lichess/x", "Target"}, {"", "Target"}} {
		if _, err := loadStore(dir, tc.site, tc.username); err == nil {
			t.Fatalf("loadStore(%q, %q) returned nil error", tc.site, tc.username)
		}
		if _, err := addToStore(dir, tc.site, tc.username, []rawGame{storeGame("AbCd1234")}); err == nil {
			t.Fatalf("addToStore(%q, %q) returned nil error", tc.site, tc.username)
		}
	}
}

func TestStoredGamesMergesNewestFirst(t *testing.T) {
	dir := t.TempDir()
	older, newer := storeGame("AbCd1234"), storeGame("EfGh5678")
	newer.PGN = strings.Replace(newer.PGN, "2026.10.01", "2026.10.02", 1)
	if _, err := addToStore(dir, "lichess", "Alpha", []rawGame{older}); err != nil {
		t.Fatal(err)
	}
	if _, err := addToStore(dir, "lichess", "Beta", []rawGame{older, newer}); err != nil {
		t.Fatal(err)
	}
	games, warning, err := storedGames(dir, []account{{"lichess", "Alpha"}, {"lichess", "Beta"}})
	if err != nil || len(games) != 2 || warning != "" {
		t.Fatalf("storedGames = %d games, %q, %v; want 2 and no warning", len(games), warning, err)
	}
	if gameID(games[0].PGN) != gameID(newer.PGN) || games[0].Player != "Beta" || games[1].Player != "Alpha" {
		t.Fatalf("storedGames order = %q from %s, %q from %s; want the newer game first and the shared game from Alpha", gameID(games[0].PGN), games[0].Player, gameID(games[1].PGN), games[1].Player)
	}
	if _, _, err := storedGames(t.TempDir(), []account{{"lichess", "Alpha"}, {"chesscom", "Beta"}}); err == nil {
		t.Fatal("storedGames with no stored games returned nil error")
	}
}
