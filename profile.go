package main

import (
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/notnil/chess"
)

// drillDrop is the win % drop at or above which a move is saved as a drill.
const drillDrop = 10

// drillLoss is the least centipawn loss recorded when a forced mate gets much longer.
const drillLoss = 120

// maxCachedEvals caps the evaluations one profile build keeps. A build caches
// up to one position per ply plus the start, and games have no ply limit, so 50
// games of 100 plies need about 5,000; 16384 leaves room for 50 averaging 327.
const maxCachedEvals = 16384

// habitMin is the number of matching saved mistakes at or above which a
// pattern counts as a habit rather than a single example.
const habitMin = 2

// gamePhases lists every phase gamePhase can return.
var gamePhases = []string{"opening", "middlegame", "endgame"}

// mistakeKinds lists every kind a saved mistake can have, in the order
// mistakeKind checks them; blunder is the fallback.
var mistakeKinds = []string{"missed_mate", "allowed_mate", "hanging_piece", "bad_trade", "material_loss", "missed_tactic", "lost_advantage", "blunder"}

// kindNames gives each of mistakeKinds in plain English.
var kindNames = map[string]string{
	"missed_mate":    "missed mates",
	"allowed_mate":   "allowed mates",
	"hanging_piece":  "hung pieces",
	"bad_trade":      "bad trades",
	"material_loss":  "material losses",
	"missed_tactic":  "missed tactics",
	"lost_advantage": "lost advantages",
	"blunder":        "blunders",
}

// mistakeKind names the kind of error move was. a scores before, with the
// player to move and a.Move their best move; b scores after, with the
// opponent to move and b.Move their best reply. An empty or illegal best
// move counts as no capture and no check.
func mistakeKind(before, after *chess.Position, move *chess.Move, a, b evaluation) string {
	captures := func(m *chess.Move) bool { return m != nil && (m.HasTag(chess.Capture) || m.HasTag(chess.EnPassant)) }
	best, _ := legalMove(before, a.Move)
	reply, _ := legalMove(after, b.Move)
	switch {
	case mateDistance(a.CP) > 0:
		return "missed_mate"
	case mateDistance(b.CP) > 0:
		return "allowed_mate"
	case captures(reply) && reply.S2() == move.S2() && !captures(move):
		return "hanging_piece"
	case captures(reply) && reply.S2() == move.S2():
		return "bad_trade"
	case captures(reply):
		return "material_loss"
	case best != nil && (captures(best) || best.HasTag(chess.Check)) && best.String() != move.String():
		return "missed_tactic"
	case a.CP >= 200 && -b.CP < 100:
		return "lost_advantage"
	}
	return "blunder"
}

// buildProfile keeps the keepPuzzles drills with the largest win % drop. maxPuzzles is the
// import limit and stays at 64 so profiles exported by v0.1.0 still load;
// maxPositions is far above what 200 games can produce.
const (
	keepPuzzles  = 50
	maxPuzzles   = 64
	maxPositions = 50000
)

type puzzle struct {
	FEN     string `json:"fen"`
	Best    string `json:"best_move"`
	Loss    int    `json:"loss_cp"`
	WinDrop int    `json:"win_drop,omitempty"` // win % points lost; 0 in older saves
	Played  string `json:"played"`
	Phase   string `json:"phase,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Opening string `json:"opening,omitempty"`
	Seen    int    `json:"seen_count,omitempty"` // moves checked on this drill
	Solved  bool   `json:"solved,omitempty"`
	Repeats int    `json:"repeats,omitempty"` // times the mistake was made again; 0 in older saves
}

// nextDrill returns the first unsolved drill after i, wrapping around. When
// every drill is solved it returns the one seen least other than i, so practice
// continues. It returns i only when no other drill qualifies.
func nextDrill(p []puzzle, i int) int {
	least := -1
	for k := 1; k <= len(p); k++ {
		j := (i + k) % len(p)
		if !p[j].Solved {
			return j
		}
		if least < 0 || (j != i && p[j].Seen < p[least].Seen) {
			least = j
		}
	}
	return least
}

type profile struct {
	Version  int                       `json:"version"`
	Username string                    `json:"username"`
	Site     string                    `json:"site,omitempty"`     // "chesscom" or "lichess"; empty in older saves and when /api/learn gets a games file directly
	Accounts []account                 `json:"accounts,omitempty"` // the linked accounts a profile was learned from, so it can be learned again
	Games    int                       `json:"games"`
	Skipped  int                       `json:"skipped"`
	Moves    map[string]map[string]int `json:"moves"`
	Openings map[string]int            `json:"openings"`
	Record   map[string]int            `json:"record"`
	Puzzles  []puzzle                  `json:"puzzles"`
	Analysed int                       `json:"analysed_moves"`
	Loss     int                       `json:"loss_cp_total"`
	Rating   int                       `json:"rating,omitempty"` // the player's average rating over the studied games; 0 when none has one
}
type rawGame struct {
	PGN   string `json:"pgn"`
	Rules string `json:"rules"`
	End   int64  `json:"end_time"`
	// Player is the account name to find in White or Black; empty means the profile's username.
	Player string `json:"-"`
}

// account is one linked player on Chess.com or Lichess.
type account struct {
	Site     string `json:"site"`
	Username string `json:"username"`
}

type recentHeap []rawGame

func (h recentHeap) Len() int           { return len(h) }
func (h recentHeap) Less(i, j int) bool { return h[i].End < h[j].End }
func (h recentHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *recentHeap) Push(v any)        { *h = append(*h, v.(rawGame)) }
func (h *recentHeap) Pop() any          { old := *h; v := old[len(old)-1]; *h = old[:len(old)-1]; return v }

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,30}$`)

// archiveMonth matches the part of a monthly archive URL after the player's games path.
var archiveMonth = regexp.MustCompile(`^/\d{4}/\d{2}$`)

func key(pos *chess.Position) string { return strings.Join(strings.Fields(pos.String())[:4], " ") }
func legalMove(pos *chess.Position, text string) (*chess.Move, error) {
	for _, m := range pos.ValidMoves() {
		if m.String() == text || (chess.AlgebraicNotation{}).Encode(pos, m) == text {
			return m, nil
		}
	}
	return nil, fmt.Errorf("illegal move. Select a highlighted square or enter SAN / UCI")
}
func gameAt(fen string) (*chess.Game, error) {
	option, err := chess.FEN(fen)
	if err != nil {
		return nil, err
	}
	return chess.NewGame(option), nil
}

var errRequest = errors.New("request failed")

// errSyncUnfinished reports a sync that saved the games it received before the
// download was cut off. The next sync continues from there.
var errSyncUnfinished = errors.New("the sync is not finished")

// maxBody is the most bytes getBody lets a caller read from one response.
const maxBody = 32 << 20

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("server returned %d", int(e)) }

// getBody returns source-neutral errors; callers add wording for the site they called.
// With retry, one 429 is retried after the wait the server asks for, capped at 5
// seconds. Lichess asks clients to wait a full minute, so its callers pass false.
// The returned body is capped at 32 MiB and must be closed.
func getBody(ctx context.Context, client *http.Client, url, accept string, retry bool) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", accept)
	res, err := client.Do(req)
	if retry && err == nil && res.StatusCode == http.StatusTooManyRequests {
		res.Body.Close()
		wait := time.Second
		if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s >= 0 {
			wait = min(time.Duration(s)*time.Second, 5*time.Second)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", errRequest, ctx.Err())
		case <-time.After(wait):
		}
		res, err = client.Do(req)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRequest, err)
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, statusError(res.StatusCode)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(res.Body, maxBody), res.Body}, nil
}
func getJSON(ctx context.Context, client *http.Client, url string, target any) error {
	body, err := getBody(ctx, client, url, "application/json", true)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(body).Decode(target)
}
func chessComError(err error) error {
	var status statusError
	if errors.As(err, &status) {
		if status == http.StatusTooManyRequests {
			return errors.New("chess.com is rate limiting requests. Try again in a minute")
		}
		return fmt.Errorf("chess.com returned %d. Check the username or try again later", int(status))
	}
	if errors.Is(err, errRequest) && !errors.Is(err, context.Canceled) {
		return unreachableError{fmt.Errorf("cannot reach Chess.com. Check your internet connection or import a file")}
	}
	return err
}
func lichessError(err error) error {
	var status statusError
	if errors.As(err, &status) {
		switch status {
		case http.StatusTooManyRequests:
			return errors.New("lichess.org is rate limiting requests. Wait a minute and try again")
		case http.StatusNotFound:
			return errors.New("lichess.org has no player with that name")
		}
		return fmt.Errorf("lichess.org returned %d. Try again later", int(status))
	}
	if errors.Is(err, errRequest) && !errors.Is(err, context.Canceled) {
		return unreachableError{errors.New("cannot reach lichess.org. Check your internet connection or import a file")}
	}
	return err
}

// fetchGames returns a player's most recent standard games from their last three
// months. When a month fails it returns the newer games with the error.
func fetchGames(ctx context.Context, client *http.Client, base, username string, limit int) ([]rawGame, error) {
	if !usernameRE.MatchString(username) || limit < 1 || limit > 200 {
		return nil, fmt.Errorf("valid username and 1–200 games required")
	}
	base = strings.TrimRight(base, "/") + "/" + strings.ToLower(username) + "/games"
	// Each Chess.com URL gets 12 seconds, including one 429 retry and its wait.
	get := func(url string, target any) error {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		return getJSON(ctx, client, url, target)
	}
	var archives struct {
		Archives []string `json:"archives"`
	}
	if err := get(base+"/archives", &archives); err != nil {
		return nil, chessComError(err)
	}
	result := []rawGame{}
	for i := len(archives.Archives) - 1; i >= max(0, len(archives.Archives)-3); i-- {
		url := archives.Archives[i]
		if !strings.HasPrefix(url, base) || !archiveMonth.MatchString(url[len(base):]) {
			continue
		}
		var month struct {
			Games []rawGame `json:"games"`
		}
		if err := get(url, &month); err != nil {
			return result, chessComError(err)
		}
		recent := &recentHeap{}
		capacity := limit - len(result)
		for _, g := range month.Games {
			if (g.Rules == "" || g.Rules == "chess") && g.PGN != "" {
				if recent.Len() < capacity {
					heap.Push(recent, g)
				} else if g.End > (*recent)[0].End {
					heap.Pop(recent)
					heap.Push(recent, g)
				}
			}
		}
		sort.SliceStable(*recent, func(i, j int) bool { return (*recent)[i].End > (*recent)[j].End })
		result = append(result, (*recent)...)
		if len(result) == limit {
			return result, nil
		}
	}
	return result, nil
}

// syncChessCom stores every standard Chess.com game of a player. Months before the
// newest stored game's month are skipped; that month is fetched again for new games.
// Months are fetched one at a time, as Chess.com asks, each with fetchGames' 12
// second limit; the whole history has no total limit beyond ctx, so the caller can cancel it.
func syncChessCom(ctx context.Context, client *http.Client, base, dir, username string) (added int, err error) {
	if !usernameRE.MatchString(username) {
		return 0, fmt.Errorf("valid username required")
	}
	stored, err := loadStore(dir, "chesscom", username)
	if err != nil {
		return 0, err
	}
	newest := ""
	for _, g := range stored {
		for _, m := range pgnTag.FindAllStringSubmatch(g.PGN, -1) {
			// UTCDate is YYYY.MM.DD; an unknown date such as ????.??.?? is ignored.
			if d := m[2]; m[1] == "UTCDate" && len(d) >= 7 && archiveMonth.MatchString("/"+d[:4]+"/"+d[5:7]) {
				newest = max(newest, "/"+d[:4]+"/"+d[5:7])
			}
		}
	}
	base = strings.TrimRight(base, "/") + "/" + strings.ToLower(username) + "/games"
	get := func(url string, target any) error {
		ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		return getJSON(ctx, client, url, target)
	}
	var archives struct {
		Archives []string `json:"archives"`
	}
	if err := get(base+"/archives", &archives); err != nil {
		return 0, chessComError(err)
	}
	games := []rawGame{}
	for _, url := range archives.Archives {
		if !strings.HasPrefix(url, base) || !archiveMonth.MatchString(url[len(base):]) || url[len(base):] < newest {
			continue
		}
		var month struct {
			Games []rawGame `json:"games"`
		}
		if err := get(url, &month); err != nil {
			return 0, chessComError(err)
		}
		for _, g := range month.Games {
			if g.Rules == "chess" && g.PGN != "" {
				games = append(games, g)
			}
		}
	}
	return addToStore(dir, "chesscom", username, games)
}

// fetchLichessGames returns a player's most recent standard games, newest first as Lichess sends them.
func fetchLichessGames(ctx context.Context, client *http.Client, base, username string, limit int) ([]rawGame, error) {
	if !usernameRE.MatchString(username) || limit < 1 || limit > 200 {
		return nil, fmt.Errorf("valid username and 1–200 games required")
	}
	url := fmt.Sprintf("%s/api/games/user/%s?max=%d&%s", strings.TrimRight(base, "/"), username, limit, lichessQuery)
	games, err := getLichessPGN(ctx, client, url, 12*time.Second)
	if err != nil {
		return nil, err
	}
	return games[:min(len(games), limit)], nil
}

// lichessQuery keeps Lichess imports to standard chess without clocks or evals,
// and asks for the opening tag: without it Lichess games carry only an ECO code.
const lichessQuery = "perfType=ultraBullet,bullet,blitz,rapid,classical,correspondence&clocks=false&evals=false&opening=true"

// syncLichess adds a player's Lichess games to their store: the whole history
// the first time, then only games from the newest stored game on. Games at
// that exact time come back again and addToStore drops them. When the download
// is cut off it stores the complete games and returns errSyncUnfinished.
func syncLichess(ctx context.Context, client *http.Client, base, dir, username string) (added int, err error) {
	if !usernameRE.MatchString(username) {
		return 0, fmt.Errorf("valid username required")
	}
	stored, err := loadStore(dir, "lichess", username)
	if err != nil {
		return 0, err
	}
	// The file keeps insertion order, so check every game for the newest.
	var newest time.Time
	for _, g := range stored {
		tags := map[string]string{}
		for _, m := range pgnTag.FindAllStringSubmatch(g.PGN, -1) {
			tags[m[1]] = m[2]
		}
		t, err := time.Parse("2006.01.02 15:04:05", tags["UTCDate"]+" "+tags["UTCTime"])
		if err == nil && t.After(newest) {
			newest = t
		}
	}
	// Oldest first, so the games missing from a cut-off download are all newer
	// than the stored ones and the next sync's since still covers them.
	url := fmt.Sprintf("%s/api/games/user/%s?%s&sort=dateAsc", strings.TrimRight(base, "/"), username, lichessQuery)
	if !newest.IsZero() {
		url += fmt.Sprintf("&since=%d", newest.UnixMilli())
	}
	// Lichess streams about 20 games a second to anonymous clients, so 10
	// minutes covers roughly 12,000 games. A longer history takes several syncs.
	games, cutOff := getLichessPGN(ctx, client, url, 10*time.Minute)
	if cutOff != nil && (len(games) == 0 || errors.Is(cutOff, context.Canceled)) {
		return 0, cutOff
	}
	added, err = addToStore(dir, "lichess", username, games)
	if err == nil && cutOff != nil {
		err = errSyncUnfinished
	}
	return added, err
}

// getLichessPGN fetches one Lichess PGN export within timeout and parses it.
// When the download is cut off it returns the complete games with the error.
func getLichessPGN(ctx context.Context, client *http.Client, url string, timeout time.Duration) ([]rawGame, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A long export outlasts client.Timeout, which also covers reading the body;
	// ctx bounds the request instead.
	export := &http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect}
	body, err := getBody(ctx, export, url, "application/x-chess-pgn", false)
	if err != nil {
		return nil, lichessError(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	text := string(data)
	if err == nil && len(text) == maxBody {
		err = errors.New("the response is too large")
	}
	if err != nil {
		err = fmt.Errorf("lichess request failed: %w", err)
		// A shortened game can still be valid PGN, so a game counts as complete
		// only when the next one has started.
		end := strings.LastIndex(text, "\n[Event \"")
		if end < 0 {
			return nil, err
		}
		games, parseErr := parsePGN(text[:end])
		if parseErr != nil {
			return nil, parseErr
		}
		return games, err
	}
	return parsePGN(text)
}

// readPGN parses a single PGN game. It drops comments before the first move,
// which make the chess library panic, and returns any other panic as an error.
func readPGN(text string) (opt func(*chess.Game), err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("pgn parser panic: %v", r)
		}
	}()
	for leadingComment.MatchString(text) {
		text = leadingComment.ReplaceAllString(text, "$1")
	}
	return chess.PGN(strings.NewReader(text))
}

// parsePGN splits text into games and leaves out those with no moves, such as
// abandoned games, so the result can be empty.
func parsePGN(text string) ([]rawGame, error) {
	text = strings.TrimPrefix(text, "\ufeff")
	// Split only at a new header section after movetext, or at a second Event tag when
	// a game has headers alone; comments and variations stay with their game.
	starts := pgnTagPair.FindAllStringIndex(text, -1)
	offsets := []int{0}
	previous := 0
	// PGN comments do not nest, so one flag tells whether a header-like line is inside { }.
	inComment := false
	hasEvent := false
	for _, s := range starts {
		for _, line := range strings.Split(text[previous:s[0]], "\n") {
			// A % line is an escape line only outside a comment; inside one it is comment text.
			if !inComment && strings.HasPrefix(line, "%") {
				continue
			}
			for _, c := range line {
				switch c {
				case '{':
					inComment = true
				case '}':
					inComment = false
				}
			}
		}
		if !inComment {
			isEvent := eventTag.MatchString(text[s[0]:s[1]])
			if hasMovetext(text[previous:s[0]]) || isEvent && hasEvent {
				offsets = append(offsets, s[0])
				hasEvent = false
			}
			hasEvent = hasEvent || isEvent
		}
		previous = s[0]
	}
	offsets = append(offsets, len(text))
	games := []rawGame{}
	position := 0
	for i := 0; i+1 < len(offsets); i++ {
		part := strings.TrimSpace(text[offsets[i]:offsets[i+1]])
		// A comment before the first header is a part of its own but not a game.
		if !noMoves.MatchString(part) || pgnTagPair.MatchString(part) {
			position++
		}
		if !noMoves.MatchString(part) {
			option, e := readPGN(part)
			if e != nil {
				return nil, fmt.Errorf("%s has invalid PGN: %w", gameLabel(position, part), e)
			}
			if len(chess.NewGame(option).Moves()) == 0 {
				return nil, fmt.Errorf("%s contains no valid moves", gameLabel(position, part))
			}
			games = append(games, rawGame{PGN: part})
		}
	}
	return games, nil
}

// gameLabel names a game in an error by its position in the file and its first
// useful Link, Site or Event tag, such as "game 12 (https://lichess.org/abcd1234)".
func gameLabel(position int, pgn string) string {
	tags := pgnTag.FindAllStringSubmatch(pgn, -1)
	for _, name := range []string{"Link", "Site", "Event"} {
		for _, m := range tags {
			// PGN writes ? for an unknown value and - for one that does not apply.
			if m[1] != name || strings.Trim(m[2], " ?-") == "" {
				continue
			}
			value := []rune(strings.TrimSpace(m[2]))
			if len(value) > 80 {
				value = append(value[:80], '…')
			}
			return fmt.Sprintf("game %d (%s)", position, string(value))
		}
	}
	return fmt.Sprintf("game %d", position)
}

// gameID names a game the same way whichever source its PGN came from: the
// Chess.com Link, the Lichess Site URL without its /white, /black, query or
// fragment, or else a hash of the players, date and moves without comments.
func gameID(pgn string) string {
	tags := map[string]string{}
	for _, m := range pgnTag.FindAllStringSubmatch(pgn, -1) {
		tags[m[1]] = m[2]
	}
	if link := tags["Link"]; strings.HasPrefix(link, "https://www.chess.com/game/") {
		return link
	}
	if site := tags["Site"]; strings.HasPrefix(site, "https://lichess.org/") {
		site, _, _ = strings.Cut(site, "#")
		site, _, _ = strings.Cut(site, "?")
		return strings.TrimSuffix(strings.TrimSuffix(site, "/white"), "/black")
	}
	date := tags["UTCDate"]
	if date == "" {
		date = tags["Date"]
	}
	moves := pgnComment.ReplaceAllString(pgnTag.ReplaceAllString(pgn, ""), "")
	// NUL never appears in a PGN, so it keeps the fields apart in the hash input.
	sum := sha256.Sum256([]byte(strings.Join([]string{tags["White"], tags["Black"], date, strings.Join(strings.Fields(moves), "")}, "\x00")))
	return hex.EncodeToString(sum[:])
}

var (
	pgnTag     = regexp.MustCompile(`(?m)^\s*\[([A-Za-z0-9_]+)\s*"([^"]*)"\s*\]`)
	pgnComment = regexp.MustCompile(`\{[^}]*\}`)
)

// Only real tag-pair lines such as [Event "x"] count as headers, so a wrapped
// comment line that starts with an annotation like [%clk 0:09:58] stays movetext.
var pgnTagPair = regexp.MustCompile(`(?m)^\s*\[[A-Za-z0-9_]+\s*"`)

var eventTag = regexp.MustCompile(`\[Event\s*"`)

// noMoves matches a game made only of tag pairs, comments, % lines, move numbers
// and a result. Anything else is left to the PGN parser, which reports bad text.
var noMoves = regexp.MustCompile(`^(?:\s|\[[A-Za-z0-9_]+\s*"[^\n]*"\s*\]|\{[^}]*\}|%[^\n]*|\d+\.+|1-0|0-1|1/2-1/2|\*)*$`)

// leadingComment matches a { } or ; comment with only header lines, % lines and
// move numbers before it, which it captures. Header and % lines are matched
// whole, so a brace or semicolon inside a tag value is not a comment.
var leadingComment = regexp.MustCompile(`^((?:\s|[\[%][^\n]*\n|\d+\.+)*)(?:\{[^}]*\}|;[^\n]*)`)

// hasMovetext reports whether s contains a non-blank line that is not a header.
func hasMovetext(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "%") {
			continue
		}
		line = strings.TrimSpace(line)
		if line != "" && !pgnTagPair.MatchString(line) {
			return true
		}
	}
	return false
}
func importData(name string, data []byte) ([]rawGame, *profile, error) {
	switch {
	case strings.HasSuffix(strings.ToLower(name), ".pgn"):
		g, e := parsePGN(string(data))
		if e == nil && len(g) == 0 {
			e = fmt.Errorf("file contains no PGN games with moves")
		}
		return g, nil, e
	case strings.HasSuffix(strings.ToLower(name), ".csv"):
		rows, e := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(data), "\ufeff"))).ReadAll()
		if e != nil || len(rows) < 2 {
			return nil, nil, fmt.Errorf("CSV needs a header and at least one row")
		}
		col := -1
		for i, h := range rows[0] {
			if strings.EqualFold(strings.TrimSpace(h), "pgn") {
				col = i
			}
		}
		if col < 0 {
			return nil, nil, fmt.Errorf("CSV needs a pgn column containing full PGN text")
		}
		games := []rawGame{}
		for _, r := range rows[1:] {
			games = append(games, rawGame{PGN: r[col]})
		}
		return games, nil, nil
	case strings.HasSuffix(strings.ToLower(name), ".json"):
		var p profile
		if json.Unmarshal(data, &p) == nil && p.Version != 0 {
			if e := validateProfile(&p); e != nil {
				return nil, nil, e
			}
			return nil, &p, nil
		}
		var games []rawGame
		if e := json.Unmarshal(data, &games); e == nil && len(games) > 0 {
			return games, nil, nil
		}
		var wrapped struct {
			Games []rawGame `json:"games"`
		}
		if json.Unmarshal(data, &wrapped) == nil && len(wrapped.Games) > 0 {
			return wrapped.Games, nil, nil
		}
		return nil, nil, fmt.Errorf("JSON must be an exported profile, a games array, or {games: [{pgn: ...}]}")
	}
	return nil, nil, fmt.Errorf("choose a PGN, CSV, or JSON file")
}

// validProfileSite reports whether a saved player can come from site.
func validProfileSite(site string) bool {
	return site == "" || site == "chesscom" || site == "lichess"
}

// validAccounts reports whether accounts names one or two players on a known site.
func validAccounts(accounts []account) bool {
	if len(accounts) == 0 || len(accounts) > 2 {
		return false
	}
	for _, ac := range accounts {
		if ac.Site == "" || !validProfileSite(ac.Site) || !usernameRE.MatchString(ac.Username) {
			return false
		}
	}
	return true
}
func validateProfile(p *profile) error {
	if p.Version != 1 || !usernameRE.MatchString(p.Username) || p.Games < 1 || p.Moves == nil || p.Openings == nil || p.Record == nil || p.Analysed < 0 || p.Loss < 0 || p.Rating < 0 {
		return fmt.Errorf("invalid or unsupported player profile")
	}
	if !validProfileSite(p.Site) {
		return fmt.Errorf("unknown site in player profile")
	}
	if p.Accounts != nil && !validAccounts(p.Accounts) {
		return fmt.Errorf("invalid linked accounts in player profile")
	}
	if len(p.Puzzles) > maxPuzzles {
		return fmt.Errorf("profile has more than %d drills", maxPuzzles)
	}
	if len(p.Moves) > maxPositions {
		return fmt.Errorf("profile has more than %d positions", maxPositions)
	}
	for fen, counts := range p.Moves {
		g, e := gameAt(fen + " 0 1")
		if e != nil {
			return fmt.Errorf("invalid profile position")
		}
		for u, n := range counts {
			if _, e = legalMove(g.Position(), u); e != nil || n < 1 {
				return fmt.Errorf("invalid learned move or frequency")
			}
		}
	}
	for _, q := range p.Puzzles {
		g, e := gameAt(q.FEN)
		if e != nil {
			return fmt.Errorf("invalid drill position")
		}
		if _, e = legalMove(g.Position(), q.Best); e != nil {
			return fmt.Errorf("invalid drill solution")
		}
		if q.WinDrop < 0 || q.WinDrop > 100 {
			return fmt.Errorf("invalid drill win drop")
		}
		if _, ok := p.Openings[q.Opening]; q.Opening != "" && !ok {
			return fmt.Errorf("unknown drill opening")
		}
		if q.Phase != "" && !slices.Contains(gamePhases, q.Phase) {
			return fmt.Errorf("unknown drill phase")
		}
		if q.Kind != "" && !slices.Contains(mistakeKinds, q.Kind) {
			return fmt.Errorf("unknown drill kind")
		}
		if q.Seen < 0 {
			return fmt.Errorf("invalid drill seen count")
		}
		if q.Repeats < 0 || q.Repeats > maxPositions {
			return fmt.Errorf("invalid drill repeat count")
		}
	}
	return nil
}

// openingName keeps the main opening a game was played in. Lichess writes
// "Polish Opening: King's Indian Variation", and games in one opening should
// count together towards the share of a player's games.
func openingName(tag string) string {
	if i := strings.IndexByte(tag, ':'); i >= 0 {
		return strings.TrimSpace(tag[:i])
	}
	return tag
}

// openingFromECOURL reads the opening name from a Chess.com ECOUrl slug,
// dropping the variation and move suffix (for example,
// ".../Sicilian-Defense-Taimanov-Variation-5.Nc3-a6" gives "Sicilian Defense").
func openingFromECOURL(raw string) string {
	slug := strings.TrimSpace(raw)
	slug = strings.TrimSuffix(slug, "/")
	if i := strings.LastIndex(slug, "/"); i >= 0 {
		slug = slug[i+1:]
	}
	var words []string
	for _, word := range strings.Split(slug, "-") {
		stop := false
		if i := strings.Index(word, "..."); i >= 0 {
			word, stop = word[:i], true
		}
		if i := strings.IndexFunc(word, func(r rune) bool { return r >= '0' && r <= '9' }); i >= 0 {
			word, stop = word[:i], true
		}
		if word == "" {
			break
		}
		words = append(words, word)
		switch word {
		case "Defense", "Opening", "Game", "Gambit", "System", "Attack":
			return strings.Join(words, " ")
		}
		if stop {
			break
		}
	}
	return strings.Join(words, " ")
}
func buildProfile(ctx context.Context, games []rawGame, username string, e analyser, progress func(done, total int, message string)) (*profile, error) {
	if !usernameRE.MatchString(username) {
		return nil, fmt.Errorf("enter a valid target username")
	}
	p := &profile{Version: 1, Username: username, Moves: map[string]map[string]int{}, Openings: map[string]int{}, Record: map[string]int{}, Puzzles: []puzzle{}}
	parsed := make([]*chess.Game, len(games))
	total := 0
	for i, raw := range games {
		if raw.Rules != "" && raw.Rules != "chess" {
			continue
		}
		option, err := readPGN(raw.PGN)
		if err != nil {
			continue
		}
		g := chess.NewGame(option)
		parsed[i] = g
		player := cmp.Or(raw.Player, username)
		target := chess.NoColor
		for _, tag := range g.TagPairs() {
			if strings.EqualFold(tag.Value, player) {
				if tag.Key == "White" {
					target = chess.White
				}
				if tag.Key == "Black" {
					target = chess.Black
				}
			}
		}
		n := 0
		for _, pos := range g.Positions()[:len(g.Moves())] {
			if pos.Turn() == target {
				n++
			}
		}
		total += n
	}
	done := 0
	message := func(game int) string {
		return fmt.Sprintf("Analysing game %d of %d, %d positions", game, len(games), done)
	}
	if progress != nil {
		progress(0, total, message(1))
	}
	drills := map[string]int{} // position key to index in p.Puzzles
	cache := map[string]evaluation{}
	analyse := func(pos *chess.Position) (evaluation, error) {
		if err := ctx.Err(); err != nil {
			return evaluation{}, err
		}
		fen := pos.String()
		if value, ok := cache[fen]; ok {
			return value, nil
		}
		value, err := e.Analyse(fen, 10)
		if err == nil && len(cache) < maxCachedEvals {
			cache[fen] = value
		}
		return value, err
	}
	ratings, rated := 0, 0
	for i, raw := range games {
		game := parsed[i]
		if game == nil { // not standard chess or unreadable
			p.Skipped++
			continue
		}
		tags := map[string]string{}
		for _, t := range game.TagPairs() {
			tags[t.Key] = t.Value
		}
		if tags["Variant"] != "" && tags["Variant"] != "Standard" {
			p.Skipped++
			continue
		}
		player := cmp.Or(raw.Player, username)
		color := chess.NoColor
		if strings.EqualFold(tags["White"], player) {
			color = chess.White
		} else if strings.EqualFold(tags["Black"], player) {
			color = chess.Black
		}
		if color == chess.NoColor || len(game.Moves()) == 0 {
			p.Skipped++
			continue
		}
		p.Games++
		// 16 bits hold any real rating and keep a bad tag from overflowing the sum.
		if n, err := strconv.ParseUint(tags[color.Name()+"Elo"], 10, 16); err == nil && n > 0 {
			ratings += int(n)
			rated++
		}
		opening := cmp.Or(openingName(tags["Opening"]), openingFromECOURL(tags["ECOUrl"]), tags["ECO"], "Unclassified")
		p.Openings[opening]++
		outcome := "unknown"
		switch tags["Result"] {
		case "1/2-1/2":
			outcome = "draw"
		case "1-0", "0-1":
			outcome = "loss"
			if (tags["Result"] == "1-0") == (color == chess.White) {
				outcome = "win"
			}
		}
		p.Record[strings.ToLower(color.Name())+"_"+outcome]++
		positions := game.Positions()
		for j, move := range game.Moves() {
			before, after := positions[j], positions[j+1]
			if before.Turn() != color {
				continue
			}
			k := key(before)
			if p.Moves[k] == nil {
				p.Moves[k] = map[string]int{}
			}
			p.Moves[k][move.String()]++
			if e == nil {
				continue
			}
			a, err := analyse(before)
			if err != nil {
				return nil, err
			}
			var b evaluation
			if len(after.ValidMoves()) == 0 {
				if after.Status() == chess.Checkmate {
					b.CP = -10000
				}
			} else {
				b, err = analyse(after)
				if err != nil {
					return nil, err
				}
			}
			loss := max(0, a.CP+b.CP) // Each UCI score is relative to the side to move; turns changed.
			drop := max(0, int(math.Round(winPct(a.CP)-winPct(-b.CP))))
			if was, now := mateDistance(a.CP), -mateDistance(b.CP); was > 0 && now-was >= 3 {
				// A forced mate got much longer; both mates score 100 %.
				loss = max(loss, drillLoss)
				drop = max(drop, drillDrop)
			}
			p.Analysed++
			p.Loss += loss
			if drop >= drillDrop && b.Move != "" {
				q := puzzle{FEN: after.String(), Best: b.Move, Loss: loss, WinDrop: drop, Played: move.String(), Phase: gamePhase(j, after), Kind: mistakeKind(before, after, move, a, b), Opening: opening}
				if at, ok := drills[key(after)]; !ok {
					drills[key(after)] = len(p.Puzzles)
					p.Puzzles = append(p.Puzzles, q)
				} else {
					p.Puzzles[at].Repeats++
					if drop > p.Puzzles[at].WinDrop {
						q.Repeats = p.Puzzles[at].Repeats
						p.Puzzles[at] = q
					}
				}
			}
			done++
			if progress != nil {
				progress(done, total, message(i+1))
			}
		}
	}
	slices.SortStableFunc(p.Puzzles, func(x, y puzzle) int { return cmp.Compare(y.WinDrop, x.WinDrop) })
	p.Puzzles = p.Puzzles[:min(len(p.Puzzles), keepPuzzles)]
	if p.Games == 0 {
		return nil, fmt.Errorf("no readable standard games found for %s. Match the PGN White or Black name", username)
	}
	if rated > 0 {
		p.Rating = ratings / rated
	}
	if progress != nil {
		progress(total, total, message(len(games)))
	}
	return p, nil
}

// gamePhase names the part of the game a move at this ply came from.
// pos is the position after the move.
func gamePhase(ply int, pos *chess.Position) string {
	if ply < 24 {
		return "opening"
	}
	pieces := 0
	for _, pc := range pos.Board().SquareMap() {
		switch pc.Type() {
		case chess.Queen, chess.Rook, chess.Bishop, chess.Knight:
			pieces++
		}
	}
	if pieces <= 6 {
		return "endgame"
	}
	return "middlegame"
}

// chooseMove plays a move the player has made in this position, or one at about
// their rating when they have none.
func chooseMove(pos *chess.Position, p *profile, e limitedMover) (*chess.Move, string, error) {
	counts := p.Moves[key(pos)]
	total := 0
	for _, m := range pos.ValidMoves() {
		total += counts[m.String()]
	}
	if total > 0 {
		n := rand.IntN(total)
		for _, m := range pos.ValidMoves() {
			n -= counts[m.String()]
			if n < 0 {
				return m, "learned", nil
			}
		}
	}
	move, err := e.LimitedMove(pos.String(), 80, p.Rating)
	if err != nil {
		return nil, "", err
	}
	m, err := legalMove(pos, move)
	return m, "Stockfish fallback", err
}

// patternCount counts the saved mistakes, repeats included, that match the
// given phase and kind. An empty argument matches any value, so patternCount(p, "", "")
// counts every saved mistake.
func patternCount(p *profile, phase, kind string) int {
	n := 0
	for _, q := range p.Puzzles {
		if (phase == "" || q.Phase == phase) && (kind == "" || q.Kind == kind) {
			n += 1 + q.Repeats
		}
	}
	return n
}

// byCount returns the names in counts, highest count first and ties in
// alphabetical order.
func byCount(counts map[string]int) []string {
	names := make([]string, 0, len(counts))
	for s := range counts {
		names = append(names, s)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] == counts[names[j]] {
			return names[i] < names[j]
		}
		return counts[names[i]] > counts[names[j]]
	})
	return names
}

// leaks sums up the player's recurring mistakes as one headline and up to
// three bullets. Both are empty when no pattern reaches habitMin.
func leaks(p *profile) (headline string, bullets []string) {
	bullets = []string{} // JSON clients get [], not null
	phaseCounts := func(kind string) map[string]int {
		counts := map[string]int{}
		for _, phase := range gamePhases {
			counts[phase] = patternCount(p, phase, kind)
		}
		return counts
	}
	phases := phaseCounts("")
	if phase := byCount(phases)[0]; phases[phase] >= habitMin {
		bullets = append(bullets, fmt.Sprintf("You lose the most points in the %s (%d/%d mistakes)", phase, phases[phase], patternCount(p, "", "")))
	}
	kinds := map[string]int{}
	for _, kind := range mistakeKinds {
		kinds[kind] = patternCount(p, "", kind)
	}
	top := byCount(kinds)
	for _, kind := range top[:2] {
		if kinds[kind] >= habitMin {
			bullets = append(bullets, fmt.Sprintf("%d mistakes were %s", kinds[kind], kindNames[kind]))
		}
	}
	kind := top[0]
	if kinds[kind] < habitMin {
		return "", bullets
	}
	headline = strings.ToUpper(kindNames[kind][:1]) + kindNames[kind][1:]
	phases = phaseCounts(kind)
	if phase := byCount(phases)[0]; phases[phase] > 0 {
		headline += " in the " + phase
	}
	openings := map[string]int{}
	for _, q := range p.Puzzles {
		if q.Kind == kind && q.Opening != "" && q.Opening != "Unclassified" {
			openings[q.Opening] += 1 + q.Repeats
		}
	}
	// Name an opening only when it has at least 40% of this kind of mistake.
	if names := byCount(openings); len(names) > 0 && 10*openings[names[0]] >= 4*kinds[kind] {
		headline += " with the " + names[0]
	}
	return headline, bullets
}
func report(p *profile) string {
	names := byCount(p.Openings)
	s := fmt.Sprintf("%s has %d studied games and %d practice positions\n", p.Username, p.Games, len(p.Puzzles))
	if len(names) > 0 {
		s += fmt.Sprintf("Prepare %s seen in %d games\n", names[0], p.Openings[names[0]])
	}
	return s + "Practice the saved replies before sparring"
}

var apiClient = &http.Client{Timeout: 40 * time.Second}
