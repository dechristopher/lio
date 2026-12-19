package view

import (
	"testing"
	"time"

	"github.com/dechristopher/lio/db"
)

var actNow = time.Date(2026, 7, 26, 15, 0, 0, 0, time.UTC)

func act(daysAgo int, games int64) db.ActivityDay {
	return db.ActivityDay{
		Day:    actNow.AddDate(0, 0, -daysAgo).Truncate(24 * time.Hour),
		Record: db.Record{Games: games, Wins: games},
	}
}

// TestActivityGridShape locks the calendar geometry: whole weeks, seven rows,
// and no cell before the window or after today.
func TestActivityGridShape(t *testing.T) {
	v := NewActivityView([]db.ActivityDay{act(0, 3), act(40, 1)}, actNow)
	if !v.Show {
		t.Fatal("view should render with games present")
	}
	if len(v.Weeks) != activityWeeks {
		t.Fatalf("got %d weeks, want %d", len(v.Weeks), activityWeeks)
	}
	// the grid starts on a Sunday, so weekday rows line up down every column
	var future, past int
	for _, w := range v.Weeks {
		for _, d := range w.Days {
			if d.Future {
				future++
			} else {
				past++
			}
		}
	}
	if past+future != activityWeeks*7 {
		t.Errorf("cells = %d, want %d", past+future, activityWeeks*7)
	}
	// today is a Sunday-start week's second day, so some of the final column is
	// still ahead — but never a whole week of it
	if future >= 7 {
		t.Errorf("%d future cells, want fewer than a full week", future)
	}
	if len(v.Months) == 0 {
		t.Error("expected month labels")
	}
}

// TestActivityLevelsRelative locks that density is scaled to the account's own
// busiest day. An absolute scale would render a casual player's entire year at
// the faintest step.
func TestActivityLevelsRelative(t *testing.T) {
	// a light player: two games is their maximum, and it should reach the top
	light := NewActivityView([]db.ActivityDay{act(1, 1), act(2, 2)}, actNow)
	if got := levelOn(light, actNow.AddDate(0, 0, -2)); got != activityLevels {
		t.Errorf("busiest day of a light player = level %d, want %d", got, activityLevels)
	}
	// a heavy player: the same two games is now near the bottom
	heavy := NewActivityView([]db.ActivityDay{act(1, 40), act(2, 2)}, actNow)
	if got := levelOn(heavy, actNow.AddDate(0, 0, -2)); got != 1 {
		t.Errorf("2 games against a 40-game peak = level %d, want 1", got)
	}
	// and a day with no games is always level 0
	if got := levelOn(heavy, actNow.AddDate(0, 0, -3)); got != 0 {
		t.Errorf("empty day = level %d, want 0", got)
	}
}

// TestActivityEmpty confirms an account with no games in the window claims
// nothing at all rather than rendering a blank year.
func TestActivityEmpty(t *testing.T) {
	if v := NewActivityView(nil, actNow); v.Show || len(v.Weeks) != 0 {
		t.Errorf("empty activity rendered %d weeks (show=%v)", len(v.Weeks), v.Show)
	}
}

// TestBotLadderShowsEveryRung locks that the ladder is a progression, not a
// list of what happened to be played: a bot never faced still occupies its rung.
func TestBotLadderShowsEveryRung(t *testing.T) {
	ladder := NewBotLadder([]BotRecordView{
		{Persona: "Pawn", Glyph: "P", Bar: NewWDLBar(db.Record{Games: 4, Wins: 3, Losses: 1})},
	})
	if len(ladder) < 5 {
		t.Fatalf("ladder has %d rungs, want every persona", len(ladder))
	}
	if ladder[0].Name != "Pawn" {
		t.Errorf("ladder starts at %q, want the weakest persona first", ladder[0].Name)
	}
	if !ladder[0].Played || !ladder[0].Beaten || ladder[0].ScorePct != "75%" {
		t.Errorf("played rung = played:%v beaten:%v score:%q",
			ladder[0].Played, ladder[0].Beaten, ladder[0].ScorePct)
	}
	// every other rung is unplayed but still present
	for _, r := range ladder[1:] {
		if r.Played || r.Beaten {
			t.Errorf("rung %q reported as played", r.Name)
		}
		if r.ScorePct != "" {
			t.Errorf("unplayed rung %q claims %q", r.Name, r.ScorePct)
		}
	}
}

// TestBotLadderBeatenNeedsAWin separates "played it" from "beat it" — the
// ladder's actual question.
func TestBotLadderBeatenNeedsAWin(t *testing.T) {
	ladder := NewBotLadder([]BotRecordView{
		{Persona: "Queen", Bar: NewWDLBar(db.Record{Games: 6, Draws: 1, Losses: 5})},
	})
	var queen BotRungView
	for _, r := range ladder {
		if r.Name == "Queen" {
			queen = r
		}
	}
	if !queen.Played {
		t.Error("six games is played")
	}
	if queen.Beaten {
		t.Error("no wins is not beaten")
	}
	// half a point from six games
	if queen.ScorePct != "8%" {
		t.Errorf("score = %q, want 8%% (one draw of six)", queen.ScorePct)
	}
}

// TestNextRung locks the ladder's call to action: the weakest persona not yet
// beaten, which is not the same as the weakest one not yet played. A rung
// played and lost is still the next step.
func TestNextRung(t *testing.T) {
	ladder := NewBotLadder([]BotRecordView{
		{Persona: "Pawn", Bar: NewWDLBar(db.Record{Games: 2, Wins: 1, Losses: 1})},
		{Persona: "Knight", Bar: NewWDLBar(db.Record{Games: 3, Losses: 3})},
	})
	next, ok := NextRung(ladder)
	if !ok || next.Name != "Knight" {
		t.Errorf("next = %q (%v), want Knight: played, never beaten", next.Name, ok)
	}
	if next.Key == "" {
		t.Error("the next rung must carry the persona key the play button posts")
	}
	if n := BeatenCount(ladder); n != 1 {
		t.Errorf("beaten = %d, want 1", n)
	}

	var all []BotRecordView
	for _, r := range ladder {
		all = append(all, BotRecordView{Persona: r.Name, Bar: NewWDLBar(db.Record{Games: 1, Wins: 1})})
	}
	if _, ok := NextRung(NewBotLadder(all)); ok {
		t.Error("a ladder beaten end to end has no next rung")
	}
}

// TestLadderPlayed decides between the ladder and its one-line empty state.
func TestLadderPlayed(t *testing.T) {
	if LadderPlayed(NewBotLadder(nil)) {
		t.Error("an account that never met a bot has not played the ladder")
	}
	if !LadderPlayed(NewBotLadder([]BotRecordView{
		{Persona: "Rook", Bar: NewWDLBar(db.Record{Games: 1, Losses: 1})},
	})) {
		t.Error("one lost game is enough to show the ladder")
	}
}

// levelOn finds the rendered level for a given date.
func levelOn(v ActivityView, date time.Time) int {
	want := activityLabelDate(date)
	for _, w := range v.Weeks {
		for _, d := range w.Days {
			if !d.Future && dateOfLabel(d.Label) == want {
				return d.Level
			}
		}
	}
	return -1
}

func activityLabelDate(t time.Time) string { return t.UTC().Format("2 Jan 2006") }

func dateOfLabel(label string) string {
	// labels end with "on <date>"; everything after the last " on " is the date
	for i := len(label) - 1; i >= 3; i-- {
		if label[i-3:i+1] == " on " {
			return label[i+1:]
		}
	}
	return ""
}
