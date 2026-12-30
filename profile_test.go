package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/notnil/chess"
)

const demo = `[Event "Synthetic"]
[White "Target"]
[Black "Other"]
[Result "1-0"]
[Opening "King's Pawn Game"]

1. e4 e5 2. Qh5 Nc6 3. Bc4 Nf6 4. Qxf7# 1-0`

func fixture(t *testing.T) *profile {
	t.Helper()
	p, e := buildProfile(context.Background(), []rawGame{{PGN: demo}}, "Target", nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	return p
}

type fakeEngine struct {
	calls  int
	rating int // the last rating passed to LimitedMove
	values []evaluation
	err    error
}

func (e *fakeEngine) Analyse(string, int) (evaluation, error) {
	e.calls++
	if e.err != nil {
		return evaluation{}, e.err
	}
	if len(e.values) == 0 {
		return evaluation{CP: 0, Move: "e2e4"}, nil
	}
	v := e.values[0]
	e.values = e.values[1:]
	return v, nil
}
func (e *fakeEngine) LimitedMove(fen string, ms, rating int) (string, error) {
	e.rating = rating
	v, err := e.Analyse(fen, ms)
	return v.Move, err
}
func TestTargetModel(t *testing.T) {
	p := fixture(t)
	start := chess.StartingPosition()
	if p.Games != 1 || p.Record["white_win"] != 1 || p.Moves[key(start)]["e2e4"] != 1 {
		t.Fatalf("wrong profile: %+v", p)
	}
	m, _ := legalMove(start, "e4")
	if len(p.Moves[key(start.Update(m))]) != 0 {
		t.Fatal("learned other player's moves")
	}
	if err := validateProfile(p); err != nil {
		t.Fatal(err)
	}
}
func TestColorsAndResults(t *testing.T) {
	for _, tc := range []struct{ name, user, result, want string }{{"white win", "target", "1-0", "white_win"}, {"white loss", "Target", "0-1", "white_loss"}, {"white draw", "Target", "1/2-1/2", "white_draw"}, {"black win", "OTHER", "0-1", "black_win"}, {"black loss", "Other", "1-0", "black_loss"}, {"black draw", "Other", "1/2-1/2", "black_draw"}, {"unknown", "Other", "*", "black_unknown"}} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.ReplaceAll(demo, "1-0", tc.result)
			p, e := buildProfile(context.Background(), []rawGame{{PGN: raw}}, tc.user, nil, nil)
			if e != nil || p.Record[tc.want] != 1 {
				t.Fatalf("%+v %v", p, e)
			}
		})
	}
}
func TestBuildProfileRating(t *testing.T) {
	// game is a synthetic game with raw rating tags; an empty value leaves the tag out.
	game := func(white, black, whiteElo, blackElo string) rawGame {
		tags := fmt.Sprintf("[White %q]\n[Black %q]\n[Result \"1-0\"]\n", white, black)
		if whiteElo != "" {
			tags += fmt.Sprintf("[WhiteElo %q]\n", whiteElo)
		}
		if blackElo != "" {
			tags += fmt.Sprintf("[BlackElo %q]\n", blackElo)
		}
		return rawGame{PGN: tags + "\n1. e4 e5 1-0"}
	}
	second := game("Other", "Second", "2500", "1800")
	second.Player = "Second"
	unreadable := rawGame{PGN: "[White \"Target\"]\n[WhiteElo \"2800\"]\n\n1. e9"}
	for _, tc := range []struct {
		name  string
		games []rawGame
		want  int
	}{
		{"white", []rawGame{game("Target", "Other", "1400", "2500")}, 1400},
		{"black", []rawGame{game("Other", "Target", "2500", "1300")}, 1300},
		{"average of both colours", []rawGame{game("Target", "Other", "1400", "2500"), game("Other", "Target", "2500", "1300")}, 1350},
		{"second account", []rawGame{game("Target", "Other", "1400", "2500"), second}, 1600},
		{"only the opponent has one", []rawGame{game("Target", "Other", "", "2500")}, 0},
		{"no ratings", []rawGame{game("Target", "Other", "", "")}, 0},
		{"invalid ones are ignored", []rawGame{
			game("Target", "Other", "1400", "2500"),
			game("Target", "Other", "", "2500"),
			game("Target", "Other", "?", "2500"),
			game("Target", "Other", "-", "2500"),
			game("Target", "Other", "0", "2500"),
			game("Target", "Other", "-1200", "2500"),
			game("Target", "Other", "1500.5", "2500"),
			game("Target", "Other", "9223372036854775807", "2500"),
		}, 1400},
		{"skipped games do not count", []rawGame{game("Target", "Other", "1400", "2500"), game("Other", "Stranger", "2500", "2600"), unreadable}, 1400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := buildProfile(context.Background(), tc.games, "Target", nil, nil)
			if err != nil || p.Rating != tc.want {
				t.Fatalf("profile = %+v, err %v, want rating %d", p, err, tc.want)
			}
		})
	}
}
func TestProfileRatingJSON(t *testing.T) {
	p := fixture(t)
	data, err := json.Marshal(p)
	if err != nil || strings.Contains(string(data), `"rating"`) {
		t.Fatalf("profile without a rating saved as %s, err %v", data, err)
	}
	// This is the shape of a profile saved before ratings existed.
	if _, old, err := importData("player.json", data); err != nil || old.Rating != 0 {
		t.Fatal(old, err)
	}
	for rating, ok := range map[int]bool{1400: true, -1: false} {
		p.Rating = rating
		if data, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
		_, got, err := importData("player.json", data)
		if (err == nil) != ok || ok && got.Rating != rating {
			t.Fatalf("rating %d loaded as %+v, err %v", rating, got, err)
		}
	}
}
func TestOpeningFromECOURL(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://www.chess.com/openings/Sicilian-Defense-Taimanov-Variation-5.Nc3-a6-6.f4", "Sicilian Defense"},
		{"https://www.chess.com/openings/London-System...5.Nbd2-cxd4", "London System"},
		{"https://www.chess.com/openings/Caro-Kann-Defense-Two-Knights-Attack-3...dxe4", "Caro Kann Defense"},
		{"https://www.chess.com/openings/Queens-Pawn-5.Nf3", "Queens Pawn"},
		{"https://www.chess.com/openings/Reti...2.c4", "Reti"},
		{"", ""},
	} {
		if got := openingFromECOURL(tc.url); got != tc.want {
			t.Errorf("openingFromECOURL(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
func TestBuildProfileOpeningPreference(t *testing.T) {
	const ecoURL = `[ECOUrl "https://www.chess.com/openings/Sicilian-Defense-Taimanov-Variation-5.Nc3-a6"]` + "\n"
	for _, tc := range []struct{ name, tags, want string }{
		{"opening first", "[Opening \"Named Opening\"]\n" + ecoURL + "[ECO \"B20\"]\n", "Named Opening"},
		{"lichess variation", "[Opening \"Polish Opening: King's Indian Variation\"]\n", "Polish Opening"},
		{"lichess name without a variation", "[Opening \"Ruy Lopez\"]\n", "Ruy Lopez"},
		{"eco url second", ecoURL + "[ECO \"B20\"]\n", "Sicilian Defense"},
		{"eco third", "[ECO \"B20\"]\n", "B20"},
		{"unclassified last", "", "Unclassified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "[White \"Target\"]\n[Black \"Other\"]\n[Result \"1-0\"]\n" + tc.tags + "\n1. e4 c5 1-0"
			p, e := buildProfile(context.Background(), []rawGame{{PGN: raw}}, "Target", nil, nil)
			if e != nil || p.Openings[tc.want] != 1 {
				t.Fatalf("openings %v, err %v, want %q", p.Openings, e, tc.want)
			}
		})
	}
}
func TestLegalMoves(t *testing.T) {
	for _, tc := range []struct {
		input string
		valid bool
	}{{"e4", true}, {"e2e4", true}, {"Nf3", true}, {"e5", false}, {"e2e5", false}, {"x", false}, {"e2e4q", false}} {
		t.Run(tc.input, func(t *testing.T) {
			_, e := legalMove(chess.StartingPosition(), tc.input)
			if (e == nil) != tc.valid {
				t.Fatal(e)
			}
		})
	}
}
func TestSpecialMoves(t *testing.T) {
	for _, tc := range []struct{ fen, move string }{{"r3k2r/8/8/8/8/8/8/R3K2R w KQkq - 0 1", "O-O"}, {"4k3/P7/8/8/8/8/8/4K3 w - - 0 1", "a7a8q"}, {"4k3/8/8/3pP3/8/8/8/4K3 w - d6 0 1", "e5d6"}} {
		t.Run(tc.move, func(t *testing.T) {
			g, e := gameAt(tc.fen)
			if e != nil {
				t.Fatal(e)
			}
			m, e := legalMove(g.Position(), tc.move)
			if e != nil {
				t.Fatal(e)
			}
			if e = g.Move(m); e != nil {
				t.Fatal(e)
			}
		})
	}
}
func TestLearnedMoveAndFallback(t *testing.T) {
	p := fixture(t)
	p.Rating = 1400
	e := &fakeEngine{}
	m, source, err := chooseMove(chess.StartingPosition(), p, e)
	if err != nil || m.String() != "e2e4" || source != "learned" || e.calls != 0 {
		t.Fatal(m, source, err)
	}
	p.Moves = map[string]map[string]int{}
	m, source, err = chooseMove(chess.StartingPosition(), p, e)
	if err != nil || source != "Stockfish fallback" || m.String() != "e2e4" || e.calls != 1 || e.rating != 1400 {
		t.Fatal(m, source, err, e.rating)
	}
}
func TestScorePerspective(t *testing.T) {
	for _, target := range []string{"Target", "Other"} {
		t.Run(target, func(t *testing.T) {
			raw := strings.Split(demo, "1. e4")[0] + "1. e4 e5 1-0"
			e := &fakeEngine{values: []evaluation{{CP: 20, Move: "e2e4"}, {CP: 200, Move: "g1f3"}}}
			p, err := buildProfile(context.Background(), []rawGame{{PGN: raw}}, target, e, nil)
			if err != nil || len(p.Puzzles) != 1 || p.Puzzles[0].Loss != 220 {
				t.Fatalf("%+v %v", p, err)
			}
			turn := strings.Fields(p.Puzzles[0].FEN)[1]
			if (target == "Target" && turn != "b") || (target == "Other" && turn != "w") {
				t.Fatal("wrong drill side")
			}
		})
	}
}
func TestNoFalseBlunderOnImprovement(t *testing.T) {
	raw := strings.Split(demo, "1. e4")[0] + "1. e4 e5 1-0"
	e := &fakeEngine{values: []evaluation{{CP: 20}, {CP: -50}}}
	p, err := buildProfile(context.Background(), []rawGame{{PGN: raw}}, "Target", e, nil)
	if err != nil || p.Loss != 0 || len(p.Puzzles) != 0 {
		t.Fatal(p, err)
	}
}
func TestBuildProfileStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &fakeEngine{}
	p, err := buildProfile(ctx, []rawGame{{PGN: demo}}, "Target", e, nil)
	if err != context.Canceled || p != nil || e.calls != 0 {
		t.Fatal(p, err, e.calls)
	}
}
func TestDelayedMateDrill(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int
		loss, drills  int
	}{{"mate in 2 to mate in 9", mateScore(2), mateScore(-9), drillLoss, 1}, {"mate in 2 to mate in 1", mateScore(2), mateScore(-1), 0, 0}, {"mate in 2 to mate in 3", mateScore(2), mateScore(-2), 0, 0}, {"mate in 2 to mate in 4", mateScore(2), mateScore(-4), 2, 0}, {"mate in 2 to no mate", mateScore(2), 50, 10048, 1}, {"no mate", 20, 30, 50, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Split(demo, "1. e4")[0] + "1. e4 e5 1-0"
			e := &fakeEngine{values: []evaluation{{CP: tc.before, Move: "e2e4"}, {CP: tc.after, Move: "g1f3"}}}
			p, err := buildProfile(context.Background(), []rawGame{{PGN: raw}}, "Target", e, nil)
			if err != nil || p.Loss != tc.loss || len(p.Puzzles) != tc.drills {
				t.Fatalf("%+v %v", p, err)
			}
		})
	}
}
func TestDrillWinDrop(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int // both from the target's side
		saved         bool
		drop          int
	}{
		{"still winning", 800, 500, false, 0},
		{"equal to losing", 0, -200, true, 18},
		{"much longer mate", mateScore(2), mateScore(9), true, drillDrop},
		{"allowed mate", 0, mateScore(-2), true, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Split(demo, "1. e4")[0] + "1. e4 e5 1-0"
			e := &fakeEngine{values: []evaluation{{CP: tc.before, Move: "e2e4"}, {CP: -tc.after, Move: "e7e5"}}}
			p, err := buildProfile(context.Background(), []rawGame{{PGN: raw}}, "Target", e, nil)
			if err != nil || (len(p.Puzzles) == 1) != tc.saved {
				t.Fatalf("%+v %v", p, err)
			}
			if tc.saved && p.Puzzles[0].WinDrop != tc.drop {
				t.Fatalf("win drop = %d, want %d", p.Puzzles[0].WinDrop, tc.drop)
			}
		})
	}
}
func TestKeepsLargestDrills(t *testing.T) {
	// Three games with different first moves, so no position repeats and the
	// cache never skips an engine call. The target plays Black.
	var games []rawGame
	for i, first := range []string{"a3", "b3", "c3"} {
		g := chess.NewGame()
		if err := g.MoveStr(first); err != nil {
			t.Fatal(err)
		}
		for j := 0; len(g.Moves()) < 48 && g.Outcome() == chess.NoOutcome; j++ {
			moves := g.ValidMoves()
			if err := g.Move(moves[(i+j*7)%len(moves)]); err != nil {
				t.Fatal(err)
			}
		}
		games = append(games, rawGame{PGN: "[White \"Other\"]\n[Black \"Target\"]\n\n" + g.String()})
	}
	// Losses are shuffled and half the moves start from +200, so game order,
	// loss order and win drop order all differ.
	var values []evaluation
	var drops []int
	for i := range 72 {
		before := i % 2 * 200
		after := before - 120 - (i*37)%72*10
		drops = append(drops, int(math.Round(winPct(before)-winPct(after))))
		values = append(values, evaluation{CP: before, Move: "e2e4"}, evaluation{CP: -after, Move: "e2e4"})
	}
	e := &fakeEngine{values: values}
	p, err := buildProfile(context.Background(), games, "Target", e, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.Analysed <= keepPuzzles || len(e.values) != 2*(72-p.Analysed) {
		t.Fatalf("analysed %d moves with %d values left", p.Analysed, len(e.values))
	}
	slices.SortFunc(drops[:p.Analysed], func(x, y int) int { return y - x })
	if len(p.Puzzles) != keepPuzzles {
		t.Fatalf("kept %d drills, want %d", len(p.Puzzles), keepPuzzles)
	}
	for i, q := range p.Puzzles {
		if q.WinDrop != drops[i] {
			t.Fatalf("drill %d has win drop %d, want %d", i, q.WinDrop, drops[i])
		}
		if q.Phase != "opening" && q.Phase != "middlegame" && q.Phase != "endgame" {
			t.Fatalf("drill %d has phase %q", i, q.Phase)
		}
	}
}
func TestSkipsDuplicateDrills(t *testing.T) {
	// 1. e4 is the mistake in all three games. The second game reaches it two
	// moves later, so its FEN has other move counters and its own evaluation.
	head := strings.Split(demo, "1. e4")[0]
	short, long := rawGame{PGN: head + "1. e4 1-0"}, rawGame{PGN: head + "1. Nf3 Nf6 2. Ng1 Ng8 3. e4 1-0"}
	e := &fakeEngine{values: []evaluation{{}, {CP: 200, Move: "e7e5"}, {}, {}, {}, {}, {CP: 300, Move: "c7c5"}}}
	p, err := buildProfile(context.Background(), []rawGame{short, long, short}, "Target", e, nil)
	if err != nil || p.Analysed != 5 || len(e.values) != 0 {
		t.Fatalf("%+v %v, %d values left", p, err, len(e.values))
	}
	if len(p.Puzzles) != 1 || p.Puzzles[0].Loss != 300 || p.Puzzles[0].Best != "c7c5" {
		t.Fatalf("want one drill with the largest drop, got %+v", p.Puzzles)
	}
	// The drill is saved once but still counts as three mistakes.
	if _, bullets := leaks(p); !slices.Equal(bullets, []string{"You lose the most points in the opening (3/3 mistakes)", "3 mistakes were blunders"}) {
		t.Errorf("leaks = %q", bullets)
	}
	g, err := gameAt(p.Puzzles[0].FEN)
	if err != nil {
		t.Fatal(err)
	}
	if text, err := positionAdvice(p, g.Position(), e); err != nil || !strings.Contains(text, "Habit seen 3 times") {
		t.Errorf("advice = %q %v", text, err)
	}
}
func TestNextDrill(t *testing.T) {
	open, solved := puzzle{}, puzzle{Solved: true}
	for _, tc := range []struct {
		name    string
		puzzles []puzzle
		i, want int
	}{
		{"next unsolved", []puzzle{open, open, open}, 0, 1},
		{"skips solved", []puzzle{open, solved, solved, open}, 0, 3},
		{"wraps around", []puzzle{open, open, solved}, 1, 0},
		{"only current unsolved", []puzzle{open, solved}, 0, 0},
		{"all solved picks least seen", []puzzle{{Seen: 3, Solved: true}, {Seen: 1, Solved: true}, {Seen: 2, Solved: true}}, 2, 1},
		{"all solved skips current", []puzzle{{Seen: 3, Solved: true}, {Seen: 1, Solved: true}, {Seen: 2, Solved: true}}, 1, 2},
		{"all solved tie goes forward", []puzzle{{Seen: 1, Solved: true}, {Seen: 1, Solved: true}}, 0, 1},
		{"single unsolved", []puzzle{open}, 0, 0},
		{"single solved", []puzzle{solved}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextDrill(tc.puzzles, tc.i); got != tc.want {
				t.Fatalf("nextDrill(%d) = %d, want %d", tc.i, got, tc.want)
			}
		})
	}
}
func TestGamePhase(t *testing.T) {
	for _, tc := range []struct {
		name, fen string
		ply       int
		want      string
	}{
		{"start position", "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1", 0, "opening"},
		{"middlegame past ply 24", "r1bq1rk1/pp2bppp/2n1pn2/3p4/3P4/2NBPN2/PP3PPP/R2Q1RK1 w - - 0 13", 24, "middlegame"},
		{"king and pawn ending", "8/5k2/4p3/8/3P4/8/5K2/8 w - - 0 40", 78, "endgame"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := gameAt(tc.fen)
			if err != nil {
				t.Fatal(err)
			}
			if got := gamePhase(tc.ply, g.Position()); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
func TestLoadsProfileWithoutTags(t *testing.T) {
	old := `{"version":1,"username":"Target","games":1,"moves":{},"openings":{},"record":{},"puzzles":[{"fen":"rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq - 0 1","best_move":"e7e5","loss_cp":300,"played":"e2e4"}]}`
	_, p, err := importData("old.json", []byte(old))
	if err != nil {
		t.Fatal(err)
	}
	if q := p.Puzzles[0]; q.Phase != "" || q.Kind != "" || q.Seen != 0 || q.Solved {
		t.Fatalf("got %+v, want no tags or progress", q)
	}
}
func TestValidTagsRoundTrip(t *testing.T) {
	a := newApp(t.TempDir())
	a.current = fixture(t)
	a.current.Puzzles = nil
	for i, kind := range mistakeKinds {
		a.current.Puzzles = append(a.current.Puzzles, puzzle{FEN: chess.StartingPosition().String(), Best: "e2e4", Phase: gamePhases[i%len(gamePhases)], Kind: kind})
	}
	status, data := request(t, a, "GET", "/api/export", nil)
	if status != 200 {
		t.Fatal(status, string(data))
	}
	_, p, err := importData("profile.json", data)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Puzzles, a.current.Puzzles) {
		t.Fatalf("drills changed: got %+v, want %+v", p.Puzzles, a.current.Puzzles)
	}
}
func TestBadTrainingInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  rawGame
		user string
	}{{"bad username", rawGame{PGN: demo}, "../bad"}, {"wrong player", rawGame{PGN: demo}, "Nobody"}, {"variant", rawGame{PGN: demo, Rules: "chess960"}, "Target"}, {"invalid PGN", rawGame{PGN: strings.Replace(demo, "e4", "e9", 1)}, "Target"}} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := buildProfile(context.Background(), []rawGame{tc.raw}, tc.user, nil, nil); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
func TestBuildProfileSkipsUnreadableGames(t *testing.T) {
	bad := rawGame{PGN: strings.Replace(demo, "e4", "e9", 1)}
	var first, last string
	p, err := buildProfile(context.Background(), []rawGame{bad, {PGN: demo}, bad, {PGN: demo}}, "Target", &fakeEngine{}, func(done, total int, message string) {
		if done == 1 {
			first = message
		}
		last = fmt.Sprintf("%d/%d %s", done, total, message)
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Games != 2 || p.Skipped != 2 || p.Analysed != 8 {
		t.Fatalf("got %d games, %d skipped, %d analysed; want 2, 2, 8", p.Games, p.Skipped, p.Analysed)
	}
	// A skipped game keeps its number but adds no positions.
	if want := "Analysing game 2 of 4, 1 positions"; first != want {
		t.Fatalf("first position reported %q, want %q", first, want)
	}
	if want := "8/8 Analysing game 4 of 4, 8 positions"; last != want {
		t.Fatalf("finished with %q, want %q", last, want)
	}
	if _, err := buildProfile(context.Background(), []rawGame{bad, bad}, "Target", &fakeEngine{}, nil); err == nil {
		t.Fatal("expected an error when no game is readable")
	}
}
func TestPGNMultiple(t *testing.T) {
	g, err := parsePGN(demo + "\n\n" + demo)
	if err != nil || len(g) != 2 {
		t.Fatal(len(g), err)
	}
}
func TestPGNHeadersContainingOneDot(t *testing.T) {
	dated := `[Event "Round 1. Open"]
[Date "2024.01.15"]
[White "Target"]
[Black "Other"]
[Result "1-0"]

1. e4 e5 2. Qh5 Nc6 3. Bc4 Nf6 4. Qxf7# 1-0`
	for _, tc := range []struct {
		text string
		want int
	}{{dated, 1}, {dated + "\n\n" + dated, 2}} {
		g, err := parsePGN(tc.text)
		if err != nil || len(g) != tc.want {
			t.Fatalf("got %d games, want %d: %v", len(g), tc.want, err)
		}
	}
}

func TestPGNWrappedCommentStartingWithAnnotation(t *testing.T) {
	game := `[Event "Casual"]
[White "Target"]
[Black "Other"]
[Result "*"]

1. e4 { this is a long comment that wraps
[%clk 0:09:58] } e5 2. Nf3 *`
	for _, tc := range []struct {
		text string
		want int
	}{
		{game, 1},
		{game + "\n\n" + game, 2},
		// PGN does not require a space between the tag name and its value.
		{"[Event\"A\"]\n[Result \"*\"]\n1. e4 e5 *\n[Event\"B\"]\n1. d4 d5 *", 2},
	} {
		g, err := parsePGN(tc.text)
		if err != nil || len(g) != tc.want {
			t.Fatalf("got %d games, want %d: %v", len(g), tc.want, err)
		}
	}
}

func TestPGNWrappedCommentStartingWithTagPair(t *testing.T) {
	game := "[Event \"A\"]\n\n1. e4 { quoted header:\n[Site \"x\"]\nend } e5 *"
	for _, tc := range []struct {
		text string
		want int
	}{
		{game, 1},
		{game + "\n\n" + game, 2},
	} {
		g, err := parsePGN(tc.text)
		if err != nil || len(g) != tc.want {
			t.Fatalf("got %d games, want %d: %v", len(g), tc.want, err)
		}
	}
}

func TestPGNSkipsGamesWithNoMoves(t *testing.T) {
	headers := "[Event \"Unplayed\"]\n[White \"Stranger\"]\n[ECO \"A00\"]"
	for _, tc := range []struct{ name, unplayed string }{
		{"result only", headers + "\n\n1-0"},
		{"unfinished", headers + "\n\n*"},
		{"move number", headers + "\n\n1. *"},
		{"comment", headers + "\n\n{ Game abandoned } 0-1"},
		{"escape line", headers + "\n\n1/2-1/2\n\n% separator"},
		{"headers only", headers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, text := range []string{
				tc.unplayed + "\n\n" + demo + "\n\n" + demo,
				demo + "\n\n" + tc.unplayed + "\n\n" + demo,
				demo + "\n\n" + demo + "\n\n" + tc.unplayed,
			} {
				g, err := parsePGN(strings.ReplaceAll(text, "\n", "\r\n"))
				if err != nil || len(g) != 2 {
					t.Fatalf("got %d games, want 2: %v", len(g), err)
				}
				for _, game := range g {
					if strings.Contains(game.PGN, "Stranger") {
						t.Fatalf("headers of the unplayed game joined another game: %q", game.PGN)
					}
				}
			}
			if _, _, err := importData("games.pgn", []byte(tc.unplayed)); err == nil || err.Error() != "file contains no PGN games with moves" {
				t.Fatalf("file with no played game: err = %v", err)
			}
		})
	}
	if _, err := parsePGN(demo + "\n\n[Event \"Bad\"]\n\n1. z9 *"); err == nil {
		t.Fatal("unreadable moves were skipped, want an error")
	}
}

func TestPGNErrorNamesGame(t *testing.T) {
	const link, site, event = "[Link \"https://www.chess.com/game/live/1\"]\n", "[Site \"https://lichess.org/abcd1234\"]\n", "[Event \"Club Night\"]\n"
	const player = "[White \"Target\"]\n"
	for _, tc := range []struct{ name, headers, moves, want string }{
		{"link first", event + site + link, "1. Ke5 *", "game 3 (https://www.chess.com/game/live/1) has invalid PGN: "},
		{"site", event + site, "1. Ke5 *", "game 3 (https://lichess.org/abcd1234) has invalid PGN: "},
		{"unknown site", "[Site \"?\"]\n" + event, "1. Ke5 *", "game 3 (Club Night) has invalid PGN: "},
		{"useless tags", "[Event \"\"]\n[Site \"-\"]\n[Link \" \"]\n", "1. Ke5 *", "game 3 has invalid PGN: "},
		{"no tags", player, "1. Ke5 *", "game 3 has invalid PGN: "},
		{"long value", "[Event \"" + strings.Repeat("é", 81) + "\"]\n", "1. Ke5 *", "game 3 (" + strings.Repeat("é", 80) + "…) has invalid PGN: "},
		{"no valid moves", site, "1. z9 *", "game 3 (https://lichess.org/abcd1234) contains no valid moves"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The second game has no moves: it is skipped but keeps its place in the file.
			_, err := parsePGN(demo + "\n\n[Event \"Unplayed\"]\n\n*\n\n" + tc.headers + "\n" + tc.moves)
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("err = %v, want prefix %q", err, tc.want)
			}
			if strings.HasSuffix(tc.want, ": ") && errors.Unwrap(err) == nil {
				t.Fatalf("err = %v does not wrap the parser error", err)
			}
		})
	}
	// A comment before the first header is not a game, but a game with no moves is.
	const unplayed = "[Event \"Unplayed\"]\n\n*\n\n"
	for _, tc := range []struct{ name, text, want string }{
		{"leading comment", "{ My games }\n" + demo + "\n\n" + site + "\n1. Ke5 *", "game 2 ("},
		{"leading comment and unplayed game", "{ My games }\n" + unplayed + demo + "\n\n" + site + "\n1. Ke5 *", "game 3 ("},
		{"unplayed game first", unplayed + site + "\n1. Ke5 *", "game 2 ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, text := range []string{tc.text, "\ufeff" + strings.ReplaceAll(tc.text, "\n", "\r\n")} {
				if _, err := parsePGN(text); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
					t.Fatalf("err = %v, want prefix %q", err, tc.want)
				}
			}
		})
	}
}
func TestImports(t *testing.T) {
	games, _ := json.Marshal([]rawGame{{PGN: demo}})
	wrapped, _ := json.Marshal(map[string]any{"games": []rawGame{{PGN: demo}}})
	saved, _ := json.Marshal(fixture(t))
	csv := "pgn\n\"" + strings.ReplaceAll(demo, "\"", "\"\"") + "\"\n"
	for _, tc := range []struct {
		name, content string
		isProfile     bool
	}{{"sample.pgn", demo, false}, {"sample.csv", csv, false}, {"games.json", string(games), false}, {"archive.json", string(wrapped), false}, {"profile.json", string(saved), true}} {
		t.Run(tc.name, func(t *testing.T) {
			g, p, e := importData(tc.name, []byte(tc.content))
			if e != nil {
				t.Fatal(e)
			}
			if tc.isProfile {
				if p == nil {
					t.Fatal("missing profile")
				}
			} else if len(g) != 1 {
				t.Fatal("missing game")
			}
		})
	}
}
func TestBadImports(t *testing.T) {
	for _, tc := range []struct{ name, content string }{{"a.txt", "x"}, {"a.csv", "name\nx"}, {"a.csv", "pgn"}, {"a.csv", "pgn,x\na"}, {"a.json", "null"}, {"a.json", "{}"}, {"a.json", "{"}, {"a.pgn", "1. z9"}} {
		t.Run(tc.name+tc.content, func(t *testing.T) {
			if _, _, e := importData(tc.name, []byte(tc.content)); e == nil {
				t.Fatal("accepted invalid file")
			}
		})
	}
}
func TestProfileValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*profile)
	}{{"version", func(p *profile) { p.Version = 2 }}, {"path traversal", func(p *profile) { p.Username = "../bad" }}, {"negative count", func(p *profile) { p.Moves[key(chess.StartingPosition())]["e2e4"] = -1 }}, {"illegal move", func(p *profile) { p.Moves[key(chess.StartingPosition())]["e2e5"] = 1 }}, {"bad FEN", func(p *profile) { p.Moves["bad"] = map[string]int{} }}, {"bad drill", func(p *profile) { p.Puzzles = []puzzle{{FEN: "bad", Best: "e2e4"}} }}, {"negative win drop", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", WinDrop: -1}}
	}}, {"win drop over 100", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", WinDrop: 101}}
	}}, {"unknown drill opening", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Opening: "Sicilian Defense"}}
	}}, {"unknown drill phase", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Phase: "lategame"}}
	}}, {"unknown drill kind", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Kind: "mistake"}}
	}}, {"negative seen count", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Seen: -1}}
	}}, {"negative repeat count", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Repeats: -1}}
	}}, {"huge repeat count", func(p *profile) {
		p.Puzzles = []puzzle{{FEN: chess.StartingPosition().String(), Best: "e2e4", Repeats: math.MaxInt}}
	}}} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t)
			tc.edit(p)
			if validateProfile(p) == nil {
				t.Fatal("accepted invalid profile")
			}
		})
	}
}
func TestUsernamePattern(t *testing.T) {
	for _, tc := range []struct {
		name, username string
		ok             bool
	}{
		{"empty", "", false},
		{"one char", "a", true},
		{"underscore and hyphen", "a_b-c", true},
		{"25 chars", strings.Repeat("a", 25), true},
		{"30 chars", strings.Repeat("a", 30), true},
		{"31 chars", strings.Repeat("a", 31), false},
		{"space", "a b", false},
		{"dot", "a.b", false},
		{"path traversal", "../bad", false},
		{"non-ASCII", "café", false},
		{"trailing newline", "abc\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := usernameRE.MatchString(tc.username); got != tc.ok {
				t.Fatalf("usernameRE.MatchString(%q) = %v, want %v", tc.username, got, tc.ok)
			}
		})
	}
}
func TestProfileSizeLimits(t *testing.T) {
	start := chess.StartingPosition().String()
	drills := func(n int) []puzzle {
		out := make([]puzzle, n)
		for i := range out {
			out[i] = puzzle{FEN: start, Best: "e2e4"}
		}
		return out
	}
	p := fixture(t)
	p.Puzzles = drills(maxPuzzles)
	if err := validateProfile(p); err != nil {
		t.Fatalf("rejected a profile at the drill limit: %v", err)
	}
	p.Puzzles = drills(maxPuzzles + 1)
	if err := validateProfile(p); err == nil || !strings.Contains(err.Error(), "drills") {
		t.Fatalf("accepted too many drills: %v", err)
	}
	p = fixture(t)
	for i := len(p.Moves); i <= maxPositions; i++ {
		p.Moves[fmt.Sprintf("position %d", i)] = map[string]int{}
	}
	if err := validateProfile(p); err == nil || !strings.Contains(err.Error(), "positions") {
		t.Fatalf("accepted too many positions: %v", err)
	}
}
func TestFetchAcrossMonths(t *testing.T) {
	var server *httptest.Server
	calls := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/target/games/archives":
			fmt.Fprintf(w, `{"archives":[%q,%q,"https://evil.invalid/2026/01"]}`, server.URL+"/target/games/2026/01", server.URL+"/target/games/2026/02")
		case "/target/games/2026/02":
			fmt.Fprint(w, `{"games":[{"pgn":"skip","rules":"chess960"},{"pgn":"recent","end_time":2}]}`)
		default:
			fmt.Fprint(w, `{"games":[{"pgn":"old","end_time":1}]}`)
		}
	}))
	defer server.Close()
	g, e := fetchGames(context.Background(), server.Client(), server.URL, "TARGET", 2)
	if e != nil || len(g) != 2 || g[0].PGN != "recent" || g[1].PGN != "old" || calls != 3 {
		t.Fatal(g, calls, e)
	}
}
func TestFetchSkipsForeignArchives(t *testing.T) {
	var server *httptest.Server
	calls := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		base := server.URL + "/target/games"
		fmt.Fprintf(w, `{"archives":[%q,%q,%q]}`, server.URL+"/targetx/games/2026/01", base+"/2026/1", base+"/2026/01/x")
	}))
	defer server.Close()
	g, e := fetchGames(context.Background(), server.Client(), server.URL, "target", 2)
	if e != nil || len(g) != 0 || calls != 1 {
		t.Fatal(g, calls, e)
	}
}
func TestFetchErrors(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Retry-After", "0"); w.WriteHeader(429) }))
	defer s.Close()
	for _, tc := range []struct {
		user string
		n    int
	}{{"bad/user", 1}, {"Target", 0}, {"Target", 201}, {"Target", 2}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			if _, e := fetchGames(context.Background(), s.Client(), s.URL, tc.user, tc.n); e == nil {
				t.Fatal("expected error")
			}
		})
	}
}
func TestRealStockfish(t *testing.T) {
	path := os.Getenv("STOCKLLAMA_TEST_ENGINE")
	if path == "" {
		t.Skip("set STOCKLLAMA_TEST_ENGINE for real-engine integration")
	}
	e, err := newEngine(path, engineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p, err := buildProfile(context.Background(), []rawGame{{PGN: demo}}, "Other", e, nil)
	if err != nil || p.Analysed != 3 || len(p.Puzzles) == 0 {
		t.Fatal(p, err)
	}
	p.Moves = map[string]map[string]int{}
	m, source, err := chooseMove(chess.StartingPosition(), p, e)
	if err != nil || m == nil || source != "Stockfish fallback" {
		t.Fatal(m, source, err)
	}
}
func TestFetchErrorsNameChessCom(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	_, e := fetchGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "chess.com returned 403. Check the username or try again later" {
		t.Fatal(e)
	}
	s.Close()
	_, e = fetchGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "cannot reach Chess.com. Check your internet connection or import a file" {
		t.Fatal(e)
	}
}
func TestFetchRetriesRateLimitOnce(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"archives":[]}`)
	}))
	defer s.Close()
	if _, e := fetchGames(context.Background(), s.Client(), s.URL, "target", 1); e != nil || calls != 2 {
		t.Fatal(calls, e)
	}
}
func TestFetchRequestsHaveDeadline(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"archives":[]}`)
	}))
	defer s.Close()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 12*time.Second {
			t.Errorf("request deadline %v, %v; want at most 12s", d, ok)
		}
		return s.Client().Transport.RoundTrip(r)
	})}
	if _, e := fetchGames(context.Background(), client, s.URL, "target", 1); e != nil || calls != 2 {
		t.Fatal(calls, e)
	}
}
func TestFetchRateLimitMessage(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	_, e := fetchGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "chess.com is rate limiting requests. Try again in a minute" || calls != 2 {
		t.Fatal(calls, e)
	}
}
func TestFetchNotFoundNamesUsername(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	_, e := fetchGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "chess.com returned 404. Check the username or try again later" {
		t.Fatal(e)
	}
}
func TestGetBodyReadsPlainText(t *testing.T) {
	accept := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		fmt.Fprint(w, demo)
	}))
	defer s.Close()
	body, e := getBody(context.Background(), s.Client(), s.URL, "application/x-chess-pgn", true)
	if e != nil {
		t.Fatal(e)
	}
	defer body.Close()
	text, e := io.ReadAll(body)
	if e != nil || string(text) != demo || accept != "application/x-chess-pgn" {
		t.Fatalf("body %q, Accept %q, error %v", text, accept, e)
	}
}
func TestFetchLichessGames(t *testing.T) {
	var path, query, accept string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query, accept = r.URL.Path, r.URL.RawQuery, r.Header.Get("Accept")
		fmt.Fprint(w, demo+"\n\n"+demo+"\n\n"+demo+"\n")
	}))
	defer s.Close()
	g, e := fetchLichessGames(context.Background(), s.Client(), s.URL+"/", "Target_Name", 2)
	if e != nil || len(g) != 2 || g[0].PGN != demo {
		t.Fatal(g, e)
	}
	wantQuery := "max=2&perfType=ultraBullet,bullet,blitz,rapid,classical,correspondence&clocks=false&evals=false&opening=true"
	if path != "/api/games/user/Target_Name" || query != wantQuery || accept != "application/x-chess-pgn" {
		t.Fatalf("path %q, query %q, Accept %q", path, query, accept)
	}
}
func TestFetchLichessGamesEmpty(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer s.Close()
	if g, e := fetchLichessGames(context.Background(), s.Client(), s.URL, "target", 5); e != nil || len(g) != 0 {
		t.Fatal(g, e)
	}
}
func TestFetchLichessGamesErrors(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.NotFound(w, r)
	}))
	defer s.Close()
	for _, tc := range []struct {
		user string
		n    int
	}{{"bad/user", 1}, {"", 1}, {strings.Repeat("a", 31), 1}, {"target", 0}, {"target", 201}} {
		if _, e := fetchLichessGames(context.Background(), s.Client(), s.URL, tc.user, tc.n); e == nil {
			t.Fatalf("%v: expected error", tc)
		}
	}
	if calls != 0 {
		t.Fatalf("bad input sent %d requests", calls)
	}
	_, e := fetchLichessGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "lichess.org has no player with that name" || calls != 1 {
		t.Fatal(calls, e)
	}
}
func TestLichessError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"rate limited", statusError(http.StatusTooManyRequests), "lichess.org is rate limiting requests. Wait a minute and try again"},
		{"no player", statusError(http.StatusNotFound), "lichess.org has no player with that name"},
		{"other status", statusError(http.StatusBadGateway), "lichess.org returned 502. Try again later"},
		{"unreachable", fmt.Errorf("%w: %w", errRequest, errors.New("dial tcp: connection refused")), "cannot reach lichess.org. Check your internet connection or import a file"},
		{"timed out", fmt.Errorf("%w: %w", errRequest, context.DeadlineExceeded), "cannot reach lichess.org. Check your internet connection or import a file"},
	} {
		got := lichessError(tc.err)
		if got == nil || got.Error() != tc.want {
			t.Errorf("%s: got %v, want %q", tc.name, got, tc.want)
		}
		if got != nil && strings.Contains(strings.ToLower(got.Error()), "chess.com") {
			t.Errorf("%s: message mentions Chess.com: %v", tc.name, got)
		}
	}
	canceled := fmt.Errorf("%w: %w", errRequest, context.Canceled)
	if got := lichessError(canceled); !errors.Is(got, context.Canceled) {
		t.Errorf("canceled: got %v, want the cancellation passed through", got)
	}
}
func TestFetchLichessGamesStatusMessages(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusTooManyRequests, "lichess.org is rate limiting requests. Wait a minute and try again"},
		{http.StatusInternalServerError, "lichess.org returned 500. Try again later"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(tc.code)
		}))
		_, e := fetchLichessGames(context.Background(), s.Client(), s.URL, "target", 1)
		s.Close()
		if e == nil || e.Error() != tc.want {
			t.Errorf("%d: got %v, want %q", tc.code, e, tc.want)
		}
	}
}
func TestFetchLichessGamesDoesNotRetryRateLimit(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	_, e := fetchLichessGames(context.Background(), s.Client(), s.URL, "target", 1)
	if e == nil || e.Error() != "lichess.org is rate limiting requests. Wait a minute and try again" {
		t.Fatalf("error = %v, want the wait-a-minute message", e)
	}
	if requests != 1 {
		t.Fatalf("Lichess got %d requests, want 1: a 429 is not retried", requests)
	}
}

func TestSyncLichessDoesNotRetryRateLimit(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer s.Close()
	_, e := syncLichess(context.Background(), s.Client(), s.URL, t.TempDir(), "target")
	if e == nil || !strings.Contains(e.Error(), "rate limiting") {
		t.Fatalf("error = %v, want the rate-limiting message", e)
	}
	if requests != 1 {
		t.Fatalf("Lichess got %d requests during a sync, want 1", requests)
	}
}

func TestFetchLichessGamesHasDeadline(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, demo) }))
	defer s.Close()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 12*time.Second {
			t.Errorf("request deadline %v, %v; want at most 12s", d, ok)
		}
		return s.Client().Transport.RoundTrip(r)
	})}
	if _, e := fetchLichessGames(context.Background(), client, s.URL, "target", 1); e != nil {
		t.Fatal(e)
	}
}

// stalledLichess sends the start of an export, then finishes it after delay.
func stalledLichess(t *testing.T, delay time.Duration) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, demo[:20])
		w.(http.Flusher).Flush()
		select {
		case <-time.After(delay):
			fmt.Fprint(w, demo[20:])
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestGetLichessPGNOutlastsClientTimeout(t *testing.T) {
	s := stalledLichess(t, 600*time.Millisecond)
	client := &http.Client{Timeout: 200 * time.Millisecond, Transport: s.Client().Transport}
	g, e := getLichessPGN(context.Background(), client, s.URL, 10*time.Second)
	if e != nil || len(g) != 1 || g[0].PGN != demo {
		t.Fatal(g, e)
	}
}

func TestGetLichessPGNCancelledDuringBody(t *testing.T) {
	s := stalledLichess(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		res, err := s.Client().Transport.RoundTrip(r)
		// The headers are in, so this lands while the body is being read.
		time.AfterFunc(50*time.Millisecond, cancel)
		return res, err
	})}
	start := time.Now()
	_, e := getLichessPGN(ctx, client, s.URL, time.Minute)
	if !errors.Is(e, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", e)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("cancelling took %v", d)
	}
}

func TestGetLichessPGNDeadlineEndsSlowBody(t *testing.T) {
	s := stalledLichess(t, 10*time.Second)
	start := time.Now()
	_, e := getLichessPGN(context.Background(), s.Client(), s.URL, 200*time.Millisecond)
	if e == nil {
		t.Fatal("expected the deadline to end the request")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the deadline took %v to end the request", d)
	}
}

func TestSyncLichess(t *testing.T) {
	game := func(id, date, clock string) string {
		return "[Event \"Synthetic\"]\n[Site \"https://lichess.org/" + id + "\"]\n[White \"Alpha\"]\n[Black \"Beta\"]\n[UTCDate \"" + date + "\"]\n[UTCTime \"" + clock + "\"]\n\n1. e4 e5 2. Nf3 Nc6 1-0"
	}
	// The store can hold games in any order, so the newest is not always last.
	export := game("Newest01", "2026.10.02", "08:30:15") + "\n\n" + game("Older001", "2026.10.01", "23:59:59") + "\n"
	var path, query string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query = r.URL.Path, r.URL.RawQuery
		fmt.Fprint(w, export)
	}))
	defer s.Close()
	dir := t.TempDir()
	added, e := syncLichess(context.Background(), s.Client(), s.URL+"/", dir, "Target_Name")
	if e != nil || added != 2 {
		t.Fatalf("first sync = %d, %v; want 2", added, e)
	}
	if path != "/api/games/user/Target_Name" || query != lichessQuery+"&sort=dateAsc" {
		t.Fatalf("first sync path %q, query %q; want no since", path, query)
	}
	if !strings.Contains(query, "opening=true") {
		t.Fatalf("first sync query %q, want opening=true", query)
	}
	// The overlap at since comes back and nothing new is added.
	added, e = syncLichess(context.Background(), s.Client(), s.URL, dir, "Target_Name")
	if e != nil || added != 0 {
		t.Fatalf("second sync = %d, %v; want 0", added, e)
	}
	since := time.Date(2026, 10, 2, 8, 30, 15, 0, time.UTC).UnixMilli()
	if want := lichessQuery + fmt.Sprintf("&sort=dateAsc&since=%d", since); query != want {
		t.Fatalf("second sync query %q, want %q", query, want)
	}
	if !strings.Contains(query, "opening=true") {
		t.Fatalf("second sync query %q, want opening=true", query)
	}
}

// syncGame is a synthetic Lichess game whose moves stay valid when cut short.
func syncGame(id, clock string) string {
	return "[Event \"Synthetic\"]\n[Site \"https://lichess.org/" + id + "\"]\n[White \"Alpha\"]\n[Black \"Beta\"]\n[UTCDate \"2026.10.01\"]\n[UTCTime \"" + clock + "\"]\n\n1. e4 e5 2. Nf3 Nc6 1-0\n\n\n"
}

func TestSyncLichessContinuesAfterCutOff(t *testing.T) {
	// The cut falls between two games that started in the same second.
	clocks := []string{"10:00:00", "11:00:00", "11:00:00", "12:00:00"}
	ids := []string{"Game0001", "Game0002", "Game0003", "Game0004"}
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		var games []string
		for i, clock := range clocks {
			at, err := time.Parse("2006.01.02 15:04:05", "2026.10.01 "+clock)
			if err != nil {
				t.Error(err)
			}
			if at.UnixMilli() >= since {
				games = append(games, syncGame(ids[i], clock))
			}
		}
		if r.URL.Query().Get("sort") != "dateAsc" {
			slices.Reverse(games)
		}
		text := strings.Join(games, "")
		if requests > 1 {
			fmt.Fprint(w, text)
			return
		}
		// Stop in the third game, after moves that are a valid shorter game.
		third := strings.Join(games[:2], "") + strings.TrimSuffix(games[2], " 2. Nf3 Nc6 1-0\n\n\n")
		if _, err := parsePGN(third); err != nil {
			t.Errorf("the cut-off text should parse: %v", err)
		}
		fmt.Fprint(w, third)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer s.Close()
	dir := t.TempDir()
	stored := func() (got []string) {
		t.Helper()
		games, err := loadStore(dir, "lichess", "target")
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range games {
			if !strings.HasSuffix(g.PGN, "Nc6 1-0") {
				t.Errorf("stored an incomplete game: %q", g.PGN)
			}
			got = append(got, strings.TrimPrefix(gameID(g.PGN), "https://lichess.org/"))
		}
		return got
	}
	added, err := syncLichess(context.Background(), s.Client(), s.URL, dir, "target")
	if !errors.Is(err, errSyncUnfinished) || added != 2 || !slices.Equal(stored(), ids[:2]) {
		t.Fatalf("cut-off sync = %d, %v, stored %v; want the first 2 games and errSyncUnfinished", added, err, stored())
	}
	added, err = syncLichess(context.Background(), s.Client(), s.URL, dir, "target")
	if err != nil || added != 2 || !slices.Equal(stored(), ids) {
		t.Fatalf("next sync = %d, %v, stored %v; want the other 2 games", added, err, stored())
	}
}

func TestSyncLichessCutOffInFirstGame(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.TrimSuffix(syncGame("Game0001", "10:00:00"), " 1-0\n\n\n"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer s.Close()
	dir := t.TempDir()
	if _, err := syncLichess(context.Background(), s.Client(), s.URL, dir, "target"); err == nil || errors.Is(err, errSyncUnfinished) {
		t.Fatalf("error = %v, want the failed request", err)
	}
	if games, _ := loadStore(dir, "lichess", "target"); len(games) != 0 {
		t.Fatalf("stored %d games, want none", len(games))
	}
}

func TestSyncLichessCancelledStoresNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, syncGame("Game0001", "10:00:00")+syncGame("Game0002", "11:00:00"))
		w.(http.Flusher).Flush()
		time.AfterFunc(50*time.Millisecond, cancel)
		<-r.Context().Done()
	}))
	defer s.Close()
	dir := t.TempDir()
	if _, err := syncLichess(ctx, s.Client(), s.URL, dir, "target"); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if games, _ := loadStore(dir, "lichess", "target"); len(games) != 0 {
		t.Fatalf("a cancelled sync stored %d games", len(games))
	}
}

func TestGetLichessPGNKeepsCompleteGames(t *testing.T) {
	for name, tail := range map[string]func(w http.ResponseWriter, r *http.Request){
		"deadline": func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
		"size cap": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, strings.Repeat(" ", maxBody))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, syncGame("Game0001", "10:00:00")+syncGame("Game0002", "11:00:00"))
				tail(w, r)
			}))
			defer s.Close()
			timeout := time.Minute
			if name == "deadline" {
				timeout = 500 * time.Millisecond
			}
			games, err := getLichessPGN(context.Background(), s.Client(), s.URL, timeout)
			if err == nil || len(games) != 1 || gameID(games[0].PGN) != "https://lichess.org/Game0001" {
				t.Fatalf("got %d games, %v; want the first game and an error", len(games), err)
			}
			if name == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

func TestSyncLichessOnlyGamesWithNoMoves(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[Event \"Synthetic\"]\n[Site \"https://lichess.org/Unplayed\"]\n\n1-0\n\n\n")
	}))
	defer s.Close()
	if added, e := syncLichess(context.Background(), s.Client(), s.URL, t.TempDir(), "target"); e != nil || added != 0 {
		t.Fatalf("sync = %d, %v; want 0 games and no error", added, e)
	}
}
func TestSyncLichessErrors(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.NotFound(w, r)
	}))
	defer s.Close()
	dir := t.TempDir()
	if _, e := syncLichess(context.Background(), s.Client(), s.URL, dir, "bad/user"); e == nil || calls != 0 {
		t.Fatalf("bad username = %v after %d requests; want an error and none", e, calls)
	}
	_, e := syncLichess(context.Background(), s.Client(), s.URL, dir, "target")
	if e == nil || !strings.Contains(e.Error(), "no player") {
		t.Fatalf("404 = %v; want the lichess error", e)
	}
	if games, _ := loadStore(dir, "lichess", "target"); len(games) != 0 {
		t.Fatalf("failed sync stored %d games", len(games))
	}
}

func TestPGNPercentEscapeLine(t *testing.T) {
	text := "% exported by tool\n\n[Event \"A\"]\n[Result \"*\"]\n\n1. e4 e5 *"
	g, err := parsePGN(text)
	if err != nil || len(g) != 1 {
		t.Fatalf("got %d games, want 1: %v", len(g), err)
	}
}

func TestPGNPercentEscapeLineWithBrace(t *testing.T) {
	text := "% tool {\n[Event \"A\"]\n\n1. e4 e5 *\n\n[Event \"B\"]\n\n1. d4 d5 *"
	g, err := parsePGN(text)
	if err != nil || len(g) != 2 {
		t.Fatalf("got %d games, want 2: %v", len(g), err)
	}
}

func TestPGNCommentWrappedOntoPercentLine(t *testing.T) {
	text := "[Event \"A\"]\n\n1. e4 { win chance is 80\n% here } e5 2. Nf3 *\n\n[Event \"B\"]\n\n1. d4 d5 *"
	g, err := parsePGN(text)
	if err != nil || len(g) != 2 {
		t.Fatalf("got %d games, want 2: %v", len(g), err)
	}
}

func TestPGNPercentEscapeLineBetweenGames(t *testing.T) {
	text := "[Event \"A\"]\n\n1. e4 e5 *\n\n% separator\n\n[Event \"B\"]\n\n1. d4 d5 *"
	g, err := parsePGN(text)
	if err != nil || len(g) != 2 {
		t.Fatalf("got %d games, want 2: %v", len(g), err)
	}
}

func TestGameID(t *testing.T) {
	const lichess = `[Event "Rated Blitz game"]
[Site "https://lichess.org/AbCd1234"]
[White "Alice"]
[Black "Bob"]
[UTCDate "2026.01.02"]

1. e4 e5 2. Nf3 Nc6 1-0`
	const file = "1. d4 d5 2. c4 e6 0-1"
	// Rows with the same game must share an ID; rows with different games must not.
	tests := []struct {
		name, game, pgn, want string
	}{
		{"chess.com", "A", `[Event "Live Chess"]
[Site "Chess.com"]
[White "Alice"]
[Black "Bob"]
[Link "https://www.chess.com/game/live/123456789"]

1. e4 e5 1-0`, "https://www.chess.com/game/live/123456789"},
		{"lichess", "B", lichess, "https://lichess.org/AbCd1234"},
		{"lichess /white", "B", strings.Replace(lichess, "AbCd1234", "AbCd1234/white?x=1#5", 1), "https://lichess.org/AbCd1234"},
		{"file", "C", file, ""},
		{"file with clocks", "C", "1. d4 { [%clk 0:09:58] } d5 { [%clk 0:09:57] }\n2. c4\te6 0-1", ""},
		{"other moves", "D", "1. d4 d5 2. c4 c6 0-1", ""},
		{"other players", "E", "[White \"Carol\"]\n[Black \"Dave\"]\n\n" + file, ""},
	}
	byID := map[string]string{}
	for _, tt := range tests {
		got := gameID(tt.pgn)
		if tt.want != "" && got != tt.want {
			t.Errorf("%s: gameID = %q, want %q", tt.name, got, tt.want)
		}
		if game, ok := byID[got]; ok && game != tt.game {
			t.Errorf("%s: game %s shares ID %q with game %s", tt.name, tt.game, got, game)
		}
		byID[got] = tt.game
	}
	if len(byID) != 5 {
		t.Errorf("got %d distinct IDs, want 5", len(byID))
	}
}
func TestProfileSite(t *testing.T) {
	for _, tc := range []struct {
		site string
		ok   bool
	}{{"", true}, {"chesscom", true}, {"lichess", true}, {"fide", false}, {"Lichess", false}, {"lichess/../x", false}} {
		t.Run(tc.site, func(t *testing.T) {
			var p profile
			if err := json.Unmarshal(profileJSON(t, fixture(t), tc.site), &p); err != nil {
				t.Fatal(err)
			}
			if err := validateProfile(&p); (err == nil) != tc.ok {
				t.Fatalf("site %q: err = %v", tc.site, err)
			}
		})
	}
}
func TestPatternCount(t *testing.T) {
	p := &profile{Puzzles: []puzzle{
		{Phase: "opening", Kind: "blunder"},
		{Phase: "opening", Kind: "mistake"},
		{Phase: "middlegame", Kind: "blunder"},
		{Phase: "endgame", Kind: "blunder"},
		{},
	}}
	for _, tc := range []struct {
		name        string
		phase, kind string
		want        int
	}{
		{"phase only", "opening", "", 2},
		{"kind only", "", "blunder", 3},
		{"both", "opening", "blunder", 1},
		{"both no match", "endgame", "mistake", 0},
		{"neither matches all", "", "", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := patternCount(p, tc.phase, tc.kind); got != tc.want {
				t.Errorf("patternCount(p, %q, %q) = %d, want %d", tc.phase, tc.kind, got, tc.want)
			}
		})
	}
	if habitMin != 2 {
		t.Errorf("habitMin = %d, want 2", habitMin)
	}
}
func TestLeaks(t *testing.T) {
	repeat := func(n int, q puzzle) []puzzle { return slices.Repeat([]puzzle{q}, n) }
	const sicilian, french = "Sicilian Defense", "French Defense"
	for _, tc := range []struct {
		name     string
		puzzles  []puzzle
		headline string
		bullets  []string
	}{
		{"no puzzles", nil, "", nil},
		{"untagged", repeat(3, puzzle{}), "", nil},
		{"mix", slices.Concat(
			repeat(2, puzzle{Phase: "opening", Kind: "bad_trade", Opening: french}),
			repeat(3, puzzle{Phase: "endgame", Kind: "missed_mate", Opening: french}),
			repeat(1, puzzle{Phase: "endgame", Kind: "hanging_piece", Opening: french}),
			repeat(4, puzzle{Phase: "middlegame", Kind: "hanging_piece", Opening: sicilian}),
			repeat(1, puzzle{}),
		), "Hung pieces in the middlegame with the Sicilian Defense", []string{
			"You lose the most points in the endgame (4/11 mistakes)",
			"5 mistakes were hung pieces",
			"3 mistakes were missed mates",
		}},
		{"opening at 40%", slices.Concat(
			repeat(2, puzzle{Kind: "blunder", Opening: sicilian}),
			repeat(3, puzzle{Kind: "blunder", Opening: "Unclassified"}),
		), "Blunders with the Sicilian Defense", []string{"5 mistakes were blunders"}},
		{"opening below 40%", slices.Concat(
			repeat(1, puzzle{Kind: "blunder", Opening: sicilian}),
			repeat(2, puzzle{Kind: "blunder"}),
		), "Blunders", []string{"3 mistakes were blunders"}},
		{"share is of the top kind only", slices.Concat(
			repeat(2, puzzle{Kind: "blunder", Opening: sicilian}),
			repeat(1, puzzle{Kind: "missed_mate", Opening: french}),
			repeat(4, puzzle{Opening: french}),
		), "Blunders with the Sicilian Defense", []string{"2 mistakes were blunders"}},
		{"unclassified opening", repeat(2, puzzle{Phase: "endgame", Kind: "hanging_piece", Opening: "Unclassified"}),
			"Hung pieces in the endgame", []string{
				"You lose the most points in the endgame (2/2 mistakes)",
				"2 mistakes were hung pieces",
			}},
		{"ties", slices.Concat(
			repeat(2, puzzle{Phase: "opening", Kind: "missed_mate", Opening: sicilian}),
			repeat(1, puzzle{Phase: "opening", Kind: "bad_trade", Opening: sicilian}),
			repeat(1, puzzle{Phase: "middlegame", Kind: "bad_trade", Opening: french}),
			repeat(2, puzzle{Phase: "middlegame", Kind: "material_loss"}),
		), "Bad trades in the middlegame with the French Defense", []string{
			"You lose the most points in the middlegame (3/6 mistakes)",
			"2 mistakes were bad trades",
			"2 mistakes were material losses",
		}},
		{"repeats count everywhere", []puzzle{
			{Phase: "opening", Kind: "blunder", Opening: sicilian, Repeats: 2},
			{Phase: "endgame", Kind: "blunder", Opening: french},
			{Phase: "endgame", Kind: "bad_trade", Opening: french},
		}, "Blunders in the opening with the Sicilian Defense", []string{
			"You lose the most points in the opening (3/5 mistakes)",
			"4 mistakes were blunders",
		}},
		{"each kind once", []puzzle{{Phase: "opening", Kind: "blunder"}, {Phase: "opening", Kind: "missed_mate"}},
			"", []string{"You lose the most points in the opening (2/2 mistakes)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headline, bullets := leaks(&profile{Puzzles: tc.puzzles})
			if headline != tc.headline || !slices.Equal(bullets, tc.bullets) {
				t.Errorf("leaks = %q, %q, want %q, %q", headline, bullets, tc.headline, tc.bullets)
			}
		})
	}
	for _, kind := range mistakeKinds {
		if kindNames[kind] == "" {
			t.Errorf("no plain English name for %q", kind)
		}
	}
}
func TestMistakeKind(t *testing.T) {
	const start = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1"
	const afterD5 = "rnbqkbnr/ppp1pppp/8/3p4/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 2"
	const scandi = "rnbqkbnr/ppp1pppp/8/3p4/4P3/8/PPPP1PPP/RNBQKBNR w KQkq d6 0 2"
	for _, tc := range []struct {
		name, fen, played string
		a, b              evaluation
	}{
		{"missed_mate", start, "e2e4", evaluation{CP: mateScore(2), Move: "d2d4"}, evaluation{CP: 0}},
		{"allowed_mate", start, "f2f3", evaluation{CP: 0, Move: "e2e4"}, evaluation{CP: mateScore(2), Move: "e7e5"}},
		{"hanging_piece", afterD5, "e2e4", evaluation{CP: 0, Move: "d2d4"}, evaluation{CP: 150, Move: "d5e4"}},
		{"bad_trade", scandi, "e4d5", evaluation{CP: 0, Move: "b1c3"}, evaluation{CP: 150, Move: "d8d5"}},
		{"material_loss", scandi, "a2a3", evaluation{CP: 0, Move: "e4d5"}, evaluation{CP: 150, Move: "d5e4"}},
		{"missed_tactic", scandi, "g1f3", evaluation{CP: 50, Move: "e4d5"}, evaluation{CP: 100, Move: "g8f6"}},
		{"lost_advantage", start, "e2e4", evaluation{CP: 300, Move: "g1f3"}, evaluation{CP: 0, Move: "e7e5"}},
		{"blunder", start, "e2e4", evaluation{CP: 0, Move: "g1f3"}, evaluation{CP: 200, Move: "e7e5"}},
		{"blunder", start, "e2e4", evaluation{CP: 0, Move: "zz"}, evaluation{CP: 200, Move: "e2e4"}},
		{"blunder", start, "e2e4", evaluation{CP: 0}, evaluation{CP: 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := gameAt(tc.fen)
			if err != nil {
				t.Fatal(err)
			}
			before := g.Position()
			move, err := legalMove(before, tc.played)
			if err != nil {
				t.Fatal(err)
			}
			if got := mistakeKind(before, before.Update(move), move, tc.a, tc.b); got != tc.name {
				t.Fatalf("got %s, want %s", got, tc.name)
			}
		})
	}
}
func TestDrillsHaveMistakeKind(t *testing.T) {
	// Black plays 1...d5 and White's best reply takes the pawn that moved.
	raw := strings.Split(demo, "1. e4")[0] + "1. e4 d5 1-0"
	e := &fakeEngine{values: []evaluation{{CP: 20, Move: "e7e5"}, {CP: 200, Move: "e4d5"}}}
	p, err := buildProfile(context.Background(), []rawGame{{PGN: raw}}, "Other", e, nil)
	if err != nil || len(p.Puzzles) != 1 || e.calls != 2 {
		t.Fatalf("%+v %v %d", p, err, e.calls)
	}
	if k := p.Puzzles[0].Kind; k != "hanging_piece" || !slices.Contains(mistakeKinds, k) {
		t.Fatalf("drill kind %q", k)
	}
	if o := p.Puzzles[0].Opening; o != "King's Pawn Game" || validateProfile(p) != nil {
		t.Fatalf("drill opening %q", o)
	}
}
