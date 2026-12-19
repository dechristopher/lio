package view

import "testing"

func intp(n int) *int { return &n }

// TestRecentMatchesGroupByRoom locks the list's unit: consecutive games in one
// room are one row, newest row first, and a room-less (backfilled) game never
// merges with a neighbour even when both have an empty room id.
func TestRecentMatchesGroupByRoom(t *testing.T) {
	games := []ProfileGameView{ // newest first, as the handler loads them
		{RoomID: "rB", Index: 1, Result: "Lost", Class: "loss", Opponent: "b", URL: "/rB/1"},
		{RoomID: "rA", Index: 3, Result: "Won", Class: "win", Opponent: "a", URL: "/rA/3"},
		{RoomID: "rA", Index: 2, Result: "Drew", Class: "draw", Opponent: "a", URL: "/rA/2"},
		{RoomID: "rA", Index: 1, Result: "Won", Class: "win", Opponent: "a", URL: "/rA/1"},
		{RoomID: "", Result: "Won", Class: "win", Opponent: "c", URL: "/game/u1"},
		{RoomID: "", Result: "Won", Class: "win", Opponent: "c", URL: "/game/u2"},
	}
	got := NewRecentMatches(games, "")
	if len(got) != 4 {
		t.Fatalf("got %d rows, want 4 (rB, rA, and two room-less games)", len(got))
	}
	if got[0].Opponent != "b" || got[0].IsMatch() {
		t.Errorf("row 0 = %+v, want the lone rB game", got[0])
	}
	m := got[1]
	if !m.IsMatch() || m.Result != "Won 2½–½" || m.Class != "win" || m.Games != "3 games" {
		t.Errorf("match row = result %q class %q games %q", m.Result, m.Class, m.Games)
	}
	if got[2].IsMatch() || got[3].IsMatch() {
		t.Error("room-less games must stand alone")
	}
}

// TestRecentMatchesPipsOldestFirst checks a match's pips read as a timeline,
// each naming its game, while the row itself leads to game 1.
func TestRecentMatchesPipsOldestFirst(t *testing.T) {
	games := []ProfileGameView{
		{RoomID: "rA", Index: 2, Result: "Lost", Class: "loss", Reason: "time", Opponent: "a", URL: "/rA/2"},
		{RoomID: "rA", Index: 1, Result: "Won", Class: "win", Reason: "checkmate", Opponent: "a", URL: "/rA/1"},
	}
	m := NewRecentMatches(games, "")[0]
	if len(m.Pips) != 2 || m.Pips[0].URL != "/rA/1" || m.Pips[1].URL != "/rA/2" {
		t.Fatalf("pips = %+v, want game 1 then game 2", m.Pips)
	}
	if m.Pips[0].Label != "Game 1: won by checkmate" {
		t.Errorf("pip label = %q", m.Pips[0].Label)
	}
	if m.Pips[1].Label != "Game 2: lost on time" {
		t.Errorf("pip label = %q", m.Pips[1].Label)
	}
	if m.URL != "/rA/1" {
		t.Errorf("row URL = %q, want the match's first game", m.URL)
	}
	if m.Result != "Drew 1–1" || m.Class != "draw" {
		t.Errorf("an even match = %q/%q, want Drew 1–1/draw", m.Result, m.Class)
	}
}

// TestRecentMatchesLoneGame checks a single game reads as a game, not as a
// "match" of one: its result names how it ended, it has no pips (the row is
// already the link), and it links to that game itself.
func TestRecentMatchesLoneGame(t *testing.T) {
	m := NewRecentMatches([]ProfileGameView{
		{RoomID: "rA", Index: 1, Result: "Won", Class: "win", Reason: "checkmate",
			Opponent: "BOT Pawn", Variant: "1 + 2 rapid", When: "Aug 2, 2026", URL: "/rA/1"},
	}, "")[0]
	if m.Result != "Won by checkmate" || m.Games != "" || len(m.Pips) != 0 {
		t.Errorf("lone game = result %q games %q pips %d", m.Result, m.Games, len(m.Pips))
	}
	if m.Label != "Won by checkmate against BOT Pawn, 1 + 2 rapid, Aug 2, 2026" {
		t.Errorf("label = %q", m.Label)
	}
}

// TestRecentMatchesPartial covers the oldest row the window cut into: it still
// leads to the match's real first game, and it says its score covers only the
// games shown rather than quietly reporting a partial score as the final one.
func TestRecentMatchesPartial(t *testing.T) {
	games := []ProfileGameView{
		{RoomID: "rB", Index: 4, Result: "Won", Class: "win", Opponent: "b", URL: "/rB/4"},
		{RoomID: "rB", Index: 3, Result: "Won", Class: "win", Opponent: "b", URL: "/rB/3"},
	}
	m := NewRecentMatches(games, "rB")[0]
	if !m.Partial || !m.IsMatch() {
		t.Fatal("a row the window cut into should be a partial match")
	}
	if m.URL != "/rB/1" {
		t.Errorf("URL = %q, want /rB/1, not the oldest game shown", m.URL)
	}
	if m.Games != "last 2 games" {
		t.Errorf("games = %q, want last 2 games", m.Games)
	}
	// one game of a cut match is still a match, not a lone game
	one := NewRecentMatches(games[:1], "rB")[0]
	if !one.IsMatch() || one.Games != "last 1 game" {
		t.Errorf("one shown game of a cut match = match:%v games %q", one.IsMatch(), one.Games)
	}
	// an older game from a different room cuts nothing
	if whole := NewRecentMatches(games, "rZ")[0]; whole.Partial {
		t.Error("a different older room should not mark the row partial")
	}
}

// TestRecentMatchesRatingChange sums the rating change across a match's rated
// games, and claims none when no game in the row was rated.
func TestRecentMatchesRatingChange(t *testing.T) {
	games := []ProfileGameView{
		{RoomID: "rA", Index: 3, Result: "Won", Class: "win", Change: intp(8)},
		{RoomID: "rA", Index: 2, Result: "Lost", Class: "loss", Change: intp(-11)},
		{RoomID: "rA", Index: 1, Result: "Won", Class: "win", Change: intp(6)},
	}
	m := NewRecentMatches(games, "")[0]
	if m.Delta != "+3" || m.DeltaClass != "win" {
		t.Errorf("delta = %q/%q, want +3/win", m.Delta, m.DeltaClass)
	}
	unrated := NewRecentMatches([]ProfileGameView{
		{RoomID: "rB", Index: 1, Result: "Won", Class: "win"},
	}, "")[0]
	if unrated.Delta != "" {
		t.Errorf("an unrated game claims a change of %q", unrated.Delta)
	}
	// a rated match that nets out to nothing says so, rather than going blank
	even := NewRecentMatches([]ProfileGameView{
		{RoomID: "rC", Index: 2, Result: "Lost", Class: "loss", Change: intp(-5)},
		{RoomID: "rC", Index: 1, Result: "Won", Class: "win", Change: intp(5)},
	}, "")[0]
	if even.Delta != "±0" {
		t.Errorf("net-zero match = %q, want ±0", even.Delta)
	}
}

// TestRecentMatchesEmpty checks no games is no rows, not a nil-pointer panic.
func TestRecentMatchesEmpty(t *testing.T) {
	if got := NewRecentMatches(nil, ""); len(got) != 0 {
		t.Errorf("got %d rows from no games", len(got))
	}
}
