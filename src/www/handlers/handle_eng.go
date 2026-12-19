package handlers

import (
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/dechristopher/lio/cache"
	"github.com/dechristopher/lio/db"
	"github.com/dechristopher/lio/engine"
	"github.com/dechristopher/lio/store"
	"github.com/dechristopher/lio/sysinfo"
	"github.com/dechristopher/lio/view"
)

// The public engineering page at /eng: how the site is built, and what this
// process is doing right now (view/eng.go has the whitelist rule for what it
// may show).
//
// The page polls /eng/live every 10 seconds, and anyone can open it, so every
// viewer reads one shared sample instead of taking their own.
// sysinfo.Sample calls runtime.ReadMemStats, which briefly stops the world, and
// the backend probes are network round trips. One sample per TTL serves every
// open page.

// engRuntimeTTL bounds how often the process is sampled for the page: under
// the 10s poll, so every poll sees a fresh-enough figure.
const engRuntimeTTL = 5 * time.Second

// engBackendTTL bounds how often the database, Redis and object store are
// probed. Their figures move slowly, and the object store probe can take up to
// its 3s timeout.
const engBackendTTL = 30 * time.Second

var engCache struct {
	sync.Mutex
	rtAt   time.Time
	rt     sysinfo.Runtime
	backAt time.Time
	pg     db.Stats
	rd     cache.Stats
	obj    store.Stats
	rows   map[string]int64
}

// engSample returns the shared sample, refreshing whichever part is stale. The
// lock is held across a refresh on purpose: concurrent viewers wait for the one
// probe rather than each starting their own.
func engSample() (sysinfo.Runtime, view.EngLive) {
	engCache.Lock()
	defer engCache.Unlock()

	now := time.Now()
	if now.Sub(engCache.rtAt) > engRuntimeTTL {
		engCache.rt = sysinfo.Sample()
		engCache.rtAt = now
	}
	if now.Sub(engCache.backAt) > engBackendTTL {
		engCache.pg = db.GetStats()
		engCache.rd = cache.GetStats()
		engCache.obj = store.GetStats()
		engCache.rows = db.TableRowEstimates(view.EngTables()...)
		engCache.backAt = now
	}
	rt := engCache.rt
	return rt, view.EngLiveOf(rt, db.TotalGames(), engCache.rows,
		engCache.pg, engCache.rd, engCache.obj)
}

// EngHandler renders the engineering page.
func EngHandler(c fiber.Ctx) error {
	rt, live := engSample()
	m := view.EngModelOf(rt, live,
		view.EngModulesOf(sysinfo.ModuleVersions()),
		view.EngPersonasOf(engine.Personas))
	meta := view.PageMeta("Engineering")
	meta.OGURL += "/eng"
	meta.Description = "How octad.gg is built, and what its server is doing right now."
	return view.Render(c, fiber.StatusOK, view.Eng(meta, m))
}

// EngLiveHandler serves the page's live figures as out-of-band swaps. It is a
// sample of a moving process, so nothing may cache it.
func EngLiveHandler(c fiber.Ctx) error {
	_, live := engSample()
	c.Set(fiber.HeaderCacheControl, "no-store")
	return view.Render(c, fiber.StatusOK, view.EngLiveFragment(live))
}
