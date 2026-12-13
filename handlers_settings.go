package main

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func (a *app) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.settings
	s.APIKey = ""
	writeJSON(w, s)
}

func (a *app) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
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
}

func (a *app) handleModels(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	names, message := detectModels(r.Context(), s)
	writeJSON(w, modelsResponse{Message: message, Models: names})
}

func (a *app) handleHardware(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	s := a.settings
	a.mu.Unlock()
	writeJSON(w, gpuUsage(r.Context(), s))
}

func (a *app) handleBrowse(w http.ResponseWriter, r *http.Request) {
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
}

func (a *app) handleOllamaStart(w http.ResponseWriter, r *http.Request) {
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
}

func (a *app) handleEngineInstall(w http.ResponseWriter, r *http.Request) {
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
}
