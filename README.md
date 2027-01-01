# StockLlama

[![CI](https://github.com/fukubie/StockLlama/actions/workflows/ci.yml/badge.svg)](https://github.com/fukubie/StockLlama/actions/workflows/ci.yml)
[![Security](https://github.com/fukubie/StockLlama/actions/workflows/security.yml/badge.svg)](https://github.com/fukubie/StockLlama/actions/workflows/security.yml)
[![OpenSSF Scorecard](https://api.securityscorecards.dev/projects/github.com/fukubie/StockLlama/badge)](https://scorecard.dev/viewer/?uri=github.com/fukubie/StockLlama)

A local chess trainer built with Go and Stockfish

![The training room with a board, player notes and the coach](docs/screenshot.png)

## Quick start

To run without Go use a [release binary](#download-a-release)

The steps below run the app from source

1. Install [Go](https://go.dev/dl/) 1.26 or newer and clone this repository
2. Start the app from the project directory
   - Windows: open `start.cmd`
   - macOS and Linux: run `./start.sh`, which needs `curl` or `wget`
3. The script builds the app when needed and opens `http://127.0.0.1:8765` in your browser
4. Use Settings to install Stockfish or choose an existing executable
5. Press Ctrl+C in the terminal to stop the app

To build and run by hand use the project directory

```sh
go build -trimpath -ldflags="-s -w" -o bin/stockllama .
./bin/stockllama
```

The app prints its local address
It accepts connections only from your own device
Set `STOCKLLAMA_ADDR` to use another local address such as `localhost:8765` or `[::1]:8765`

## Download a release

Each [release](https://github.com/fukubie/StockLlama/releases) has a binary for each platform and a `SHA256SUMS` file
Download the binary for your platform and `SHA256SUMS` into one directory
On Linux and macOS make the binary executable with `chmod +x`

Check the checksum and the build provenance before you run it

```sh
sha256sum -c --ignore-missing SHA256SUMS
gh attestation verify stockllama-linux-amd64 -R fukubie/StockLlama
```

On macOS use `shasum -a 256 -c --ignore-missing SHA256SUMS`

On Windows run `Get-FileHash .\stockllama-windows-amd64.exe -Algorithm SHA256` and compare the hash with the matching line in `SHA256SUMS`

Sign in with `gh auth login` before you run `gh attestation verify`

The attestation proves that the release workflow in this repository built the file

## Prepare for a player

Pick Chess.com or Lichess as the site
Enter a username and fetch recent games
The app recommends up to 20 games based on the sample
You can choose up to 50 games before analysis and more games take longer
The percentage shows completed analysis work

Recent imports are cached for one day and can be reused offline
Saved profiles remain available until you remove them
Exports contain chess data without local paths or API keys

PGN files need matching White or Black player names
CSV files need a pgn column with quoted full game text
JSON accepts a game array or an exported StockLlama profile
The import screen samples up to 50 games and recommends up to 20 for analysis

Use the synthetic [demo game](examples/demo.pgn) with the name PracticePartner

## Your games

Games come from the public [Chess.com](https://www.chess.com/news/view/published-data-api) and [Lichess](https://lichess.org/api) APIs without logging in, so only public games are fetched
Sync all games stores every standard game of the selected account in `data/games/<site>/<username>.pgn`
Later syncs add only new games
A very long Lichess history can take more than one sync and the status says when to sync again
Download games saves that file as PGN
Stored games stay on this device and are never uploaded

To learn from a Chess.com and a Lichess account in one profile sync both accounts first
Then fetch games for one and enter the other under Also include before analysis
The profile uses the stored games of both accounts and is saved under the first

## Coaching

Stockfish provides offline move recommendations without a language model
The right panel gives a short reply based on the current position
In Tactical practice it waits until you click Hint
Saved mistakes are cited when the position matches
A single mistake is described as one example rather than a proven weakness

Ollama and compatible API services are optional
Detect models in Settings or enter a model name
Ask uses the selected model while automatic hints stay with Stockfish
An API request sends the position summary to your chosen provider
Keys remain in memory and disappear when the app stops

The Ollama folder is detected on each device
It appears only in the local settings screen
Paths are absent from shared defaults and profile exports

Use GPU allows Ollama to choose GPU offloading
Turning it off requests CPU inference
A checkmark confirms detected hardware
GPU active appears only when Ollama reports video memory for the selected model
Stockfish uses the CPU
API inference runs on the provider hardware

## Resource limits

Stockfish uses one thread and a 16 MB hash table by default
To trade more CPU and memory for deeper analysis stop the app and edit `data/settings.json`
Set `engine_threads` from 1 to 128 and `engine_hash_mb` from 1 to 4096
Settings with values outside these bounds are rejected
Quick analysis studies every player move in each selected game
All observed moves still enter the player model
Repeated positions share cached analysis
The play engine is reused until its path changes or the app stops
Progress polling sends a small status object

Local model replies have a short output budget and a 2048 token context
Models are kept loaded for 30 seconds after a request
Move modeling uses observed frequencies rather than neural network training
Short searches are approximate and other replies may also be good

## Tests

```sh
go test -cover ./...
go vet ./...
```

Set `STOCKLLAMA_TEST_ENGINE` to your engine executable for real engine checks
Browser checks need a running app and a Chromium browser

```sh
npm ci
npm run test:gui
```

Set `CHROME_PATH` if Chrome is installed somewhere else
Set `STOCKLLAMA_LIVE_TEST=1` to include a live username import

## Contribute

Read [the contributing guide](CONTRIBUTING.md)
Source uses [GPLv3 or later](LICENSE)
The chess library is [notnil chess](https://github.com/notnil/chess) under MIT
The [sounds](ui/sounds/README.md) are by [Enigmahack](https://github.com/Enigmahack) from [Lichess](https://github.com/lichess-org/lila) under AGPLv3 or later
Downloaded Stockfish binaries retain their GPL license
Engines and model weights are stored locally and ignored by Git

## References

[Chess public API](https://support.chess.com/en/articles/9650547-what-is-the-pubapi-and-how-do-i-use-it)

[Ollama model listing](https://docs.ollama.com/api/tags)

[Ollama GPU status](https://docs.ollama.com/api/ps)
