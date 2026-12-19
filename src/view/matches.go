package view

import (
	"strconv"
)

// The recent-matches list: the player page's record of what happened lately.
//
// A room on this site is a match. Players rematch in place, and a race-to match
// is many games in one room, so a run of games against one opponent is one
// event to the people who played it. The page used to show the same games
// twice: as a strip of result pips grouped by match, and as a flat list of
// twenty game rows under it. This list is both at once. A row is a match, its
// pips are the games inside it, and a lone game is simply a match of one.

// MatchView is one row of the recent-matches list.
type MatchView struct {
	// URL is where the row leads: a match's first game, or the lone game.
	//
	// Built from the room id rather than taken from the oldest game shown: on a
	// match the window cut into, the oldest *shown* game is not the match's
	// first one. Room-less (backfilled) games never form a match, so they never
	// need this.
	URL string
	// Label is the row link's accessible name, the whole row as one sentence.
	Label string

	Opponent  string // "cdpplayer" / "BOT Queen" / "Guest"
	OppTitle  string
	OppGlyph  string
	OppRating string // going into the newest game, rated games only

	// Result is the tinted headline: "Won 2½–½" for a match, "Won by
	// checkmate" for a lone game. Class is its win/draw/loss tint.
	Result string
	Class  string
	// Games counts a match's games ("3 games"). Empty for a lone game, where it
	// would only say "1 game".
	Games   string
	Variant string // "½ + 1 blitz"
	When    string // the newest game's day

	// Delta is the rating change across every rated game in the row, tinted
	// with DeltaClass. Empty when no game in it was rated.
	Delta      string
	DeltaClass string

	// Pips are the match's games, oldest first, each a link to its replay.
	// Empty for a lone game: its row already is the link.
	Pips []MatchPip
	// Partial marks a match the window cut into. Its score then covers only the
	// games shown, which Games says ("last 3 games") so the number is not quietly
	// wrong.
	Partial bool
}

// MatchPip is one game inside a match.
type MatchPip struct {
	URL   string
	Class string // win / draw / loss
	Label string // "Game 3: won by checkmate"
}

// IsMatch reports whether the row is a real match rather than a lone game. A
// partial row counts at any size: it is the visible end of a longer match.
func (m MatchView) IsMatch() bool { return len(m.Pips) > 1 || m.Partial }

// NewRecentMatches folds the recent-games list (newest first) into match rows,
// also newest first.
//
// Games are grouped by *consecutive* room, not by collecting every game of a
// room: this is a timeline, so a room revisited later is a separate row.
//
// olderRoomID is the room of the first game beyond the window, used only to
// decide whether the oldest row is cut off. Empty when the account has no
// older games, in which case nothing is partial.
func NewRecentMatches(games []ProfileGameView, olderRoomID string) []MatchView {
	var out []MatchView
	for i := 0; i < len(games); {
		// a run is every following game in the same room; a room-less game
		// (backfilled) never merges with a neighbour
		j := i + 1
		for j < len(games) && games[i].RoomID != "" && games[j].RoomID == games[i].RoomID {
			j++
		}
		run := games[i:j]
		partial := j == len(games) && olderRoomID != "" && run[0].RoomID == olderRoomID
		out = append(out, newMatchView(run, partial))
		i = j
	}
	return out
}

// newMatchView builds one row from a run of games, newest first.
func newMatchView(run []ProfileGameView, partial bool) MatchView {
	newest := run[0]
	v := MatchView{
		URL:       newest.URL,
		Opponent:  newest.Opponent,
		OppTitle:  newest.OppTitle,
		OppGlyph:  newest.OppGlyph,
		OppRating: newest.OppRating,
		Variant:   newest.Variant,
		When:      newest.When,
		Partial:   partial,
	}

	var mine float64
	var change int
	rated := false
	for _, g := range run {
		switch g.Class {
		case "win":
			mine++
		case "draw":
			mine += 0.5
		}
		if g.Change != nil {
			change += *g.Change
			rated = true
		}
	}
	if rated {
		v.Delta, v.DeltaClass = RatingDelta(&change)
	}

	if len(run) == 1 && !partial {
		v.Result, v.Class = gameResult(newest), newest.Class
		v.Label = v.Result + " against " + v.Opponent + ", " + v.Variant + ", " + v.When
		return v
	}

	theirs := float64(len(run)) - mine
	switch {
	case mine > theirs:
		v.Class = "win"
	case mine < theirs:
		v.Class = "loss"
	default:
		v.Class = "draw"
	}
	v.Result = matchResultWord(v.Class) + " " + FormatPoints(mine) + "–" + FormatPoints(theirs)
	v.Games = pluralGames(len(run))
	if partial {
		v.Games = "last " + v.Games
	}
	if newest.RoomID != "" {
		v.URL = "/" + newest.RoomID + "/1"
	}
	// pips read as a timeline, oldest first
	for k := len(run) - 1; k >= 0; k-- {
		g := run[k]
		label := lowerFirst(gameResult(g))
		if g.Index > 0 {
			label = "Game " + strconv.Itoa(g.Index) + ": " + label
		}
		v.Pips = append(v.Pips, MatchPip{URL: g.URL, Class: g.Class, Label: label})
	}
	v.Label = v.Result + " against " + v.Opponent + ", " + v.Games + ", " + v.Variant + ", " + v.When
	return v
}

// gameResult is a single game's outcome and how it was reached ("Won by
// checkmate", "Lost on time").
func gameResult(g ProfileGameView) string {
	if p := ReasonPhrase(g.Reason); p != "" {
		return g.Result + " " + p
	}
	return g.Result
}

// lowerFirst lowercases an ASCII first letter, for a result that follows a
// "Game 3:" prefix.
func lowerFirst(s string) string {
	if s == "" || s[0] < 'A' || s[0] > 'Z' {
		return s
	}
	return string(s[0]+('a'-'A')) + s[1:]
}

// ReasonPhrase renders a DB-canonical method token as the adverbial phrase that
// follows a result ("Won *by checkmate*"). It mirrors resultReasons in
// lio-game.js, so a game is not described one way in the result overlay and
// another on a profile.
func ReasonPhrase(reason string) string {
	switch reason {
	case "checkmate":
		return "by checkmate"
	case "resignation":
		return "by resignation"
	case "time":
		return "on time"
	case "stalemate":
		return "by stalemate"
	case "insufficient":
		return "by insufficient material"
	case "agreement":
		return "by agreement"
	case "repetition":
		return "by repetition"
	case "moverule":
		return "by the 25-move rule"
	case "abandoned":
		return "by abandonment"
	}
	return ""
}

// matchResultWord names a match outcome in the same vocabulary a single game
// uses, so a match row and a game row read the same apart from what differs.
func matchResultWord(class string) string {
	switch class {
	case "win":
		return "Won"
	case "loss":
		return "Lost"
	default:
		return "Drew"
	}
}
