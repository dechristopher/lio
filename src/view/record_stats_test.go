package view

import (
	"testing"

	"github.com/dechristopher/lio/db"
)

func rec(games, wins, draws, losses int64) db.Record {
	return db.Record{Games: games, Wins: wins, Draws: draws, Losses: losses}
}

// TestWDLBarRounding covers the win-percentage rounding. Half-up, so a record
// that is genuinely half wins does not read as 49%.
func TestWDLBarRounding(t *testing.T) {
	cases := []struct {
		r    db.Record
		want string
	}{
		{rec(2, 1, 0, 1), "50%"},
		{rec(3, 1, 0, 2), "33%"},
		{rec(3, 2, 0, 1), "67%"},
		{rec(8, 3, 0, 5), "38%"},
		{rec(0, 0, 0, 0), ""}, // no games makes no claim
	}
	for _, c := range cases {
		if got := NewWDLBar(c.r).WinPct; got != c.want {
			t.Errorf("WinPct(%+v) = %q, want %q", c.r, got, c.want)
		}
	}
}

// TestColorSplitsAlwaysBothSeats locks that both seats render once the account
// has played at all — "never played Black" is itself worth seeing, and a missing
// row reads as a rendering bug rather than a fact.
func TestColorSplitsAlwaysBothSeats(t *testing.T) {
	got := NewColorSplits([]db.ColorRecord{
		{AsWhite: true, Record: rec(5, 3, 1, 1)},
	})
	if len(got) != 2 {
		t.Fatalf("got %d rows, want 2", len(got))
	}
	if got[0].Label != "As White" || got[1].Label != "As Black" {
		t.Errorf("labels = %q/%q, want As White/As Black", got[0].Label, got[1].Label)
	}
	if got[1].Games != "0" {
		t.Errorf("unplayed seat games = %q, want 0", got[1].Games)
	}
	// no games at all means no section, not two empty rows
	if n := len(NewColorSplits(nil)); n != 0 {
		t.Errorf("got %d rows for an account with no games, want 0", n)
	}
}

// TestStreakViewIgnoresRunsOfOne locks the "a streak of one is not a streak"
// rule — otherwise everyone who just won a game is told they are on a run.
func TestStreakViewIgnoresRunsOfOne(t *testing.T) {
	if v := NewStreakView(db.Streaks{CurrentLen: 1, CurrentScore: 1, BestWins: 1}); v.Show {
		t.Error("a single game should not render as a streak")
	}
	v := NewStreakView(db.Streaks{CurrentLen: 3, CurrentScore: 0, BestWins: 7})
	if !v.Show {
		t.Fatal("a real streak should render")
	}
	if v.Current != "3 losses" || v.Class != "loss" {
		t.Errorf("current = %q class %q, want 3 losses/loss", v.Current, v.Class)
	}
	if v.Best != "7 wins" {
		t.Errorf("best = %q, want 7 wins", v.Best)
	}
	// a drawn run is tinted neutrally, not as a win or a loss
	if d := NewStreakView(db.Streaks{CurrentLen: 2, CurrentScore: 0.5}); d.Class != "draw" {
		t.Errorf("drawn streak class = %q, want draw", d.Class)
	}
}

// TestSharePercentsTotal100 locks the largest-remainder split. Rounding each
// share independently lets three equal thirds print as 33/33/33 — 99% — and a
// readout showing all three side by side is exactly where that is noticed.
func TestSharePercentsTotal100(t *testing.T) {
	cases := []db.Record{
		rec(3, 1, 1, 1), // the classic 33/33/33 = 99 trap
		rec(6, 1, 1, 4), // 17/17/67 = 101 the other way
		rec(7, 2, 2, 3),
		rec(1, 0, 0, 1),
		rec(100, 58, 8, 34),
		rec(9, 3, 3, 3),
		rec(11, 4, 3, 4),
	}
	for _, c := range cases {
		w, d, l := sharePercents(c)
		if w+d+l != 100 {
			t.Errorf("sharePercents(%+v) = %d/%d/%d, totals %d, want 100",
				c, w, d, l, w+d+l)
		}
		if w < 0 || d < 0 || l < 0 {
			t.Errorf("sharePercents(%+v) produced a negative share", c)
		}
	}
	// no games makes no claim at all
	if w, d, l := sharePercents(rec(0, 0, 0, 0)); w+d+l != 0 {
		t.Errorf("empty record = %d/%d/%d, want zeroes", w, d, l)
	}
}

// TestRecordViewShares locks the record card's figures: three shares that total
// exactly 100, and one score that counts a draw as half a win.
func TestRecordViewShares(t *testing.T) {
	v := NewRecordView(rec(105, 49, 18, 38))
	if v.WinPct != "47%" || v.DrawPct != "17%" || v.LossPct != "36%" {
		t.Errorf("shares = %s/%s/%s, want 47%%/17%%/36%%", v.WinPct, v.DrawPct, v.LossPct)
	}
	// (49 + 9) / 105 = 55.2%
	if v.ScorePct != "55%" {
		t.Errorf("score = %q, want 55%%", v.ScorePct)
	}
	// counts get a thousands separator, like every other count on the page
	if big := NewRecordView(rec(1204, 600, 4, 600)); big.Games != "1,204" {
		t.Errorf("games = %q, want 1,204", big.Games)
	}
	// no games makes no claim at all
	if e := NewRecordView(rec(0, 0, 0, 0)); !e.Empty || e.WinPct != "" || e.ScorePct != "" {
		t.Errorf("empty record = %+v, want Empty and no figures", e)
	}
}

// TestWDLBarLabel is the bar's accessible name, which stands in for the
// picture: every count in words, singular where it must be.
func TestWDLBarLabel(t *testing.T) {
	if got := NewWDLBar(rec(3, 1, 0, 2)).Label(); got != "1 win, 0 draws, 2 losses" {
		t.Errorf("label = %q", got)
	}
}

// TestColorRowsCarryScore checks the seat split reaches the side column's row
// shape with its score and its evidence.
func TestColorRowsCarryScore(t *testing.T) {
	rows := colorRows(NewColorSplits([]db.ColorRecord{
		{AsWhite: true, Record: rec(4, 3, 0, 1)},
		{AsWhite: false, Record: rec(1, 0, 1, 0)},
	}))
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].Name != "As White" || rows[0].Figure != "75%" || rows[0].Sub != "4 games" {
		t.Errorf("white row = %+v", rows[0])
	}
	if rows[1].Figure != "50%" || rows[1].Sub != "1 game" {
		t.Errorf("black row = %+v", rows[1])
	}
}
