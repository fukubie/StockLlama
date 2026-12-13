package main

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/notnil/chess"
)

// version names this build. Builds can set it with -ldflags "-X main.version=..."; otherwise it is "dev".
var version = "dev"

// userAgent identifies StockLlama and its build to the sites it calls.
var userAgent = "StockLlama/" + version + " (open-source local chess preparation)"

//go:embed ui/index.html
var page string

//go:embed ui/app.js
var javascript string

type job struct {
	Busy    bool   `json:"busy"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Percent int    `json:"percent"`
	// result, when a job sets it, replaces "Ready" as the finished message.
	result string
}
type app struct {
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	settings       settings
	current        *profile
	game           *chess.Game
	human          chess.Color
	job            job
	jobs           sync.WaitGroup
	cancelJob      context.CancelFunc // nil when no job runs
	dir            string
	token          string
	ollama         *managedOllama
	ollamaStopping bool
	// engineMu guards playEngine, playPath and playOptions, so searches never hold mu.
	engineMu    sync.Mutex
	playEngine  searchEngine
	playPath    string
	playOptions engineOptions
}

type managedOllama struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (a *app) stopOllama() {
	a.mu.Lock()
	a.ollamaStopping = true
	instance := a.ollama
	a.mu.Unlock()
	if instance != nil {
		_ = instance.cmd.Process.Kill()
		<-instance.done
	}
}

func newApp(dir string) *app {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &app{
		ctx:      ctx,
		cancel:   cancel,
		dir:      dir,
		token:    hex.EncodeToString(token),
		settings: defaultSettings(),
		game:     chess.NewGame(),
		human:    chess.White,
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err == nil {
		s := defaultSettings()
		if err := json.Unmarshal(data, &s); err != nil {
			// Log only the error, never the file contents.
			log.Printf("warning: settings.json could not be parsed, using defaults: %v", err)
		} else if err := validSettings(s); err != nil {
			log.Printf("warning: settings.json is invalid, using defaults: %v", err)
		} else {
			s.APIKey = ""
			if s.Engine != "" && !filepath.IsAbs(s.Engine) {
				if absolute, err := filepath.Abs(s.Engine); err == nil {
					s.Engine = absolute
				}
			}
			a.settings = s
		}
	}
	pruneSamples(dir)
	return a
}

// shutdown cancels background jobs and waits up to timeout for them to return.
// It reports whether they all finished in time.
func (a *app) shutdown(timeout time.Duration) bool {
	a.cancel()
	done := make(chan struct{})
	go func() {
		a.jobs.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON: %v", err)
	}
}

// errBadDrill is returned when a saved drill position cannot be parsed.
var errBadDrill = fmt.Errorf("this drill position is invalid; re-analyse the player to rebuild drills")

func fail(w http.ResponseWriter, err error) {
	failStatus(w, http.StatusBadRequest, err)
}

// failStatus writes err as a JSON error response with the given status code.
func failStatus(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
		log.Printf("fail: %v", err)
	}
}

// unreachableError marks a failure to reach Chess.com, Lichess, or the model service.
type unreachableError struct{ error }

// failUpstream answers 502 when err is an unreachableError and 400 otherwise.
func failUpstream(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.As(err, new(unreachableError)) {
		code = http.StatusBadGateway
	}
	failStatus(w, code, err)
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	return json.NewDecoder(r.Body).Decode(v)
}

var syncFile = (*os.File).Sync

func atomicJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

// atomicWrite replaces path with data through a synced temp file and a rename,
// so a failed write leaves the old file intact.
func atomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".save-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = syncFile(f)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

// profilePath names a saved player's file. Lichess players have their own
// folder so they never replace a Chess.com player with the same name, while
// Chess.com and imported players keep the path older saves use. Callers check
// username with usernameRE and site with validProfileSite.
func profilePath(dir, site, username string) string {
	name := strings.ToLower(username) + ".json"
	if site == "lichess" {
		return filepath.Join(dir, "profiles", "lichess", name)
	}
	return filepath.Join(dir, "profiles", name)
}
func (a *app) saveProfile(p *profile) error {
	return atomicJSON(profilePath(a.dir, p.Site, p.Username), p)
}

// profiles lists saved players by file name, with Lichess players shown as
// "<username> (Lichess)". Usernames cannot contain spaces, so the label is unambiguous.
func (a *app) profiles() []string {
	names := []string{}
	for _, folder := range []struct{ path, label string }{{"", ""}, {"lichess", " (Lichess)"}} {
		entries, _ := os.ReadDir(filepath.Join(a.dir, "profiles", folder.path))
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				names = append(names, strings.TrimSuffix(e.Name(), ".json")+folder.label)
			}
		}
	}
	slices.Sort(names)
	return names
}

type previewResponse struct {
	Available   int  `json:"available"`
	Cached      bool `json:"cached"`
	Recommended int  `json:"recommended"`
}
type modelsResponse struct {
	Message string   `json:"message"`
	Models  []string `json:"models"`
}
type stateResponse struct {
	Board           boardResponse `json:"board"`
	EngineInstalled bool          `json:"engine_installed"`
	// EngineRelease is empty when the app did not install the engine in use.
	EngineRelease       string                  `json:"engine_release"`
	EngineReleasePinned string                  `json:"engine_release_pinned"`
	HasKey              bool                    `json:"has_key"`
	Job                 job                     `json:"job"`
	Profile             *profileSummaryResponse `json:"profile"`
	Profiles            []string                `json:"profiles"`
	Settings            settings                `json:"settings"`
}

// drillResponse is the JSON body of POST /api/drill. Fields are in
// alphabetical order of their JSON keys so the output matches the map it
// replaced, which encoding/json wrote with sorted keys.
type drillResponse struct {
	Correct bool     `json:"correct"`
	Fen     string   `json:"fen"`
	Legal   []string `json:"legal"`
	Loss    int      `json:"loss"`
	Message string   `json:"message"`
	// Solution is only sent after a reveal or a correct answer.
	Solution string `json:"solution,omitempty"`
}
type boardResponse struct {
	Fen     string        `json:"fen"`
	Human   string        `json:"human"`
	Legal   []string      `json:"legal"`
	Message string        `json:"message"`
	Outcome chess.Outcome `json:"outcome"`
	Turn    string        `json:"turn"`
}

func (a *app) state() stateResponse {
	settings := a.settings
	hasKey := settings.APIKey != ""
	settings.APIKey = ""
	settings.Folder = ""
	settings.Engine = ""
	release := ""
	// The release file stays on disk after a switch to a custom engine.
	// Ignore case because Windows paths can differ in case between runs.
	if local, err := filepath.Abs(localEngine()); err == nil && strings.EqualFold(a.settings.Engine, local) {
		release = installedRelease()
	}
	return stateResponse{Settings: settings, HasKey: hasKey, Profile: profileSummary(a.current), Profiles: a.profiles(), Job: a.job, Board: a.board(""), EngineInstalled: a.settings.Engine != "", EngineRelease: release, EngineReleasePinned: stockfishTag}
}
func (a *app) board(message string) boardResponse {
	pos := a.game.Position()
	moves := []string{}
	for _, m := range a.game.ValidMoves() {
		moves = append(moves, m.String())
	}
	return boardResponse{Fen: pos.String(), Legal: moves, Turn: strings.ToLower(pos.Turn().Name()), Human: strings.ToLower(a.human.Name()), Outcome: a.game.Outcome(), Message: message}
}

// begin runs fn in the background as the only job. Callers must hold a.mu.
// It fails only when another job is running.
// When fn stops because ctx was cancelled, its error must wrap ctx.Err().
func (a *app) begin(message string, fn func(ctx context.Context) error) error {
	if a.job.Busy {
		return fmt.Errorf("another task is running")
	}
	a.job = job{Busy: true, Message: message}
	ctx, cancel := context.WithCancel(a.ctx)
	a.cancelJob = cancel
	a.jobs.Add(1)
	go func() {
		defer a.jobs.Done()
		defer cancel()
		err := fn(ctx)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.cancelJob = nil
		a.job.Busy = false
		if errors.Is(err, context.Canceled) {
			a.job.Message = "Cancelled"
		} else if err != nil {
			a.job.Error = err.Error()
			a.job.Message = "Task failed"
		} else {
			a.job.Message = cmp.Or(a.job.result, "Ready")
			a.job.Percent = 100
		}
	}()
	return nil
}

// learn builds and saves a profile from a games file, the stored games of
// linked accounts, or one account's recent games. A profile of linked accounts
// is named and saved as its first account.
func (a *app) learn(ctx context.Context, site, username string, accounts []account, limit int, filename, content string) error {
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	var games []rawGame
	var p *profile
	var err error
	if filename != "" {
		games, p, err = importData(filename, []byte(content))
	} else {
		if len(accounts) > 0 {
			site, username = accounts[0].Site, accounts[0].Username
			games, err = storedGames(a.dir, accounts)
		} else {
			games, _, err = a.recent(ctx, site, username, true)
		}
		if err == nil {
			if limit == 0 {
				limit = recommendedGames(games)
			}
			games = games[:min(limit, len(games))]
		}
	}
	if err != nil {
		return err
	}
	if p == nil {
		if len(games) > 200 {
			return fmt.Errorf("import at most 200 games at a time")
		}
		e, err := startEngine(s.Engine, s.engineOptions())
		if err != nil {
			return err
		}
		defer e.Close()
		p, err = buildProfile(ctx, games, username, e, func(done, total int) {
			a.mu.Lock()
			a.job.Done = done
			a.job.Total = total
			a.job.Message = "Analysing moves"
			a.job.Percent = min(99, 10+done*89/max(1, total))
			a.mu.Unlock()
		})
		if err != nil {
			return err
		}
		if filename == "" {
			p.Site = site
			p.Accounts = accounts
		}
	}
	// A cancel can arrive during the last search or a file import.
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = a.saveProfile(p); err != nil {
		return err
	}
	a.mu.Lock()
	a.current = p
	a.game = chess.NewGame()
	a.human = chess.White
	a.mu.Unlock()
	return nil
}
func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, javascript)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, strings.ReplaceAll(page, "__TOKEN__", a.token))
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		writeJSON(w, a.state())
	})
	mux.HandleFunc("GET /api/progress", func(w http.ResponseWriter, r *http.Request) { a.mu.Lock(); defer a.mu.Unlock(); writeJSON(w, a.job) })
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		s := a.settings
		s.APIKey = ""
		writeJSON(w, s)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ready": true, "version": version})
	})
	mux.HandleFunc("POST /api/preview", func(w http.ResponseWriter, r *http.Request) {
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
				writeJSON(w, map[string]bool{"profile": true})
				return
			}
			if err == nil {
				if !usernameRE.MatchString(in.Username) {
					fail(w, fmt.Errorf("enter the player name from your games"))
					return
				}
				games = games[:min(8, len(games))]
				err = atomicJSON(samplePath(a.dir, "chesscom", in.Username), sample{games, time.Now().Unix(), true})
			}
		} else {
			games, cached, err = a.recent(r.Context(), in.Site, in.Username, false)
		}
		if err != nil {
			failUpstream(w, err)
			return
		}
		writeJSON(w, previewResponse{Available: len(games), Cached: cached, Recommended: recommendedGames(games)})
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			settings
			ClearKey bool `json:"clear_key"`
		}
		if err := decode(w, r, &input); err != nil {
			fail(w, err)
			return
		}
		if err := validSettings(input.settings); err != nil {
			fail(w, err)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.job.Busy {
			fail(w, fmt.Errorf("wait for the current task before changing settings"))
			return
		}
		s := input.settings
		// Only check a new path, so a saved legacy relative path still saves.
		if s.Engine != a.settings.Engine {
			if err := validEngine(s.Engine); err != nil {
				fail(w, err)
				return
			}
		}
		if s.APIKey == "" && !input.ClearKey {
			s.APIKey = a.settings.APIKey
		}
		// The settings form does not send engine options, so keep the saved ones.
		if s.EngineThreads == 0 {
			s.EngineThreads = a.settings.EngineThreads
		}
		if s.EngineHashMB == 0 {
			s.EngineHashMB = a.settings.EngineHashMB
		}
		safe := s
		safe.APIKey = ""
		if err := atomicJSON(filepath.Join(a.dir, "settings.json"), safe); err != nil {
			fail(w, err)
			return
		}
		// Analyse restarts the play engine when the engine path or options change.
		a.settings = s
		writeJSON(w, map[string]bool{"saved": true, "has_key": s.APIKey != ""})
	})
	mux.HandleFunc("POST /api/models", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		s := a.settings
		a.mu.Unlock()
		names, message := detectModels(r.Context(), s)
		writeJSON(w, modelsResponse{Message: message, Models: names})
	})
	mux.HandleFunc("GET /api/hardware", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		s := a.settings
		a.mu.Unlock()
		writeJSON(w, gpuUsage(r.Context(), s))
	})
	mux.HandleFunc("POST /api/hint", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Mode  string `json:"mode"`
			Index int    `json:"index"`
		}
		if err := decode(w, r, &in); err != nil {
			fail(w, err)
			return
		}
		a.mu.Lock()
		p, busy, fen := a.current, a.job.Busy, a.game.FEN()
		a.mu.Unlock()
		if p == nil {
			fail(w, fmt.Errorf("load a player first"))
			return
		}
		if busy {
			failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
			return
		}
		if in.Mode == "drill" && in.Index >= 0 && in.Index < len(p.Puzzles) {
			fen = p.Puzzles[in.Index].FEN
		}
		g, err := gameAt(fen)
		if err != nil {
			fail(w, errBadDrill)
			return
		}
		text, err := positionAdvice(p, g.Position(), a)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"text": shortText(text)})
	})
	mux.HandleFunc("POST /api/browse", func(w http.ResponseWriter, r *http.Request) {
		if runtime.GOOS != "windows" {
			fail(w, fmt.Errorf("paste the folder path on this operating system"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-WindowStyle", "Hidden", "-Command", `Add-Type -AssemblyName System.Windows.Forms; $picker = New-Object System.Windows.Forms.FolderBrowserDialog; $picker.Description = 'Choose your Ollama models folder'; if ($picker.ShowDialog() -eq 'OK') { [Console]::Write($picker.SelectedPath) }`)
		out, err := cmd.Output()
		if err != nil {
			fail(w, fmt.Errorf("folder picker unavailable; paste the path instead"))
			return
		}
		writeJSON(w, map[string]string{"folder": strings.TrimSpace(string(out))})
	})
	mux.HandleFunc("POST /api/ollama/start", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.ollamaStopping {
			fail(w, fmt.Errorf("the app is shutting down"))
			return
		}
		if a.ollama != nil {
			fail(w, fmt.Errorf("an app-managed Ollama instance is already running"))
			return
		}
		cmd, err := startOllama(a.settings)
		if err != nil {
			fail(w, err)
			return
		}
		instance := &managedOllama{cmd: cmd, done: make(chan struct{})}
		a.ollama = instance
		go func() {
			_ = cmd.Wait()
			a.mu.Lock()
			if a.ollama == instance {
				a.ollama = nil
			}
			close(instance.done)
			a.mu.Unlock()
		}()
		writeJSON(w, map[string]string{"message": "Ollama starting on port 11435. Wait a moment, then Detect models."})
	})
	mux.HandleFunc("POST /api/engine/install", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		err := a.begin("Downloading official Stockfish…", func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			// Stop the play engine so Windows lets the install replace its file.
			a.closeEngine()
			path, err := installEngine(ctx, func(percent int) { a.mu.Lock(); a.job.Percent = min(95, percent); a.mu.Unlock() })
			if err != nil {
				return err
			}
			e, err := newEngine(path, engineOptions{})
			if err != nil {
				return err
			}
			e.Close()
			a.closeEngine()
			a.mu.Lock()
			defer a.mu.Unlock()
			a.settings.Engine = path
			s := a.settings
			s.APIKey = ""
			return atomicJSON(filepath.Join(a.dir, "settings.json"), s)
		})
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})
	mux.HandleFunc("POST /api/learn", func(w http.ResponseWriter, r *http.Request) {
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
		if in.Accounts != nil && (in.Filename != "" || !validAccounts(in.Accounts) || in.Limit < 0 || in.Limit > 200) {
			fail(w, fmt.Errorf("link one or two accounts with valid sites and usernames, and 1–200 games"))
			return
		}
		if in.Accounts == nil && in.Filename == "" && (!usernameRE.MatchString(in.Username) || in.Limit < 0 || in.Limit > 200) {
			fail(w, fmt.Errorf("enter a valid username and 1–200 games"))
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
	})
	mux.HandleFunc("POST /api/sync", func(w http.ResponseWriter, r *http.Request) {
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
			if err != nil {
				return err
			}
			stored, err := loadStore(a.dir, in.Site, in.Username)
			if err != nil {
				return err
			}
			a.mu.Lock()
			a.job.result = fmt.Sprintf("Added %d games (%d stored)", added, len(stored))
			a.mu.Unlock()
			return nil
		})
		if err != nil {
			failStatus(w, http.StatusConflict, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})
	// Cancel asks the job to stop. A job already past its last check, such as an
	// install that is extracting, still finishes and reports "Ready".
	mux.HandleFunc("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("POST /api/load", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("POST /api/delete", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("GET /api/export", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.current == nil {
			fail(w, fmt.Errorf("load a player first"))
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+a.current.Username+`.json"`)
		writeJSON(w, a.current)
	})
	// games.pgn returns every stored game of one account as a PGN file.
	mux.HandleFunc("GET /api/games.pgn", func(w http.ResponseWriter, r *http.Request) {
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
			http.Error(w, "cannot read stored games", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-chess-pgn")
		w.Header().Set("Content-Disposition", `attachment; filename="`+site+"-"+username+`.pgn"`)
		w.Write(data)
	})
	mux.HandleFunc("POST /api/coach", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Mode     string `json:"mode"`
			Index    int    `json:"index"`
			Question string `json:"question"`
		}
		if err := decode(w, r, &in); err != nil {
			fail(w, err)
			return
		}
		a.mu.Lock()
		p, s, busy, fen := a.current, a.settings, a.job.Busy, a.game.FEN()
		a.mu.Unlock()
		if p != nil && in.Mode == "drill" && in.Index >= 0 && in.Index < len(p.Puzzles) {
			fen = p.Puzzles[in.Index].FEN
		}
		g, err := gameAt(fen)
		if err != nil {
			fail(w, errBadDrill)
			return
		}
		if p == nil {
			fail(w, fmt.Errorf("load a player first"))
			return
		}
		if busy {
			failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
			return
		}
		facts, err := positionAdvice(p, g.Position(), a)
		if err != nil {
			fail(w, err)
			return
		}
		answer, err := coachWithFacts(r.Context(), p, s, facts, in.Question)
		if err != nil {
			failUpstream(w, err)
			return
		}
		writeJSON(w, map[string]string{"text": answer})
	})
	mux.HandleFunc("POST /api/play", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Move  string `json:"move"`
			Reset bool   `json:"reset"`
			Color string `json:"color"`
		}
		if err := decode(w, r, &in); err != nil {
			fail(w, err)
			return
		}
		switch in.Color {
		case "", "white", "black":
		default:
			fail(w, fmt.Errorf("color must be white or black"))
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.current == nil {
			fail(w, fmt.Errorf("load a player first"))
			return
		}
		if a.job.Busy {
			failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
			return
		}
		if in.Reset {
			a.game = chess.NewGame()
			a.human = chess.White
			if in.Color == "black" {
				a.human = chess.Black
			}
		}
		if a.game.Outcome() != chess.NoOutcome {
			writeJSON(w, a.board("Game finished. Start a new game to continue."))
			return
		}
		snapshot := a.game.Clone()
		if in.Move != "" {
			if a.game.Position().Turn() != a.human {
				fail(w, fmt.Errorf("wait for opponent move"))
				return
			}
			m, err := legalMove(a.game.Position(), in.Move)
			if err != nil {
				fail(w, err)
				return
			}
			a.game.Move(m)
		}
		message := "Your move"
		if a.game.Outcome() == chess.NoOutcome && a.game.Position().Turn() != a.human {
			// Search on a copy without holding a.mu, then check nobody moved or reset meanwhile.
			game, pos, p := a.game, a.game.Position(), a.current
			g, err := gameAt(a.game.FEN())
			if err != nil {
				a.game = snapshot
				fail(w, err)
				return
			}
			var m *chess.Move
			var source string
			func() {
				a.mu.Unlock()
				defer a.mu.Lock() // re-lock even on panic, so the deferred Unlock stays balanced
				m, source, err = chooseMove(g.Position(), p, a)
			}()
			if a.game != game || a.game.Position() != pos {
				fail(w, fmt.Errorf("the game changed during the search; try again"))
				return
			}
			if err != nil {
				a.game = snapshot
				fail(w, err)
				return
			}
			message = (chess.AlgebraicNotation{}).Encode(a.game.Position(), m) + " " + source
			a.game.Move(m)
		}
		writeJSON(w, a.board(message))
	})
	mux.HandleFunc("POST /api/drill", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Index  int    `json:"index"`
			Move   string `json:"move"`
			Reveal bool   `json:"reveal"`
		}
		if err := decode(w, r, &in); err != nil {
			fail(w, err)
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.current == nil || in.Index < 0 || in.Index >= len(a.current.Puzzles) {
			fail(w, fmt.Errorf("no drill at this index"))
			return
		}
		q := a.current.Puzzles[in.Index]
		g, err := gameAt(q.FEN)
		if err != nil {
			fail(w, errBadDrill)
			return
		}
		correct := false
		message := "Find the strongest reply"
		if in.Move != "" {
			m, err := legalMove(g.Position(), in.Move)
			if err != nil {
				fail(w, err)
				return
			}
			correct = m.String() == q.Best
			if correct {
				message = "Correct — you found the engine's preferred reply."
			} else {
				message = "Try again, or reveal the engine's preferred reply."
			}
		}
		result := drillResponse{Correct: correct, Fen: q.FEN, Legal: []string{}, Loss: q.Loss, Message: message}
		for _, m := range g.ValidMoves() {
			result.Legal = append(result.Legal, m.String())
		}
		if in.Reveal || correct {
			m, _ := legalMove(g.Position(), q.Best)
			result.Solution = (chess.AlgebraicNotation{}).Encode(g.Position(), m)
		}
		writeJSON(w, result)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			// HTTP clients can omit the default port from the Host header.
			host, _, err = net.SplitHostPort(r.Host + ":80")
		}
		if err != nil || !isLoopbackHost(host) {
			http.Error(w, "local access only", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, e := url.Parse(origin)
			if e != nil || u.Host != r.Host || u.Scheme != "http" {
				http.Error(w, "origin rejected", http.StatusForbidden)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Header.Get("X-StockLlama") != a.token {
			http.Error(w, "session rejected; reload the app", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		mux.ServeHTTP(w, r)
	})
}
func checkAddr(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil || !isLoopbackHost(host) {
		return fmt.Errorf("STOCKLLAMA_ADDR must bind to 127.0.0.1, localhost, or [::1], for example 127.0.0.1:8765")
	}
	return nil
}

const shutdownTimeout = 5 * time.Second

func serveUntilDone(ctx context.Context, server *http.Server, listener net.Listener, timeout time.Duration) error {
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return err
	}
	return nil
}
func main() {
	a := newApp("data")
	address := os.Getenv("STOCKLLAMA_ADDR")
	if address == "" {
		address = "127.0.0.1:8765"
	}
	if err := checkAddr(address); err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal("Cannot start StockLlama: ", err)
	}
	server := &http.Server{Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Printf("StockLlama is ready: http://%s\nPress Ctrl+C to stop.\n", listener.Addr())
	if err := serveUntilDone(ctx, server, listener, shutdownTimeout); err != nil {
		log.Print(err)
	}
	if !a.shutdown(shutdownTimeout) {
		log.Print("background task did not stop in time")
	}
	a.stopOllama()
	a.closeEngine()
}
