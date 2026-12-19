package view

import (
	"strings"
	"testing"
	"time"

	"github.com/dechristopher/lio/cache"
	"github.com/dechristopher/lio/db"
	"github.com/dechristopher/lio/engine"
	"github.com/dechristopher/lio/store"
	"github.com/dechristopher/lio/sysinfo"
)

// engFixture is a sample whose backends carry every detail the admin console
// shows and this public page must not: addresses, endpoints, buckets, raw
// error strings, and the names of the tables it does not report.
func engFixture() (sysinfo.Runtime, db.Stats, cache.Stats, store.Stats) {
	rt := sysinfo.Runtime{
		Version: "v1.12.5", GoVer: "go1.26.0", Platform: "linux/amd64",
		BootTime: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), Uptime: 3*time.Hour + 4*time.Minute,
		NumCPU: 8, GOMAXPROCS: 4, Goroutines: 120, HeapAlloc: 12 << 20, HeapObjects: 80_000,
		Sys: 64 << 20, NumGC: 30, GCCPUFrac: 0.004, LastPause: 150 * time.Microsecond,
		Rooms: 3, Sockets: 9, MoveLag: 2 * time.Millisecond,
	}
	pg := db.Stats{
		Configured: true, Reachable: true, Latency: time.Millisecond, DatabaseBytes: 50 << 20,
		Err:    "dial tcp db.internal.example:5432: secret-dsn-detail",
		Tables: []db.TableStat{{Name: "sessions", Rows: 999}},
	}
	rd := cache.Stats{Configured: true, Reachable: false, Addr: "redis.internal.example:6379",
		Err: "i/o timeout talking to redis.internal.example"}
	obj := store.Stats{Configured: true, Reachable: true, Latency: 40 * time.Millisecond,
		Endpoint: "s3.internal.example", Bucket: "private-pgn-bucket", Err: "AccessDenied for key"}
	return rt, pg, rd, obj
}

// TestEngShowsNoBackendDetail guards the rule that makes it safe to publish
// this page: it is a whitelist. Whatever the backends report, no address,
// endpoint, bucket, error string, or unreported table reaches the HTML.
func TestEngShowsNoBackendDetail(t *testing.T) {
	rt, pg, rd, obj := engFixture()
	live := EngLiveOf(rt, 159, map[string]int64{"moves": 1217, "positions": 1164, "rooms": 91}, pg, rd, obj)
	m := EngModelOf(rt, live, nil, EngPersonasOf(engine.Personas))

	for name, out := range map[string]string{
		"page":     renderSmoke(t, Eng(PageMeta("Engineering"), m)),
		"fragment": renderSmoke(t, EngLiveFragment(live)),
	} {
		for _, leak := range []string{
			"internal.example", ":5432", ":6379", "secret-dsn", "private-pgn-bucket",
			"AccessDenied", "i/o timeout", "sessions",
		} {
			if strings.Contains(out, leak) {
				t.Errorf("%s leaks %q", name, leak)
			}
		}
	}
}

// TestEngLiveFigures checks the sample reaches the page as the figures it
// names, and each backend lands in the right one of its three states.
func TestEngLiveFigures(t *testing.T) {
	rt, pg, rd, obj := engFixture()
	live := EngLiveOf(rt, 1234, map[string]int64{"moves": 4_127_338}, pg, rd, obj)

	tiles := map[string]string{}
	for _, tile := range live.Tiles {
		tiles[tile.Label] = tile.Value
	}
	for label, want := range map[string]string{
		"Open sockets": "9", "Live rooms": "3", "Games archived": "1,234",
		"Move lag": "2.00ms", "Uptime": "3h 4m",
	} {
		if tiles[label] != want {
			t.Errorf("tile %q = %q, want %q", label, tiles[label], want)
		}
	}

	facts := map[string]string{}
	for _, f := range live.Data {
		facts[f.Label] = f.Value
	}
	if facts["Moves indexed"] != "≈ 4.13M" {
		t.Errorf("moves = %q, want an estimate marked ≈", facts["Moves indexed"])
	}
	// a table with no estimate is a dash, never a zero it did not measure
	if facts["Unique positions"] != "—" {
		t.Errorf("positions = %q, want a dash", facts["Unique positions"])
	}

	states := map[string]string{}
	for _, s := range live.Services {
		states[s.Name] = s.State + "/" + s.Class
	}
	if states["PostgreSQL"] != "online/ok" || states["Redis"] != "unreachable/bad" || states["Object storage"] != "online/ok" {
		t.Errorf("states = %v", states)
	}
	// not configured is its own neutral state, not an outage
	none := EngLiveOf(rt, 0, nil, db.Stats{}, cache.Stats{}, store.Stats{})
	for _, s := range none.Services {
		if s.State != "not configured" || s.Class != "off" {
			t.Errorf("%s unconfigured = %s/%s", s.Name, s.State, s.Class)
		}
	}
	// no moves yet means no lag figure, rather than a "0" that looks measured
	rt.MoveLag = 0
	if v := EngLiveOf(rt, 0, nil, db.Stats{}, cache.Stats{}, store.Stats{}).Tiles[3].Value; v != "—" {
		t.Errorf("lag before any move = %q, want a dash", v)
	}
}

// TestEngPersonasFromEngine reads the ladder straight from the engine's table,
// so the page cannot drift from what the bots actually do.
func TestEngPersonasFromEngine(t *testing.T) {
	ps := EngPersonasOf(engine.Personas)
	if len(ps) != len(engine.Personas) {
		t.Fatalf("got %d rows, want one per persona", len(ps))
	}
	for i, p := range engine.Personas {
		row := ps[i]
		if row.Name != p.Name {
			t.Errorf("row %d = %q, want %q", i, row.Name, p.Name)
		}
		if p.MaxDepth == 0 && row.Depth != "none" {
			t.Errorf("%s depth = %q, want none for an uncapped search", p.Name, row.Depth)
		}
		if p.BlunderRate == 0 && row.Blunder != "none" {
			t.Errorf("%s blunders = %q, want none", p.Name, row.Blunder)
		}
		if p.RandomDeploy != (row.Setup == "random") {
			t.Errorf("%s setup = %q", p.Name, row.Setup)
		}
	}
}

// TestEngModulesSkipMissing lists only modules the binary was built with, each
// at its build version.
func TestEngModulesSkipMissing(t *testing.T) {
	mods := EngModulesOf(map[string]string{
		"github.com/gofiber/fiber/v3": "v3.4.0",
		"github.com/a-h/templ":        "",
	})
	if len(mods) != 1 || mods[0].Name != "Fiber" || mods[0].Version != "v3.4.0" {
		t.Errorf("modules = %+v, want only Fiber at v3.4.0", mods)
	}
	if mods[0].URL != "https://pkg.go.dev/github.com/gofiber/fiber/v3" {
		t.Errorf("url = %q", mods[0].URL)
	}
}

// TestRenderEng covers the page and its live fragment: the poller is wired
// and visibility-gated, and every live element is an out-of-band swap target
// in the fragment but not on the page.
func TestRenderEng(t *testing.T) {
	rt, pg, rd, obj := engFixture()
	live := EngLiveOf(rt, 159, nil, pg, rd, obj)
	m := EngModelOf(rt, live, EngModulesOf(map[string]string{"github.com/gofiber/fiber/v3": "v3.4.0"}),
		EngPersonasOf(engine.Personas))
	page := renderSmoke(t, Eng(PageMeta("Engineering"), m))

	mustContain(t, page, "Under the hood")
	mustContain(t, page, `hx-get="/eng/live"`)
	mustContain(t, page, `hx-swap="none"`)
	mustContain(t, page, "data-poll-visible")
	mustContain(t, page, "Life of a move")
	mustContain(t, page, "v3.4.0")
	mustNotContain(t, page, "hx-swap-oob")

	frag := renderSmoke(t, EngLiveFragment(live))
	for _, id := range []string{"engTiles", "engRuntime", "engData", "engServices"} {
		mustContain(t, page, `id="`+id+`"`)
		mustContain(t, frag, `id="`+id+`"`)
	}
	if n := strings.Count(frag, `hx-swap-oob="true"`); n != 4 {
		t.Errorf("fragment has %d out-of-band targets, want 4", n)
	}
}
