package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/notnil/chess"
)

// errorBody returns the error field of a JSON error response.
func errorBody(t *testing.T, data []byte) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("error response is not JSON: %q", data)
	}
	return body.Error
}

func TestMissingSavedPlayerIsNotFound(t *testing.T) {
	a := newApp(t.TempDir())
	for _, endpoint := range []string{"load", "delete"} {
		code, data := request(t, a, "POST", "/api/"+endpoint, map[string]string{"username": "absent"})
		if code != http.StatusNotFound || errorBody(t, data) != "saved player not found" {
			t.Errorf("%s: status = %d %s, want 404 with saved player not found", endpoint, code, data)
		}
	}
}

func TestBusyJobIsConflict(t *testing.T) {
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/api/learn", map[string]any{"username": "target", "limit": 1}},
		{"/api/sync", map[string]string{"site": "chesscom", "username": "target"}},
		{"/api/load", map[string]string{"username": "target"}},
		{"/api/delete", map[string]string{"username": "target"}},
		{"/api/hint", map[string]any{}},
		{"/api/eval", map[string]string{"fen": chess.StartingPosition().String()}},
		{"/api/coach", map[string]any{}},
		{"/api/play", map[string]any{}},
		{"/api/undo", map[string]any{}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			a := newApp(t.TempDir())
			a.current = fixture(t)
			a.job.Busy = true
			code, data := request(t, a, "POST", tc.path, tc.body)
			if code != http.StatusConflict || errorBody(t, data) == "" {
				t.Fatalf("status = %d %s, want 409 with an error", code, data)
			}
		})
	}
}

func TestUnreachableUpstreamIsBadGateway(t *testing.T) {
	for _, site := range []string{"chesscom", "lichess"} {
		t.Run(site, func(t *testing.T) {
			useTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial tcp: connection refused")
			}))
			code, data := request(t, newApp(t.TempDir()), "POST", "/api/preview", map[string]string{"username": "target", "site": site})
			if code != http.StatusBadGateway || !strings.Contains(errorBody(t, data), "cannot reach") {
				t.Fatalf("status = %d %s, want 502 with cannot reach", code, data)
			}
		})
	}
	t.Run("site error stays a bad request", func(t *testing.T) {
		useTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
		}))
		code, data := request(t, newApp(t.TempDir()), "POST", "/api/preview", map[string]string{"username": "target"})
		if code != http.StatusBadRequest {
			t.Fatalf("status = %d %s, want 400", code, data)
		}
	})
	t.Run("model", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		a := newApp(t.TempDir())
		a.current = fixture(t)
		a.settings = settings{Provider: "ollama", Endpoint: server.URL, Model: "test:small", Engine: "missing-engine"}
		code, data := request(t, a, "POST", "/api/coach", map[string]any{})
		if code != http.StatusBadGateway || !strings.Contains(errorBody(t, data), "cannot reach the selected model service") {
			t.Fatalf("status = %d %s, want 502 with cannot reach the selected model service", code, data)
		}
	})
}
