package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/notnil/chess"
)

func (a *app) handlePreview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Site     string `json:"site"`
		Filename string `json:"filename"`
		Content  string `json:"content"`
	}
	if err := decode(w, r, &in); err != nil {
		fail(w, err)
		return
	}
	if in.Site == "" {
		in.Site = "chesscom"
	}
	var games []rawGame
	var err error
	cached := false
	if in.Filename != "" {
		var p *profile
		games, p, err = importData(in.Filename, []byte(in.Content))
		if err == nil && p != nil {
			exists := false
			if usernameRE.MatchString(p.Username) {
				_, statErr := os.Stat(profilePath(a.dir, p.Site, p.Username))
				exists = statErr == nil
			}
			writeJSON(w, map[string]bool{"profile": true, "exists": exists})
			return
		}
		if err == nil {
			if !usernameRE.MatchString(in.Username) {
				fail(w, fmt.Errorf("enter the player name from your games"))
				return
			}
			games = games[:min(maxAnalyseGames, len(games))]
			err = atomicJSON(samplePath(a.dir, "chesscom", in.Username), sample{games, time.Now().Unix(), true})
		}
	} else {
		games, cached, err = a.recent(r.Context(), in.Site, in.Username, false)
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, previewResponse{Available: len(games), Cached: cached, Recommended: recommendedGames(games)})
}

func (a *app) handleLearn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string    `json:"username"`
		Site     string    `json:"site"`
		Accounts []account `json:"accounts"`
		Limit    int       `json:"limit"`
		Filename string    `json:"filename"`
		Content  string    `json:"content"`
	}
	if err := decode(w, r, &in); err != nil {
		fail(w, err)
		return
	}
	if in.Site == "" {
		in.Site = "chesscom"
	}
	if in.Accounts != nil && (in.Filename != "" || !validAccounts(in.Accounts) || in.Limit < 0 || in.Limit > maxAnalyseGames) {
		fail(w, fmt.Errorf("link one or two accounts with valid sites and usernames, and 1–%d games", maxAnalyseGames))
		return
	}
	if in.Accounts == nil && in.Filename == "" && (!usernameRE.MatchString(in.Username) || in.Limit < 0 || in.Limit > maxAnalyseGames) {
		fail(w, fmt.Errorf("enter a valid username and 1–%d games", maxAnalyseGames))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	err := a.begin("Fetching games…", func(ctx context.Context) error {
		return a.learn(ctx, in.Site, in.Username, in.Accounts, in.Limit, in.Filename, in.Content)
	})
	if err != nil {
		failStatus(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"started": true})
}

func (a *app) handleSync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Site     string `json:"site"`
		Username string `json:"username"`
	}
	if err := decode(w, r, &in); err != nil {
		fail(w, err)
		return
	}
	syncSite, base := syncChessCom, "https://api.chess.com/pub/player"
	switch in.Site {
	case "chesscom":
	case "lichess":
		syncSite, base = syncLichess, "https://lichess.org"
	default:
		fail(w, fmt.Errorf("unknown site"))
		return
	}
	if !usernameRE.MatchString(in.Username) {
		fail(w, fmt.Errorf("enter a valid username"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	err := a.begin("Syncing games…", func(ctx context.Context) error {
		added, err := syncSite(ctx, apiClient, base, a.dir, in.Username)
		unfinished := errors.Is(err, errSyncUnfinished)
		if err != nil && !unfinished {
			return err
		}
		stored, err := loadStore(a.dir, in.Site, in.Username)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.job.result = fmt.Sprintf("Added %d games (%d stored)", added, len(stored))
		if unfinished {
			a.job.result += " but the sync is not finished, so sync again to continue"
		}
		a.mu.Unlock()
		return nil
	})
	if err != nil {
		failStatus(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, map[string]bool{"started": true})
}

func (a *app) handleCancel(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancelJob == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]string{"error": "no task is running"})
		return
	}
	a.cancelJob()
	writeJSON(w, map[string]bool{"cancelling": true})
}

func (a *app) handleLoad(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Site     string `json:"site"`
	}
	if err := decode(w, r, &in); err != nil || !usernameRE.MatchString(in.Username) {
		fail(w, fmt.Errorf("invalid saved player"))
		return
	}
	if !validProfileSite(in.Site) {
		fail(w, fmt.Errorf("unknown site"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job.Busy {
		failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
		return
	}
	data, err := os.ReadFile(profilePath(a.dir, in.Site, in.Username))
	if errors.Is(err, os.ErrNotExist) {
		failStatus(w, http.StatusNotFound, fmt.Errorf("saved player not found"))
		return
	}
	if err != nil {
		fail(w, fmt.Errorf("saved player not found"))
		return
	}
	var p profile
	if err = json.Unmarshal(data, &p); err == nil {
		err = validateProfile(&p)
	}
	if err != nil {
		fail(w, err)
		return
	}
	a.current = &p
	a.game = chess.NewGame()
	a.human = chess.White
	writeJSON(w, a.state())
}

func (a *app) handleDelete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Site     string `json:"site"`
	}
	if err := decode(w, r, &in); err != nil || !usernameRE.MatchString(in.Username) {
		fail(w, fmt.Errorf("invalid saved player"))
		return
	}
	if !validProfileSite(in.Site) {
		fail(w, fmt.Errorf("unknown site"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job.Busy {
		failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
		return
	}
	lichess := in.Site == "lichess"
	err := os.Remove(profilePath(a.dir, in.Site, in.Username))
	if errors.Is(err, os.ErrNotExist) {
		failStatus(w, http.StatusNotFound, fmt.Errorf("saved player not found"))
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	// Keep the recent games of the same name on the other site.
	sites := []string{"", "chesscom"}
	if lichess {
		sites = []string{"lichess"}
	}
	for _, site := range sites {
		if err = os.Remove(samplePath(a.dir, site, in.Username)); err != nil && !errors.Is(err, os.ErrNotExist) {
			fail(w, err)
			return
		}
	}
	if a.current != nil && strings.EqualFold(a.current.Username, in.Username) && (a.current.Site == "lichess") == lichess {
		a.current = nil
	}
	writeJSON(w, a.state())
}

func (a *app) handleExport(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == nil {
		fail(w, fmt.Errorf("load a player first"))
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+a.current.Username+`.json"`)
	writeJSON(w, a.current)
}

func (a *app) handleGamesPGN(w http.ResponseWriter, r *http.Request) {
	site, username := r.URL.Query().Get("site"), r.URL.Query().Get("username")
	if site != "chesscom" && site != "lichess" {
		fail(w, fmt.Errorf("unknown site"))
		return
	}
	path, err := storePath(a.dir, site, username)
	if err != nil {
		fail(w, err)
		return
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "no stored games for this account", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("request failed", "status", http.StatusInternalServerError, "route", r.Pattern, "cause", errorCause(err))
		http.Error(w, "cannot read stored games", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-chess-pgn")
	w.Header().Set("Content-Disposition", `attachment; filename="`+site+"-"+username+`.pgn"`)
	w.Write(data)
}
