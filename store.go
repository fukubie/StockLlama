package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// storePath names the PGN file that keeps every game of one account.
// Site and username must match usernameRE so neither can leave dir.
func storePath(dir, site, username string) (string, error) {
	if !usernameRE.MatchString(site) || !usernameRE.MatchString(username) {
		return "", fmt.Errorf("invalid site or username")
	}
	return filepath.Join(dir, "games", strings.ToLower(site), strings.ToLower(username)+".pgn"), nil
}

// loadStore reads an account's stored games; a missing file means no games yet.
func loadStore(dir, site, username string) ([]rawGame, error) {
	path, err := storePath(dir, site, username)
	if err != nil {
		return nil, err
	}
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parsePGN(string(text))
}

// addToStore appends the games not stored yet, matched by gameID, and rewrites
// the file atomically. Games with no moves are left out. It reports how many games were added.
func addToStore(dir, site, username string, games []rawGame) (added int, err error) {
	path, err := storePath(dir, site, username)
	if err != nil {
		return 0, err
	}
	stored, err := loadStore(dir, site, username)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	for _, g := range stored {
		seen[gameID(g.PGN)] = true
	}
	for _, g := range games {
		id := gameID(g.PGN)
		if seen[id] || noMoves.MatchString(g.PGN) {
			continue
		}
		seen[id] = true
		stored = append(stored, rawGame{PGN: strings.TrimSpace(g.PGN)})
		added++
	}
	if added == 0 {
		return 0, nil
	}
	pgns := make([]string, len(stored))
	for i, g := range stored {
		pgns[i] = g.PGN
	}
	if err := atomicWrite(path, []byte(strings.Join(pgns, "\n\n")+"\n")); err != nil {
		return 0, err
	}
	return added, nil
}

// storedGames merges the stored games of accounts, newest first, keeping one
// copy of a game stored under more than one account. Each game remembers the
// account it came from so the player's side is found by that account's name.
// The warning names an account left out because it has no stored games.
func storedGames(dir string, accounts []account) (games []rawGame, warning string, err error) {
	type dated struct {
		game rawGame
		when string
	}
	seen := map[string]bool{}
	var all []dated
	for _, ac := range accounts {
		stored, err := loadStore(dir, ac.Site, ac.Username)
		if err != nil {
			return nil, "", err
		}
		if len(stored) == 0 {
			site := "Chess.com"
			if ac.Site == "lichess" {
				site = "Lichess"
			}
			warning = fmt.Sprintf("No stored games for %s on %s, so sync that account and build again to include them", ac.Username, site)
		}
		for _, g := range stored {
			if id := gameID(g.PGN); !seen[id] {
				seen[id] = true
				tags := map[string]string{}
				for _, m := range pgnTag.FindAllStringSubmatch(g.PGN, -1) {
					tags[m[1]] = m[2]
				}
				g.Player = ac.Username
				// UTCDate and UTCTime have fixed widths, so their text sorts by time.
				all = append(all, dated{g, tags["UTCDate"] + " " + tags["UTCTime"]})
			}
		}
	}
	if len(all) == 0 {
		return nil, "", fmt.Errorf("no stored games for these accounts; sync them first")
	}
	slices.SortStableFunc(all, func(x, y dated) int { return strings.Compare(y.when, x.when) })
	games = make([]rawGame, len(all))
	for i, d := range all {
		games[i] = d.game
	}
	return games, warning, nil
}
