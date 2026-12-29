package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type progressReader struct {
	reader      io.Reader
	total, read int64
	notify      func(int)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.reader.Read(b)
	p.read += int64(n)
	if p.total > 0 && p.notify != nil {
		p.notify(int(p.read * 95 / p.total))
	}
	return n, err
}

// stockfishTag is the official Stockfish release the installer downloads.
// Dependabot cannot bump it; see CONTRIBUTING.md.
const stockfishTag = "sf_19"

// localEngine returns the relative path installEngine installs Stockfish to.
func localEngine() string {
	path := filepath.Join("engines", "stockfish-local")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	return path
}

// installedRelease returns the Stockfish release tag recorded by the last
// successful install, or "" if none is recorded.
func installedRelease() string {
	b, _ := os.ReadFile(filepath.Join("engines", "Stockfish-RELEASE.txt"))
	return strings.TrimSpace(string(b))
}

// stockfishAsset returns the index of the release asset to download for goos
// and goarch, or -1 if none fits. macOS ships one universal build for both
// architectures; other systems ship one universal build per architecture,
// so an architecture with no official build matches nothing.
func stockfishAsset(names []string, goos, goarch string) int {
	arch := map[string]string{"amd64": "x86-64", "arm64": "arm64", "riscv64": "riscv64"}[goarch]
	if arch == "" && goos != "darwin" {
		return -1
	}
	for i, n := range names {
		if goos == "darwin" {
			if strings.HasPrefix(n, "stockfish-macos-universal") {
				return i
			}
		} else if strings.Contains(n, goos+"-"+arch) && strings.Contains(n, "universal") {
			return i
		}
	}
	return -1
}

func installEngine(ctx context.Context, notify ...func(int)) (_ string, err error) {
	step := "fetch release"
	defer func() {
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("engine install failed", "step", step, "cause", errorCause(err))
		}
	}()
	var release struct {
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := getJSON(ctx, apiClient, "https://api.github.com/repos/official-stockfish/Stockfish/releases/tags/"+stockfishTag, &release); err != nil {
		return "", fmt.Errorf("cannot fetch official Stockfish release from GitHub: %w", err)
	}
	step = "choose build"
	names := make([]string, len(release.Assets))
	for i, a := range release.Assets {
		names[i] = a.Name
	}
	url, name, digest := "", "", ""
	if i := stockfishAsset(names, runtime.GOOS, runtime.GOARCH); i >= 0 {
		a := release.Assets[i]
		url, name, digest = a.URL, a.Name, a.Digest
	}
	if url == "" {
		return "", fmt.Errorf("no universal Stockfish build found. Download it from stockfishchess.org and set its path")
	}
	if !strings.HasPrefix(url, "https://github.com/official-stockfish/Stockfish/releases/download/") {
		return "", fmt.Errorf("unexpected Stockfish download URL")
	}
	step = "download"
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("User-Agent", userAgent)
	// The archive is large, so the download has no overall client timeout;
	// the caller's context bounds it instead.
	download := &http.Client{Transport: apiClient.Transport, CheckRedirect: apiClient.CheckRedirect}
	res, err := download.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("engine download cancelled or timed out: %w", ctx.Err())
		}
		return "", fmt.Errorf("stockfish download failed")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("stockfish download returned %d", res.StatusCode)
	}
	os.MkdirAll("engines", 0700)
	file, err := os.CreateTemp("engines", "download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	var reader io.Reader = res.Body
	if len(notify) > 0 {
		reader = &progressReader{reader: res.Body, total: res.ContentLength, notify: notify[0]}
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(reader, 200<<20))
	file.Close()
	if err != nil && ctx.Err() != nil {
		return "", fmt.Errorf("engine download cancelled or timed out: %w", ctx.Err())
	}
	if err != nil || n >= 200<<20 {
		return "", fmt.Errorf("engine download incomplete or too large")
	}
	step = "verify checksum"
	if digest == "" || digest != "sha256:"+hex.EncodeToString(hash.Sum(nil)) {
		return "", fmt.Errorf("engine download failed checksum verification")
	}
	step = "extract"
	destination := localEngine()
	isEngine := func(name string) bool {
		base := filepath.Base(name)
		return strings.HasPrefix(base, "stockfish") && (strings.HasSuffix(base, ".exe") || !strings.Contains(base, "."))
	}
	// Only extract the engine and its license; do not trust paths from archives.
	write := func(name string, r io.Reader) error {
		base := filepath.Base(name)
		target := ""
		if isEngine(name) {
			target = destination
		}
		if strings.EqualFold(base, "Copying.txt") {
			target = filepath.Join("engines", "Stockfish-LICENSE.txt")
		}
		if target == "" {
			return nil
		}
		// Extract next to the target and rename it into place, so a failed
		// extraction never leaves a partial file at the target. The temp name
		// must not contain "stockfish", or enginePath could pick a leftover.
		f, e := os.CreateTemp("engines", "extract-*")
		if e != nil {
			return e
		}
		defer os.Remove(f.Name())
		_, e = io.Copy(f, io.LimitReader(r, 150<<20))
		if c := f.Close(); e == nil {
			e = c
		}
		if e == nil {
			e = os.Chmod(f.Name(), 0700)
		}
		if e == nil {
			e = os.Rename(f.Name(), target)
		}
		return e
	}
	// walk calls visit for each regular file in the archive.
	walk := func(visit func(name string, r io.Reader) error) error {
		if strings.HasSuffix(name, ".zip") {
			z, e := zip.OpenReader(file.Name())
			if e != nil {
				return e
			}
			defer z.Close()
			for _, entry := range z.File {
				if entry.FileInfo().IsDir() {
					continue
				}
				r, e := entry.Open()
				if e != nil {
					return e
				}
				e = visit(entry.Name, r)
				r.Close()
				if e != nil {
					return e
				}
			}
			return nil
		}
		f, e := os.Open(file.Name())
		if e != nil {
			return e
		}
		defer f.Close()
		gz, e := gzip.NewReader(f)
		if e != nil {
			return e
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				return nil
			}
			if e != nil {
				return e
			}
			if h.Typeflag == tar.TypeReg {
				if e = visit(h.Name, tr); e != nil {
					return e
				}
			}
		}
	}
	// Count engine entries before writing anything, so an archive with
	// none or several leaves the installed engine untouched.
	engines := 0
	if err := walk(func(name string, _ io.Reader) error {
		if isEngine(name) {
			engines++
		}
		return nil
	}); err != nil {
		return "", err
	}
	if engines > 1 {
		return "", fmt.Errorf("engine download contains more than one Stockfish executable")
	}
	if engines == 0 {
		return "", fmt.Errorf("engine executable not found in download")
	}
	if err := walk(write); err != nil {
		return "", err
	}
	if _, err = os.Stat(destination); err != nil {
		return "", fmt.Errorf("engine executable not found in download")
	}
	step = "record release"
	// Record the release through a temp file renamed into place, like write.
	// The .txt extension keeps enginePath from treating it as an engine.
	f, err := os.CreateTemp("engines", "release-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(stockfishTag)
	if c := f.Close(); err == nil {
		err = c
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join("engines", "Stockfish-RELEASE.txt"))
	}
	if err != nil {
		return "", err
	}
	return filepath.Abs(destination)
}
