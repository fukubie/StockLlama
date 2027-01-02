package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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

//go:embed ui/theme.js
var themeScript string

//go:embed ui/app.css
var stylesheet string

//go:embed ui/sounds/*.mp3
var soundFiles embed.FS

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
var errBadDrill = fmt.Errorf("this drill position is invalid. Re-analyse the player to rebuild drills")

// fail answers 502 when err is an unreachableError and 400 otherwise.
func fail(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.As(err, new(unreachableError)) {
		code = http.StatusBadGateway
	}
	failStatus(w, code, err)
}

// failStatus writes err as a JSON error response with the given status code.
func failStatus(w http.ResponseWriter, code int, err error) {
	if code >= 500 {
		slog.Error("request failed", "status", code, "cause", errorCause(err))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
		log.Printf("fail: %v", err)
	}
}

// unreachableError marks a failure to reach Chess.com, Lichess, or the model service.
// Its text is logged, so it must be fixed and never hold a URL, name, or key.
type unreachableError struct{ error }

// errorCause describes err for the log. The full text of an error can hold
// paths, player names, PGN, or keys, so only known safe text is returned.
func errorCause(err error) string {
	var unreachable unreachableError
	var status statusError
	var errno syscall.Errno
	switch {
	case errors.As(err, &unreachable):
		return unreachable.Error()
	case errors.As(err, &status):
		return status.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, exec.ErrNotFound):
		return "file not found"
	case errors.As(err, &errno):
		return errno.Error()
	case errors.Is(err, errRequest):
		return errRequest.Error()
	}
	return "other"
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
	Correct bool   `json:"correct"`
	Fen     string `json:"fen"`
	// Kind and Phase are empty for drills saved before they were tagged.
	Kind     string   `json:"kind,omitempty"`
	LastMove string   `json:"last_move,omitempty"`
	Legal    []string `json:"legal"`
	Loss     int      `json:"loss"`
	Message  string   `json:"message"`
	// Next is the index of the drill to show after this one.
	Next  int    `json:"next"`
	Phase string `json:"phase,omitempty"`
	// Solution is only sent after a reveal or a correct answer.
	Solution    string `json:"solution,omitempty"`
	SolvedCount int    `json:"solved_count"`
	// WinDrop is 0 for drills saved before it was recorded.
	WinDrop int `json:"win_drop"`
}
type boardResponse struct {
	// Check is the square of the king in check, or empty.
	Check   string        `json:"check"`
	Fen     string        `json:"fen"`
	History []historyMove `json:"history"`
	Human   string        `json:"human"`
	// LastMove is the UCI of the last ply, or empty before the first move.
	LastMove string        `json:"last_move"`
	Legal    []string      `json:"legal"`
	Message  string        `json:"message"`
	Outcome  chess.Outcome `json:"outcome"`
	Turn     string        `json:"turn"`
}

// historyMove is one ply of the game; FEN is the position after the move.
type historyMove struct {
	SAN string `json:"san"`
	UCI string `json:"uci"`
	FEN string `json:"fen"`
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
	history := []historyMove{}
	positions := a.game.Positions()
	played := a.game.Moves()
	for i, m := range played {
		history = append(history, historyMove{SAN: (chess.AlgebraicNotation{}).Encode(positions[i], m), UCI: m.String(), FEN: positions[i+1].String()})
	}
	last, check := "", ""
	if len(history) > 0 {
		last = history[len(history)-1].UCI
		if played[len(played)-1].HasTag(chess.Check) {
			for sq, p := range pos.Board().SquareMap() {
				if p.Type() == chess.King && p.Color() == pos.Turn() {
					check = sq.String()
				}
			}
		}
	}
	return boardResponse{Check: check, Fen: pos.String(), History: history, LastMove: last, Legal: moves, Turn: strings.ToLower(pos.Turn().Name()), Human: strings.ToLower(a.human.Name()), Outcome: a.game.Outcome(), Message: message}
}

// begin runs fn in the background as the only job. Callers must hold a.mu.
// It fails only when another job is running.
// When fn stops because ctx was cancelled, its error must wrap ctx.Err().
// message is logged, so it must be fixed text.
func (a *app) begin(message string, fn func(ctx context.Context) error) error {
	if a.job.Busy {
		return fmt.Errorf("another task is running")
	}
	a.job = job{Busy: true, Message: message}
	ctx, cancel := context.WithCancel(a.ctx)
	a.cancelJob = cancel
	a.jobs.Add(1)
	slog.Info("job started", "job", message)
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
			slog.Info("job ended", "job", message, "outcome", "cancelled")
		} else if err != nil {
			a.job.Error = err.Error()
			a.job.Message = "Task failed"
			slog.Error("job ended", "job", message, "outcome", "failed", "cause", errorCause(err))
		} else {
			a.job.Message = cmp.Or(a.job.result, "Ready")
			a.job.Percent = 100
			slog.Info("job ended", "job", message, "outcome", "done")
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
	var warning string
	var err error
	if filename != "" {
		games, p, err = importData(filename, []byte(content))
	} else {
		if len(accounts) > 0 {
			site, username = accounts[0].Site, accounts[0].Username
			games, warning, err = storedGames(a.dir, accounts)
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
			// A cancel can arrive while the engine starts; then the start's
			// failure is not why the job stopped.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		defer e.Close()
		p, err = buildProfile(ctx, games, username, e, func(done, total int, message string) {
			a.mu.Lock()
			a.job.Done = done
			a.job.Total = total
			a.job.Message = message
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
	// Save under the lock so a drill answer cannot write the old profile over the new one.
	a.mu.Lock()
	defer a.mu.Unlock()
	if err = a.saveProfile(p); err != nil {
		return err
	}
	a.job.result = warning
	a.current = p
	a.game = chess.NewGame()
	a.human = chess.White
	return nil
}
func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, javascript)
	})
	mux.HandleFunc("GET /theme.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, themeScript)
	})
	mux.HandleFunc("GET /app.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		io.WriteString(w, stylesheet)
	})
	mux.HandleFunc("GET /sounds/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		data, err := soundFiles.ReadFile("ui/sounds/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		// Go has no built-in type for mp3.
		w.Header().Set("Content-Type", "audio/mpeg")
		// Safari plays audio only from a server that answers range requests.
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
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
	mux.HandleFunc("GET /api/settings", a.handleGetSettings)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ready": true, "version": version})
	})
	mux.HandleFunc("POST /api/preview", a.handlePreview)
	mux.HandleFunc("POST /api/settings", a.handleSaveSettings)
	mux.HandleFunc("POST /api/models", a.handleModels)
	mux.HandleFunc("GET /api/hardware", a.handleHardware)
	mux.HandleFunc("POST /api/hint", a.handleHint)
	mux.HandleFunc("POST /api/eval", a.handleEval)
	mux.HandleFunc("POST /api/browse", a.handleBrowse)
	mux.HandleFunc("POST /api/ollama/start", a.handleOllamaStart)
	mux.HandleFunc("POST /api/engine/install", a.handleEngineInstall)
	mux.HandleFunc("POST /api/learn", a.handleLearn)
	mux.HandleFunc("POST /api/sync", a.handleSync)
	// Cancel asks the job to stop. A job already past its last check, such as an
	// install that is extracting, still finishes and reports "Ready".
	mux.HandleFunc("POST /api/cancel", a.handleCancel)
	mux.HandleFunc("POST /api/load", a.handleLoad)
	mux.HandleFunc("POST /api/delete", a.handleDelete)
	mux.HandleFunc("GET /api/export", a.handleExport)
	// games.pgn returns every stored game of one account as a PGN file.
	mux.HandleFunc("GET /api/games.pgn", a.handleGamesPGN)
	mux.HandleFunc("POST /api/coach", a.handleCoach)
	mux.HandleFunc("POST /api/play", a.handlePlay)
	mux.HandleFunc("POST /api/undo", a.handleUndo)
	mux.HandleFunc("POST /api/drill", a.handleDrill)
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
			http.Error(w, "session rejected. Reload the app", http.StatusForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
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
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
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
