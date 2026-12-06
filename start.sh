#!/bin/sh
# Build if needed, start StockLlama, wait for /health, then open the browser.
# Linux and macOS counterpart of start.ps1.
set -eu

cd "$(dirname "$0")"
root=$(pwd)
binary="$root/bin/stockllama"
address=${STOCKLLAMA_ADDR:-127.0.0.1:8765}
app_url="http://$address"

fail() {
    echo "start.sh: $*" >&2
    exit 1
}

case $address in
    127.0.0.1:* | localhost:* | '[::1]:'*) ;;
    *) fail "STOCKLLAMA_ADDR must bind to 127.0.0.1, localhost, or [::1], for example 127.0.0.1:8765." ;;
esac
case ${address##*:} in
    *[!0]*) ;;
    *) fail "STOCKLLAMA_ADDR must use a fixed port, for example 127.0.0.1:8765." ;;
esac

if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
    fail "curl or wget is required to check that the app is ready."
fi

fetch_health() {
    if command -v curl >/dev/null 2>&1; then
        curl -fsg --noproxy "*" --max-time 1 "$app_url/health" 2>/dev/null
    elif command -v wget >/dev/null 2>&1; then
        wget -qO- --no-proxy -T 1 "$app_url/health" 2>/dev/null
    fi
}

is_ready() {
    case $(fetch_health) in
        *'"ready":true'* | *'"ready": true'*) return 0 ;;
        *) return 1 ;;
    esac
}

open_browser() {
    if [ "$(uname -s)" = Darwin ] && command -v open >/dev/null 2>&1; then
        open "$app_url" >/dev/null 2>&1 || true
    elif command -v xdg-open >/dev/null 2>&1; then
        xdg-open "$app_url" >/dev/null 2>&1 || true
    else
        echo "Open $app_url in your browser."
    fi
}

needs_build() {
    [ -f "$binary" ] || return 0
    [ -n "$(find . -maxdepth 1 -name '*.go' -newer "$binary" -print -quit)" ] && return 0
    [ -n "$(find go.mod go.sum ui/index.html ui/app.js -newer "$binary" -print -quit 2>/dev/null)" ] && return 0
    return 1
}

if is_ready; then
    open_browser
    exit 0
fi

if needs_build; then
    if command -v go >/dev/null 2>&1; then
        go_cmd=go
    elif [ -x "$root/.tools/go/bin/go" ]; then
        go_cmd="$root/.tools/go/bin/go"
        GOCACHE="$root/.tools/cache"
        GOMODCACHE="$root/.tools/mod"
        export GOCACHE GOMODCACHE
    else
        fail "Go was not found. Install Go from https://go.dev/dl/, then run start.sh again."
    fi
    mkdir -p bin
    "$go_cmd" build -trimpath -ldflags="-s -w" -o "$binary" . || fail "Build failed."
fi

stop_app() {
    trap - EXIT INT TERM
    if kill -0 "$app_pid" 2>/dev/null; then
        # The app only handles SIGINT, which lets it stop Ollama and the engine.
        kill -INT "$app_pid" 2>/dev/null || true
        wait "$app_pid" 2>/dev/null || true
    fi
}

"$binary" &
app_pid=$!
trap stop_app EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

deadline=$(($(date +%s) + 5))
until is_ready; do
    if ! kill -0 "$app_pid" 2>/dev/null; then
        # Another launcher may have won the race for the port.
        if is_ready; then
            open_browser
            exit 0
        fi
        fail "StockLlama exited before it was ready."
    fi
    [ "$(date +%s)" -lt "$deadline" ] || fail "The app did not start. Check that $address is free."
    sleep 0.1
done

echo "StockLlama: $app_url - press Ctrl+C to stop."
open_browser
if wait "$app_pid"; then
    :
else
    status=$?
    # A second launcher that lost the bind race exits here while the winner serves.
    is_ready && exit 0
    exit "$status"
fi
