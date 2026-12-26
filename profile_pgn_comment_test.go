package main

import (
	"context"
	"strings"
	"testing"

	"github.com/notnil/chess"
)

func TestReadPGNLeadingComments(t *testing.T) {
	cases := []struct {
		name         string
		pgn          string
		want         int
		checkProfile bool
	}{
		{
			name: "comment before first move",
			pgn:  "{ intro } 1. e4 e5 1-0",
			want: 2,
		},
		{
			name: "comment after first move number",
			pgn:  "1. { intro } e4 e5 1-0",
			want: 2,
		},
		{
			name:         "headers with comment before first move",
			pgn:          "[Event \"Test\"]\n[White \"alice\"]\n[Black \"bob\"]\n\n{ intro } 1. e4 { good } e5 1-0",
			want:         2,
			checkProfile: true,
		},
		{
			name:         "headers with comment after first move number",
			pgn:          "[Event \"Test\"]\n[White \"alice\"]\n[Black \"bob\"]\n\n1. { intro } e4 e5 1-0",
			want:         2,
			checkProfile: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			games, err := parsePGN(tc.pgn)
			if err != nil {
				t.Fatalf("parsePGN failed: %v", err)
			}
			if len(games) != 1 {
				t.Fatalf("parsePGN returned %d games, want 1", len(games))
			}
			opt, err := readPGN(games[0].PGN)
			if err != nil {
				t.Fatalf("readPGN failed: %v", err)
			}
			if got := len(chess.NewGame(opt).Moves()); got != tc.want {
				t.Fatalf("got %d moves, want %d", got, tc.want)
			}
			if got := recommendedGames(games); got != 1 {
				t.Fatalf("recommendedGames = %d, want 1", got)
			}
			if tc.checkProfile {
				if _, err := buildProfile(context.Background(), games, "alice", nil, nil); err != nil {
					t.Fatalf("buildProfile failed: %v", err)
				}
			}
		})
	}
}

func TestReadPGNRecoversLibraryPanic(t *testing.T) {
	orig := parsePGNWithChess
	parsePGNWithChess = func(string) (func(*chess.Game), error) {
		panic("simulated index out of range [-1]")
	}
	t.Cleanup(func() { parsePGNWithChess = orig })

	if _, err := readPGN("1. e4 e5"); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}
	if got := recommendedGames([]rawGame{{PGN: "1. e4 e5"}}); got != 1 {
		t.Fatalf("recommendedGames should survive panic and return 1, got %d", got)
	}
}
