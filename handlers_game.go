package main

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/notnil/chess"
)

func (a *app) handleHint(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode  string `json:"mode"`
		Index int    `json:"index"`
	}
	if err := decode(w, r, &in); err != nil {
		fail(w, err)
		return
	}
	a.mu.Lock()
	p, busy, fen, outcome := a.current, a.job.Busy, a.game.FEN(), a.game.Outcome()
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
		fen, outcome = p.Puzzles[in.Index].FEN, chess.NoOutcome
	}
	// A drawn game can still have legal moves, and its FEN does not show a draw by repetition.
	if outcome != chess.NoOutcome {
		writeJSON(w, map[string]string{"text": "Game finished Start a new game to continue", "move": ""})
		return
	}
	g, err := gameAt(fen)
	if err != nil {
		fail(w, errBadDrill)
		return
	}
	text, move, err := positionSuggestion(p, g.Position(), a)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, map[string]string{"text": shortText(text), "move": move})
}

// evalMs is the search time for one evaluation.
const evalMs = 100

type evalResponse struct {
	// Win is White's win chance from 0 to 100.
	Win int `json:"win"`
	// Label is the score from White's side, such as +1.3 or -M3, or the result of a finished game.
	Label string `json:"label"`
}

func (a *app) handleEval(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FEN string `json:"fen"`
	}
	if err := decode(w, r, &in); err != nil {
		fail(w, err)
		return
	}
	a.mu.Lock()
	busy := a.job.Busy
	a.mu.Unlock()
	if busy {
		failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
		return
	}
	g, err := gameAt(in.FEN)
	if err != nil || !oneKingEach(g.Position()) {
		fail(w, fmt.Errorf("this position is invalid. Send a full FEN"))
		return
	}
	switch g.Outcome() {
	case chess.WhiteWon:
		writeJSON(w, evalResponse{100, "1-0"})
		return
	case chess.BlackWon:
		writeJSON(w, evalResponse{0, "0-1"})
		return
	case chess.Draw:
		writeJSON(w, evalResponse{50, "1/2-1/2"})
		return
	}
	pos := g.Position()
	v, err := a.Analyse(pos.String(), evalMs)
	if err != nil {
		failStatus(w, http.StatusServiceUnavailable, err)
		return
	}
	cp := v.CP
	if pos.Turn() == chess.Black {
		cp = -cp
	}
	writeJSON(w, evalResponse{int(math.Round(winPct(cp))), scoreLabel(cp)})
}

// oneKingEach reports whether both sides have exactly one king. The FEN parser
// does not check this, and Stockfish exits on such a position.
func oneKingEach(pos *chess.Position) bool {
	board, _, _ := strings.Cut(pos.String(), " ")
	return strings.Count(board, "K") == 1 && strings.Count(board, "k") == 1
}

// scoreLabel writes a score in pawns, such as +1.3, or as moves to mate, such as M3 or -M3.
func scoreLabel(cp int) string {
	switch n := mateDistance(cp); {
	case n > 0:
		return fmt.Sprintf("M%d", n)
	case n < 0:
		return fmt.Sprintf("-M%d", -n)
	}
	tenths := math.Round(float64(cp) / 10)
	if tenths == 0 {
		return "0.0" // not +0.0 or -0.0
	}
	return fmt.Sprintf("%+.1f", tenths/10)
}

func (a *app) handleCoach(w http.ResponseWriter, r *http.Request) {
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
	pos := g.Position()
	advice, err := positionAdvice(p, pos, a)
	if err != nil {
		fail(w, err)
		return
	}
	facts, verified := advice, []string(nil)
	if s.Provider != "builtin" {
		// A failed search leaves the list empty, so any move the model names falls back to the hint.
		moves, _ := a.TopMoves(pos.String(), 30, 3)
		for _, uci := range moves {
			if m, err := legalMove(pos, uci); err == nil {
				verified = append(verified, (chess.AlgebraicNotation{}).Encode(pos, m))
			}
		}
		facts += "\nVerified moves " + strings.Join(verified, " ")
		for _, q := range p.Puzzles {
			if d, err := gameAt(q.FEN); err == nil && q.Phase != "" && q.Kind != "" && key(d.Position()) == key(pos) {
				facts += "\nSaved mistake phase " + q.Phase + " kind " + q.Kind
				break
			}
		}
	}
	answer, err := coachWithFacts(r.Context(), p, s, facts, in.Question)
	if err != nil {
		fail(w, err)
		return
	}
	if s.Provider != "builtin" && !movesOK(answer, pos, verified) {
		answer = shortText(advice)
	}
	writeJSON(w, map[string]string{"text": answer})
}

func (a *app) handlePlay(w http.ResponseWriter, r *http.Request) {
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
			fail(w, fmt.Errorf("the game changed during the search. Try again"))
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
}

// handleUndo takes back the human's last move and any reply to it. An engine
// opening move stays, because the human has no earlier move to take back.
func (a *app) handleUndo(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.job.Busy {
		failStatus(w, http.StatusConflict, fmt.Errorf("wait for analysis to finish"))
		return
	}
	moves := a.game.Moves()
	keep := len(moves) - 2
	if a.game.Position().Turn() != a.human {
		keep = len(moves) - 1 // no reply yet, or the human's move ended the game
	}
	if keep >= 0 {
		// A new game also makes a pending handlePlay search drop its reply.
		game := chess.NewGame()
		for _, m := range moves[:keep] {
			if err := game.Move(m); err != nil {
				fail(w, err)
				return
			}
		}
		a.game = game
	}
	writeJSON(w, a.board(""))
}

func (a *app) handleDrill(w http.ResponseWriter, r *http.Request) {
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
			message = "Correct. You found the engine's preferred reply."
		} else {
			message = "Try again, or reveal the engine's preferred reply."
		}
		// Update a copy: hints and coaching read a.current without holding a.mu,
		// and a failed save must leave the progress in memory unchanged.
		p := *a.current
		p.Puzzles = slices.Clone(p.Puzzles)
		p.Puzzles[in.Index].Seen++
		if correct {
			p.Puzzles[in.Index].Solved = true
		}
		if err = a.saveProfile(&p); err != nil {
			fail(w, err)
			return
		}
		a.current = &p
	}
	result := drillResponse{Correct: correct, Fen: q.FEN, Kind: q.Kind, Legal: []string{}, Loss: q.Loss, Message: message, Next: nextDrill(a.current.Puzzles, in.Index), Phase: q.Phase, WinDrop: q.WinDrop}
	for _, d := range a.current.Puzzles {
		if d.Solved {
			result.SolvedCount++
		}
	}
	if in.Reveal || correct {
		// The solution is named from the original position, before any move is played.
		m, _ := legalMove(g.Position(), q.Best)
		result.Solution = (chess.AlgebraicNotation{}).Encode(g.Position(), m)
		if correct {
			// Play the correct move so the board keeps it, capture included,
			// and offer no further moves until the next drill loads.
			if err := g.Move(m); err == nil {
				result.Fen = g.Position().String()
				result.LastMove = q.Best
			}
		}
	}
	if !correct {
		for _, m := range g.ValidMoves() {
			result.Legal = append(result.Legal, m.String())
		}
	}
	writeJSON(w, result)
}
