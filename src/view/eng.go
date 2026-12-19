package view

import (
	"strconv"
	"time"

	"github.com/a-h/templ"

	"github.com/dechristopher/lio/cache"
	"github.com/dechristopher/lio/db"
	"github.com/dechristopher/lio/engine"
	"github.com/dechristopher/lio/store"
	"github.com/dechristopher/lio/sysinfo"
)

// The public engineering page (/eng): how the site is built, and what this
// process is doing right now. It is for the curious, and anyone can read it.
//
// It shares its samplers with the admin-only /system Instance panel (sysinfo,
// db/cache/store GetStats) but not its view model, and that split is the point.
// The admin panel shows everything, including backend addresses and raw error
// strings. This page is a whitelist: a figure reaches it only by being named in
// this file. It never shows an address, an endpoint, a bucket, an error
// message, or anything about accounts. TestEngShowsNoBackendDetail guards the
// rule.

// EngModel is everything the engineering page renders.
type EngModel struct {
	Version   string // "v1.12.5"
	GoVersion string // "go1.26.0"
	Platform  string // "linux/amd64"
	Live      EngLive
	Modules   []EngModule
	Personas  []EngPersona
}

// EngLive is the part of the page that refreshes itself: /eng/live re-renders
// exactly this, as out-of-band swaps of the same elements.
type EngLive struct {
	Tiles    []EngTile
	Runtime  []EngFact
	Data     []EngFact
	Services []EngService
	// SampledClock is when the process sample was taken, as a short UTC clock.
	SampledClock string
}

// EngTile is one headline figure in the stat strip.
type EngTile struct {
	Value string
	Label string
	Hint  string // the tile's tooltip: what the figure counts, exactly
}

// EngFact is one labelled figure in a card.
type EngFact struct {
	Label string
	Value string
	Hint  string // a quiet second line, empty for none
}

// EngService is one backing service and whether this process can reach it.
type EngService struct {
	Name   string // "PostgreSQL"
	Role   string // what the site uses it for
	State  string // "online" / "unreachable" / "not configured"
	Class  string // ok / bad / off, the state's tint
	Detail string // probe latency and any one-line figure, never an error
}

// EngModule is one dependency, at the version the running binary was built
// with.
type EngModule struct {
	Name    string
	Role    string
	URL     string
	Version string
}

// EngPersona is one rung of the bot ladder, read straight from the engine's
// own persona table so the page cannot drift from what the bots do.
type EngPersona struct {
	Glyph   string
	Name    string
	Depth   string // the search depth cap in plies, "none" for the full engine
	Variety string // "top 3" / "best only"
	Blunder string // "35%" / "none"
	Setup   string // "random" / "scored"
}

// engModuleList is the dependencies the page names, in stack order. A module the
// binary was not built with is left out rather than shown without a version.
var engModuleList = []struct {
	Path, Name, Role string
}{
	{"github.com/dechristopher/octad/v2", "octad", "Rules: move generation, legality, OFEN"},
	{"github.com/gofiber/fiber/v3", "Fiber", "HTTP server"},
	{"github.com/gofiber/contrib/v3/websocket", "Fiber WebSocket", "The realtime socket every page holds"},
	{"github.com/a-h/templ", "templ", "Typed, server-rendered HTML"},
	{"github.com/jackc/pgx/v5", "pgx", "PostgreSQL driver and pool"},
	{"github.com/pressly/goose/v3", "goose", "Schema migrations, run at boot"},
	{"github.com/redis/go-redis/v9", "go-redis", "Redis client"},
	{"github.com/minio/minio-go/v7", "minio-go", "S3-compatible object storage client"},
}

// EngModulesOf resolves the named modules against the binary's build versions.
func EngModulesOf(versions map[string]string) []EngModule {
	out := make([]EngModule, 0, len(engModuleList))
	for _, m := range engModuleList {
		v, ok := versions[m.Path]
		if !ok || v == "" {
			continue
		}
		out = append(out, EngModule{
			Name: m.Name, Role: m.Role, Version: v,
			URL: "https://pkg.go.dev/" + m.Path,
		})
	}
	return out
}

// EngPersonasOf renders the bot ladder's handicaps.
func EngPersonasOf(ps []engine.Persona) []EngPersona {
	out := make([]EngPersona, 0, len(ps))
	for _, p := range ps {
		v := EngPersona{Glyph: p.Glyph, Name: p.Name, Depth: "none", Variety: "best only", Blunder: "none", Setup: "scored"}
		if p.MaxDepth > 0 {
			v.Depth = strconv.Itoa(p.MaxDepth)
		}
		if p.VarietyMoves > 1 {
			v.Variety = "top " + strconv.Itoa(p.VarietyMoves)
		}
		if p.BlunderRate > 0 {
			v.Blunder = strconv.Itoa(int(p.BlunderRate*100+0.5)) + "%"
		}
		if p.RandomDeploy {
			v.Setup = "random"
		}
		out = append(out, v)
	}
	return out
}

// engTables are the tables whose sizes the page reports. Named here, so the
// public page can never be widened to account or moderation tables by a change
// somewhere else.
var engTables = []string{"moves", "positions", "rooms"}

// EngTables is engTables for the handler's estimate read.
func EngTables() []string { return append([]string(nil), engTables...) }

// EngModelOf builds the page.
func EngModelOf(rt sysinfo.Runtime, live EngLive, modules []EngModule, personas []EngPersona) EngModel {
	return EngModel{
		Version:   rt.Version,
		GoVersion: rt.GoVer,
		Platform:  rt.Platform,
		Live:      live,
		Modules:   modules,
		Personas:  personas,
	}
}

// EngLiveOf turns one sample of the process and its backends into the page's
// live figures. games is the exact archived-game count; rows the planner's
// estimates for engTables (nil when there is no database).
func EngLiveOf(rt sysinfo.Runtime, games int64, rows map[string]int64,
	pg db.Stats, rd cache.Stats, obj store.Stats) EngLive {
	sampled := rt.BootTime.Add(rt.Uptime).UTC()
	v := EngLive{
		SampledClock: sampled.Format("15:04:05") + " UTC",
	}

	v.Tiles = []EngTile{
		{Value: count(int64(rt.Sockets)), Label: "Open sockets",
			Hint: "One per open page. A player with two tabs counts twice."},
		{Value: count(int64(rt.Rooms)), Label: "Live rooms",
			Hint: "Matches held in memory right now, waiting or in play."},
		{Value: count(games), Label: "Games archived",
			Hint: "Every finished game, in PostgreSQL."},
		{Value: lagValue(rt.MoveLag), Label: "Move lag",
			Hint: "The server's own time to handle a move, as a moving average. The clocks give it back."},
		{Value: longDuration(rt.Uptime), Label: "Uptime",
			Hint: "Since this process started. A deploy restarts it."},
	}

	v.Runtime = []EngFact{
		{Label: "Goroutines", Value: count(int64(rt.Goroutines))},
		{Label: "CPUs in use", Value: strconv.Itoa(rt.GOMAXPROCS) + " of " + strconv.Itoa(rt.NumCPU),
			Hint: "GOMAXPROCS of the CPUs the machine reports"},
		{Label: "Live heap", Value: bytes(int64(rt.HeapAlloc)),
			Hint: count(int64(rt.HeapObjects)) + " objects"},
		{Label: "Memory from the OS", Value: bytes(int64(rt.Sys))},
		{Label: "Garbage collections", Value: count(int64(rt.NumGC)),
			Hint: percent(rt.GCCPUFrac) + " of CPU time since boot"},
		{Label: "Last GC pause", Value: lastPause(rt)},
	}

	v.Data = engDataFacts(games, rows, pg)
	v.Services = []EngService{postgresService(pg), redisService(rd), objectService(obj)}
	return v
}

// engDataFacts is the archive's size. Without a reachable database every figure is
// a dash, and the card says why in its own note.
func engDataFacts(games int64, rows map[string]int64, pg db.Stats) []EngFact {
	est := func(name string) string {
		n, ok := rows[name]
		if !ok {
			return "—"
		}
		return "≈ " + count(n)
	}
	size := "—"
	if pg.Reachable && pg.DatabaseBytes > 0 {
		size = bytes(pg.DatabaseBytes)
	}
	return []EngFact{
		{Label: "Database size", Value: size},
		{Label: "Games", Value: separated(games), Hint: "exact, counted as each game is archived"},
		{Label: "Moves indexed", Value: est("moves"), Hint: "one row per ply, packed to 16 bits"},
		{Label: "Unique positions", Value: est("positions"), Hint: "deduplicated by position hash"},
		{Label: "Rooms", Value: est("rooms"), Hint: "one per match, with its score"},
	}
}

// lagValue renders the move lag, which is zero until the first move is played.
func lagValue(d time.Duration) string {
	if d <= 0 {
		return "—"
	}
	return shortDuration(d)
}

// lastPause renders the latest stop-the-world pause, or says there has not been
// a collection yet.
func lastPause(rt sysinfo.Runtime) string {
	if rt.NumGC == 0 {
		return "none yet"
	}
	return shortDuration(rt.LastPause)
}

// serviceState maps a backend's probe to one of the three states. Not
// configured is not an outage: local development routinely runs without one or
// more of these, so it gets its own neutral tint.
func serviceState(configured, reachable bool) (state, class string) {
	switch {
	case !configured:
		return "not configured", "off"
	case !reachable:
		return "unreachable", "bad"
	default:
		return "online", "ok"
	}
}

func postgresService(s db.Stats) EngService {
	v := EngService{Name: "PostgreSQL", Role: "Games archive and the move and position index"}
	v.State, v.Class = serviceState(s.Configured, s.Reachable)
	if s.Reachable {
		v.Detail = shortDuration(s.Latency) + " ping"
	}
	return v
}

func redisService(s cache.Stats) EngService {
	v := EngService{Name: "Redis", Role: "Snapshots of live rooms, so games survive a deploy"}
	v.State, v.Class = serviceState(s.Configured, s.Reachable)
	if s.Reachable {
		v.Detail = shortDuration(s.Latency) + " ping · " +
			plural(s.RoomSnapshots, "room snapshot", "room snapshots")
	}
	return v
}

func objectService(s store.Stats) EngService {
	v := EngService{Name: "Object storage", Role: "The PGN file of every finished game"}
	v.State, v.Class = serviceState(s.Configured, s.Reachable)
	if s.Reachable {
		v.Detail = shortDuration(s.Latency) + " probe"
	}
	return v
}

// engOOB marks an element as an htmx out-of-band swap target, but only in the
// /eng/live response. The full page renders the same components without it.
func engOOB(oob bool) templ.Attributes {
	if !oob {
		return templ.Attributes{}
	}
	return templ.Attributes{"hx-swap-oob": "true"}
}
