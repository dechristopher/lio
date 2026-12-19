package view

import (
	"strconv"
	"time"

	"github.com/dechristopher/lio/db"
	"github.com/dechristopher/lio/engine"
)

// Activity & social (arch/PROFILE_STATS.md): the year heatmap, the accounts
// played most, and the bot ladder as a progression.

// activityWeeks is how many columns the heatmap spans — a year plus the partial
// week at each end.
const activityWeeks = 53

// monthLabelGap is the minimum number of columns between two month labels. A
// three-letter label is wider than one 0.72rem cell, so closer than this they
// collide.
const monthLabelGap = 3

// activityLevels is the number of density steps above zero. Four is enough to
// read "a bit / some / a lot / a great deal" without asking anyone to
// distinguish shades that differ by a few percent.
const activityLevels = 4

// ActivityDayView is one cell of the heatmap.
//
// It carries one ramp: how much was played. A second, win-rate colouring used
// to ship on every cell behind a toggle. It was cut in the 2026-12 redesign:
// how well someone played on a given Tuesday is the least actionable figure the
// page had, and the toggle was one more control on a page with too many.
type ActivityDayView struct {
	// Level is 0 (no games) to activityLevels — a sequential ramp in one hue.
	Level int
	// Future marks a cell after today. The calendar starts on a week boundary,
	// so the final column usually runs past the current day; those cells render
	// as holes rather than as zero-activity days the account never had.
	Future bool
	// Label is the accessible/native description, which the custom tooltip
	// also shows.
	Label string
}

// ActivityWeekView is one column: seven days, Sunday first.
type ActivityWeekView struct {
	Days [7]ActivityDayView
}

// ActivityMonthView is a month label above the grid, positioned by the column
// its first week falls in.
type ActivityMonthView struct {
	Name string
	// Col is the 1-based grid column, used directly as a grid-column-start so
	// the label sits over the week the month begins in.
	Col string
}

// ActivityView is the heatmap plus its summary.
type ActivityView struct {
	Weeks  []ActivityWeekView
	Months []ActivityMonthView
	// Total / Days summarise the window: how many games, across how many days
	// the account actually played.
	Total string
	Days  string
	Show  bool
}

// NewActivityView lays a year of per-day counts onto a week grid.
//
// The calendar is built from `now` backwards to the Sunday on or before a year
// ago, so every column is a whole week and the weekday rows line up. Days with
// no games are absent from the query, which is the point: the grid is dense and
// the data is sparse, so the view fills the calendar rather than the database
// storing a row per empty day.
func NewActivityView(days []db.ActivityDay, now time.Time) ActivityView {
	var v ActivityView
	if len(days) == 0 {
		return v
	}
	v.Show = true

	byDay := make(map[string]int64, len(days))
	var total, busiest int64
	for _, d := range days {
		byDay[dayKey(d.Day)] = d.Games
		total += d.Games
		if d.Games > busiest {
			busiest = d.Games
		}
	}
	v.Total = plural(total, "game", "games")
	v.Days = plural(int64(len(days)), "day", "days")

	today := now.UTC().Truncate(24 * time.Hour)
	// walk back to the Sunday that starts the first column
	start := today.AddDate(0, 0, -(activityWeeks-1)*7)
	start = start.AddDate(0, 0, -int(start.Weekday()))

	lastMonth, lastLabelCol := "", -99
	for w := 0; w < activityWeeks; w++ {
		var week ActivityWeekView
		for d := 0; d < 7; d++ {
			date := start.AddDate(0, 0, w*7+d)
			cell := ActivityDayView{Future: date.After(today)}
			if !cell.Future {
				games := byDay[dayKey(date)]
				cell.Level = densityLevel(games, busiest)
				cell.Label = activityLabel(games, date)
			}
			week.Days[d] = cell
		}
		v.Weeks = append(v.Weeks, week)

		// A month label goes over the column its first week falls in, but only
		// if there is room: a three-letter label is wider than one cell, so two
		// labels a column apart overlap into "JulAug". The year almost always
		// opens mid-month, and that stub month is the usual culprit.
		if m := start.AddDate(0, 0, w*7).Format("Jan"); m != lastMonth {
			if w-lastLabelCol >= monthLabelGap {
				v.Months = append(v.Months, ActivityMonthView{
					Name: m, Col: strconv.Itoa(w + 1),
				})
				lastLabelCol = w
			}
			lastMonth = m
		}
	}
	return v
}

// densityLevel buckets a day's game count into the ramp. Buckets are relative to
// the account's own busiest day, so a heatmap reads the same whether someone
// plays two games a week or forty — an absolute scale would render a casual
// player's whole year as the faintest step.
func densityLevel(games, busiest int64) int {
	if games <= 0 {
		return 0
	}
	if busiest <= 1 {
		return activityLevels
	}
	lvl := int((games*int64(activityLevels) + busiest - 1) / busiest)
	if lvl < 1 {
		lvl = 1
	}
	if lvl > activityLevels {
		lvl = activityLevels
	}
	return lvl
}

// activityLabel is a cell's hover text. A day with no games still gets one, so
// pointing anywhere on the grid answers rather than staying silent.
func activityLabel(games int64, date time.Time) string {
	when := date.Format("2 Jan 2006")
	if games == 0 {
		return "No games on " + when
	}
	return plural(games, "game", "games") + " on " + when
}

// dayKey is the UTC calendar-day key both sides of the lookup agree on.
func dayKey(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// OpponentView is one entry of the rivals list: an account this one has played
// most, with the record between them.
type OpponentView struct {
	Username string
	Title    string
	URL      string
	RecordView
}

// NewOpponents renders the most-played opponents.
func NewOpponents(rows []db.OpponentRecord) []OpponentView {
	out := make([]OpponentView, 0, len(rows))
	for _, r := range rows {
		out = append(out, OpponentView{
			Username:   r.Username,
			Title:      r.TitleCode,
			URL:        "/@/" + r.Username,
			RecordView: NewRecordView(r.Record),
		})
	}
	return out
}

// rivalRows renders the rivals list as rows.
func rivalRows(os []OpponentView) []RailRow {
	out := make([]RailRow, 0, len(os))
	for _, o := range os {
		out = append(out, RailRow{
			Name:   o.Username,
			Title:  o.Title,
			URL:    o.URL,
			Sub:    pluralGames(int(o.Bar.Games)),
			Bar:    o.Bar,
			Figure: o.ScorePct,
		})
	}
	return out
}

// BotRungView is one step of the bot ladder.
type BotRungView struct {
	// Key is the persona's form value, what a "play this bot" button posts.
	Key   string
	Name  string
	Glyph string
	RecordView
	// Beaten marks a rung the account has won at least one game on. The ladder
	// is a progression, so "have I ever taken one off this bot" is the question
	// it answers — not a win rate, which the score already gives.
	Beaten bool
	Played bool
}

// NewBotLadder renders every persona in ladder order, weakest first, whether or
// not the account has met it.
//
// Unplayed rungs render too: the ladder is the shape of the climb, and a gap in
// it is information ("you have never faced the Rook"). A list of only the bots
// already played cannot show what is left.
func NewBotLadder(bots []BotRecordView) []BotRungView {
	byName := make(map[string]BotRecordView, len(bots))
	for _, b := range bots {
		byName[b.Persona] = b
	}
	out := make([]BotRungView, 0, len(engine.Personas))
	for _, p := range engine.Personas {
		rung := BotRungView{Key: p.Key, Name: p.Name, Glyph: p.Glyph}
		if b, ok := byName[p.Name]; ok {
			// rebuilt from the raw counts the bar carries, so the score and
			// the bar beside it cannot come from two different tallies
			rung.RecordView = NewRecordView(db.Record{
				Games: b.Bar.Games, Wins: b.Bar.Wins,
				Draws: b.Bar.Draws, Losses: b.Bar.Losses,
			})
			rung.Played = b.Bar.Games > 0
			rung.Beaten = b.Bar.Wins > 0
		}
		out = append(out, rung)
	}
	return out
}

// NextRung is the climb's next step: the weakest persona the account has not
// beaten yet. False when every rung has been beaten, which the card then says.
func NextRung(ladder []BotRungView) (BotRungView, bool) {
	for _, r := range ladder {
		if !r.Beaten {
			return r, true
		}
	}
	return BotRungView{}, false
}

// BeatenCount is how many rungs have been beaten, for the card's summary.
func BeatenCount(ladder []BotRungView) int {
	n := 0
	for _, r := range ladder {
		if r.Beaten {
			n++
		}
	}
	return n
}

// LadderPlayed reports whether the account has played any bot at all.
func LadderPlayed(ladder []BotRungView) bool {
	for _, r := range ladder {
		if r.Played {
			return true
		}
	}
	return false
}

// ladderRows renders the bot ladder as rows.
func ladderRows(ladder []BotRungView) []RailRow {
	out := make([]RailRow, 0, len(ladder))
	for _, r := range ladder {
		row := RailRow{
			Name:   r.Name,
			Glyph:  r.Glyph,
			Bar:    r.Bar,
			Figure: r.ScorePct,
			Beaten: r.Beaten,
			Dim:    !r.Played,
			Sub:    "Not played yet",
		}
		if r.Played {
			row.Sub = pluralGames(int(r.Bar.Games))
		}
		out = append(out, row)
	}
	return out
}
