package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/notnil/chess"
)

func shortText(s string) string {
	s = strings.NewReplacer(".", " ", "·", " ", "→", " ", "←", " ", "↓", " ", "…", " ", ";", " ", ":", " ", "—", " ").Replace(s)
	words := strings.Fields(s)
	return strings.Join(words[:min(40, len(words))], " ")
}
func movePurpose(pos *chess.Position, m *chess.Move) string {
	san := (chess.AlgebraicNotation{}).Encode(pos, m)
	if strings.HasSuffix(san, "#") {
		return "deliver mate"
	}
	piece := pos.Board().Piece(m.S2()).Type()
	if piece != chess.NoPieceType {
		return "capture the " + map[chess.PieceType]string{chess.Queen: "queen", chess.Rook: "rook", chess.Bishop: "bishop", chess.Knight: "knight", chess.Pawn: "pawn", chess.King: "king"}[piece]
	}
	if strings.HasSuffix(san, "+") {
		return "give check"
	}
	return "improve the position according to Stockfish"
}
func positionAdvice(p *profile, pos *chess.Position, e analyser) (string, error) {
	if len(pos.ValidMoves()) == 0 {
		return "Game finished Start a new game to continue", nil
	}
	for _, q := range p.Puzzles {
		g, err := gameAt(q.FEN)
		if err != nil || key(g.Position()) != key(pos) {
			continue
		}
		m, err := legalMove(pos, q.Best)
		if err != nil {
			continue
		}
		label := "Single example"
		if n := patternCount(p, q.Phase, q.Kind); q.Phase != "" && q.Kind != "" && n >= habitMin {
			label = fmt.Sprintf("Habit seen %d times", n)
		}
		if q.WinDrop > 0 {
			label += fmt.Sprintf(" Turning point: win chance fell %d points", q.WinDrop)
		}
		return fmt.Sprintf("Play %s to %s This reply was available after %s played %s in a saved game %s", (chess.AlgebraicNotation{}).Encode(pos, m), movePurpose(pos, m), p.Username, q.Played, label), nil
	}
	v, err := e.Analyse(pos.String(), 30)
	if err != nil {
		return "Stockfish unavailable " + report(p), nil
	}
	m, err := legalMove(pos, v.Move)
	if err != nil {
		return "", err
	}
	note := fmt.Sprintf("Play %s to %s", (chess.AlgebraicNotation{}).Encode(pos, m), movePurpose(pos, m))
	if len(p.Puzzles) > 0 {
		return note + fmt.Sprintf(" Study %d saved mistakes from %s before playing them", len(p.Puzzles), p.Username), nil
	}
	return note + " No matching mistake was found in the saved sample", nil
}

// moveToken has no word boundaries so _Nf3_ is caught, and it accepts 0-0 so that spelling is rejected
var moveToken = regexp.MustCompile(`[KQRBN]?[a-h]?[1-8]?x?[a-h][1-8](=[QRBN])?|[O0]-[O0](-[O0])?`)

// movesOK reports whether every move named in reply is legal in pos and listed in allowed as SAN.
// A bare square counts as a pawn move. Check and mate marks are ignored.
func movesOK(reply string, pos *chess.Position, allowed []string) bool {
	verified := map[string]bool{}
	for _, m := range pos.ValidMoves() {
		san := (chess.AlgebraicNotation{}).Encode(pos, m)
		if slices.Contains(allowed, san) {
			verified[strings.TrimRight(san, "+#")] = true
		}
	}
	for _, token := range moveToken.FindAllString(reply, -1) {
		if !verified[token] {
			return false
		}
	}
	return true
}
