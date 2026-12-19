package view

import (
	"sort"
	"strconv"

	"github.com/dechristopher/lio/db"
)

// Record analytics for the player page: the win/draw/loss mark, the seat split,
// streaks, and the one row shape every side-column card renders through.
//
// Every proportional mark here is a win/draw/loss split, which is *semantic* —
// so unlike the rating curve these do wear the --win/--draw/--loss tokens the
// clocks and archive already use. Those three are deliberately not retinted by
// the board theme, so a result reads the same colour everywhere on the site.

// WDLBar is a win/draw/loss split rendered as three proportional widths. The
// segments are laid out by CSS flex-grow rather than percentages so they always
// total exactly the track width — percentage rounding leaves a sliver of
// background at the end of a bar, which reads as a fourth category.
type WDLBar struct {
	Wins   int64
	Draws  int64
	Losses int64
	Games  int64
	// WinPct is the share of games won ("48%"), rounded half up for display.
	WinPct string
}

// NewWDLBar builds a proportional bar from a record.
func NewWDLBar(r db.Record) WDLBar {
	b := WDLBar{Wins: r.Wins, Draws: r.Draws, Losses: r.Losses, Games: r.Games}
	if r.Games > 0 {
		b.WinPct = strconv.FormatInt((r.Wins*100+r.Games/2)/r.Games, 10) + "%"
	}
	return b
}

// Grow renders a segment's flex-grow value. Zero-count segments collapse
// entirely rather than rendering a hairline that suggests a result that never
// happened.
func (b WDLBar) Grow(n int64) string { return strconv.FormatInt(n, 10) }

// Label is the bar's accessible name: the three counts in words. The bar itself
// is a picture of them, so this is what a screen reader hears in its place.
func (b WDLBar) Label() string {
	return plural(b.Wins, "win", "wins") + ", " +
		plural(b.Draws, "draw", "draws") + ", " +
		plural(b.Losses, "loss", "losses")
}

// ColorSplitView is the account's record in one seat, with its bar.
type ColorSplitView struct {
	Label string // "As White" / "As Black"
	RecordView
	Bar WDLBar
}

// NewColorSplits renders the seat split. Both seats always render once the
// account has any games: "you have never played Black" is itself worth seeing,
// and a missing row would read as a rendering bug rather than a fact.
func NewColorSplits(rows []db.ColorRecord) []ColorSplitView {
	seen := map[bool]db.Record{}
	for _, r := range rows {
		seen[r.AsWhite] = r.Record
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]ColorSplitView, 0, 2)
	for _, white := range []bool{true, false} {
		label := "As Black"
		if white {
			label = "As White"
		}
		rec := seen[white]
		out = append(out, ColorSplitView{
			Label:      label,
			RecordView: NewRecordView(rec),
			Bar:        NewWDLBar(rec),
		})
	}
	return out
}

// sharePercents splits a record into whole win/draw/loss percentages that total
// exactly 100.
//
// Largest remainder, not independent rounding: rounding each share on its own
// lets 1/3-1/3-1/3 print as 33/33/33 (99) and 1/6-1/6-4/6 as 17/17/67 (101).
// The record card prints all three side by side, which is exactly where that
// missing or extra point gets noticed.
func sharePercents(r db.Record) (win, draw, loss int) {
	if r.Games == 0 {
		return 0, 0, 0
	}
	counts := [3]int64{r.Wins, r.Draws, r.Losses}
	var out [3]int
	var assigned int
	// floor each share, remembering the fractional part left behind
	type rem struct {
		idx  int
		frac int64
	}
	var rems []rem
	for i, c := range counts {
		scaled := c * 100
		out[i] = int(scaled / r.Games)
		assigned += out[i]
		rems = append(rems, rem{i, scaled % r.Games})
	}
	// hand the leftover points to the biggest remainders, ties going to the
	// earlier category so the result is deterministic
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].frac > rems[b].frac })
	for i := 0; assigned < 100; i++ {
		out[rems[i%len(rems)].idx]++
		assigned++
	}
	return out[0], out[1], out[2]
}

// RailRow is one line of a side-column card: a name, the win/draw/loss shape
// behind it, and a single figure.
//
// Every card in the side column (the seat split, setups, the bot ladder, and
// rivals) renders through this one shape. They used to be four layouts with
// four column grids and three different figures (a scoring rate, a percentage,
// and a match score), which is a large part of why the old page read as a wall
// of numbers. One shape means a reader learns the row once.
type RailRow struct {
	Name string
	// Title is a player's title code (rivals only); Glyph a bot persona's piece
	// (ladder only). Both render beside the name.
	Title string
	Glyph string
	// URL makes the name a link (rivals: the opponent's own page).
	URL string
	// Sub is the evidence behind the figure, "35 games", in the subdued line
	// under the name. A score says how well; this says how much to trust it.
	Sub string
	Bar WDLBar
	// Figure is the row's one number, the score share ("55%"). Empty renders
	// a dash: a row with too few games to judge still shows, but makes no claim.
	Figure string
	// Dim fades the row in place (a bot never played), so the shape of the
	// list stays visible without the row competing with the ones that count.
	Dim bool
	// Beaten marks a bot rung the account has taken at least one game from.
	Beaten bool
}

// scoreTitle explains the figure every RailRow ends in. One sentence, carried
// on hover, rather than a footnote on every card.
const scoreTitle = "Score: wins plus half of draws, as a share of games"

// colorRows renders the seat split as rows.
func colorRows(cs []ColorSplitView) []RailRow {
	out := make([]RailRow, 0, len(cs))
	for _, c := range cs {
		out = append(out, RailRow{
			Name:   c.Label,
			Sub:    pluralGames(int(c.Bar.Games)),
			Bar:    c.Bar,
			Figure: c.ScorePct,
		})
	}
	return out
}

// StreakView is the current and best-streak summary in the record card.
type StreakView struct {
	Current string // "3 wins" / "2 losses"
	Class   string // win / draw / loss tint for the current run
	Best    string // "7 wins"
	Show    bool
}

// NewStreakView phrases the streak figures. A streak of one is not a streak, so
// the current run only renders from two games up — otherwise every player who
// just won a game is told they are "on a 1-game streak".
func NewStreakView(s db.Streaks) StreakView {
	v := StreakView{}
	if s.BestWins > 1 {
		v.Best = plural(int64(s.BestWins), "win", "wins")
		v.Show = true
	}
	if s.CurrentLen > 1 {
		switch s.CurrentScore {
		case 1:
			v.Current, v.Class = plural(int64(s.CurrentLen), "win", "wins"), "win"
		case 0:
			v.Current, v.Class = plural(int64(s.CurrentLen), "loss", "losses"), "loss"
		default:
			v.Current, v.Class = plural(int64(s.CurrentLen), "draw", "draws"), "draw"
		}
		v.Show = true
	}
	return v
}

// heatLevel is the density class for an activity cell. A helper rather than
// string concatenation in the template so the level can never render as an
// unstyled class name the stylesheet does not define.
func heatLevel(level int) string {
	if level < 0 {
		level = 0
	}
	if level > activityLevels {
		level = activityLevels
	}
	return "l" + strconv.Itoa(level)
}

// RatingDelta renders a rated game's rating change and its tint. Nil (an unrated
// game, or one archived before deltas were recorded) renders nothing rather than
// a zero, which would claim the rating held steady when in fact it was never
// touched.
func RatingDelta(d *int) (string, string) {
	if d == nil {
		return "", ""
	}
	switch {
	case *d > 0:
		return "+" + strconv.Itoa(*d), "win"
	case *d < 0:
		// U+2212 minus, not a hyphen: it aligns with the digits in the
		// tabular figures the row is set in
		return "\u2212" + strconv.Itoa(-*d), "loss"
	}
	return "±0", "draw"
}
