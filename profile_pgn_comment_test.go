package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/notnil/chess"
)

func TestReadPGNLeadingComments(t *testing.T) {
	const headers = "[Event \"Test\"]\n[White \"alice\"]\n[Black \"bob\"]\n\n"
	for _, tc := range []struct {
		name, pgn string
	}{
		{"comment before first move", "{ intro } 1. e4 { good } e5 1-0"},
		{"comment after first move number", "1. { intro } e4 { good } e5 1-0"},
		{"headers", headers + "{ intro } 1. e4 { good } e5 1-0"},
		{"several comments", headers + "{ a }\n; b d4\n{ [%eval 0.1] } 1. { c } e4 { good } e5 1-0"},
		{"escape line", headers + "% escape\n{ intro } 1. e4 { good } e5 1-0"},
		{"CRLF", strings.ReplaceAll(headers+"{ in\ntro } 1. e4 { good } e5 1-0", "\n", "\r\n")},
		{"comment marks in a tag", "[Event \"a ] {b} ; c\"]\n\n{ intro } 1. e4 { good } e5 1-0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			games, err := parsePGN(tc.pgn)
			if err != nil || len(games) != 1 {
				t.Fatalf("parsePGN = %d games, %v; want 1", len(games), err)
			}
			opt, err := readPGN(games[0].PGN)
			if err != nil {
				t.Fatal(err)
			}
			game := chess.NewGame(opt)
			if got := fmt.Sprint(game.Moves()); got != "[e2e4 e7e5]" {
				t.Fatalf("moves = %s, want [e2e4 e7e5]", got)
			}
			if got := game.Comments()[0]; !slices.Equal(got, []string{"good"}) {
				t.Fatalf("comments on the first move = %q, want only the later comment", got)
			}
			if tag := game.GetTagPair("Event"); strings.Contains(tc.pgn, "{b}") && tag.Value != "a ] {b} ; c" {
				t.Fatalf("Event = %q, want it unchanged", tag.Value)
			}
		})
	}
}

func TestLeadingCommentsFromEverySource(t *testing.T) {
	const headers = "[White \"alice\"]\n[Black \"bob\"]\n\n"
	want := []rawGame{
		{PGN: "[Date \"2026.10.01\"]\n" + headers + "{ intro } 1. e4 e5 1-0"},
		{PGN: "[Date \"2026.10.02\"]\n" + headers + "1. { intro } e4 e5 1-0"},
	}
	pgn := want[0].PGN + "\n\n" + want[1].PGN
	var csvFile strings.Builder
	if err := csv.NewWriter(&csvFile).WriteAll([][]string{{"pgn"}, {want[0].PGN}, {want[1].PGN}}); err != nil {
		t.Fatal(err)
	}
	jsonFile, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, games []rawGame, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if got := recommendedGames(games); got != 2 {
			t.Fatalf("recommendedGames = %d, want 2", got)
		}
		p, err := buildProfile(context.Background(), games, "alice", &fakeEngine{}, nil)
		if err != nil || p.Games != 2 || p.Skipped != 0 {
			t.Fatalf("buildProfile = %+v, %v; want 2 games and none skipped", p, err)
		}
	}
	for name, data := range map[string]string{"games.pgn": pgn, "games.csv": csvFile.String(), "games.json": string(jsonFile)} {
		t.Run(name, func(t *testing.T) {
			games, _, err := importData(name, []byte(data))
			check(t, games, err)
		})
	}
	t.Run("sync", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, pgn)
		}))
		defer s.Close()
		dir := t.TempDir()
		if added, err := syncLichess(context.Background(), s.Client(), s.URL, dir, "alice"); err != nil || added != 2 {
			t.Fatalf("sync = %d, %v; want 2", added, err)
		}
		games, err := loadStore(dir, "lichess", "alice")
		check(t, games, err)
	})
}

func TestReadPGNRecoversLibraryPanic(t *testing.T) {
	// The library drops the variation and then panics on the comment.
	bad := rawGame{PGN: "[White \"alice\"]\n\n(1. d4) { intro } 1. e4 e5 1-0"}
	if _, err := readPGN(bad.PGN); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("readPGN error = %v, want the recovered panic", err)
	}
	if _, err := parsePGN(bad.PGN); err == nil {
		t.Fatal("parsePGN returned no error")
	}
	good := rawGame{PGN: "[White \"alice\"]\n\n1. e4 e5 1-0"}
	games := []rawGame{bad, good, good}
	if got := recommendedGames(games); got != 2 {
		t.Fatalf("recommendedGames = %d, want 2", got)
	}
	p, err := buildProfile(context.Background(), games, "alice", &fakeEngine{}, nil)
	if err != nil || p.Games != 2 || p.Skipped != 1 {
		t.Fatalf("buildProfile = %+v, %v; want 2 games and 1 skipped", p, err)
	}
}
