// Player page interactions: the page's age and auto-refresh, switching which
// time control's rating curve is shown, the curve's hover readout, the
// activity heatmap's scroll and tooltip, and the follow control.
//
// The chart itself is server-rendered inline SVG — this file never draws it.
// The server also marks one panel active, so the section is complete and
// readable with JavaScript off; everything here is enhancement on top of markup
// that already works.
(function () {
  "use strict";

  // --- refresh -------------------------------------------------------------
  //
  // The page is a snapshot of a history that keeps moving, so it reports its own
  // age and renews itself. A full reload rather than a partial swap: every
  // section here is server-rendered, so re-fetching one would mean re-running
  // every listener in this file against replaced nodes — and browsers restore
  // scroll position on reload, which is the only thing a swap would have saved.
  (function () {
    const row = document.querySelector("[data-refresh-row]");
    if (!row) return;
    const label = row.querySelector("[data-refresh-label]");
    const btn = row.querySelector("[data-refresh]");
    const rendered = Number(row.dataset.rendered);
    if (!label || !btn || !rendered) return;

    const REFRESH_MS = 10 * 60 * 1000;

    function reload() {
      btn.classList.add("is-busy");
      window.location.reload();
    }

    function age() {
      const mins = Math.floor((Date.now() - rendered) / 60000);
      if (mins < 1) return "Updated just now";
      if (mins < 60) return "Updated " + mins + "m ago";
      const hrs = Math.floor(mins / 60);
      if (hrs < 24) return "Updated " + hrs + "h ago";
      return "Updated " + Math.floor(hrs / 24) + "d ago";
    }
    function tick() {
      label.textContent = age();
    }
    tick();
    setInterval(tick, 15000);

    btn.addEventListener("click", reload);

    // Only refresh a page someone can see. A background tab reloading on a timer
    // burns a request and a database read for nobody; it is marked stale instead
    // and renews the moment it is looked at again.
    let due = false;
    setInterval(function () {
      if (document.hidden) {
        due = true;
        return;
      }
      reload();
    }, REFRESH_MS);
    document.addEventListener("visibilitychange", function () {
      if (due && !document.hidden) reload();
    });
  })();

  // --- rating history ------------------------------------------------------
  //
  // Its own scope, like every other block here: an account with no rated games
  // renders the section as a placeholder with no panels, and when these bailouts
  // sat at the top level of the file they returned out of *everything* below —
  // taking the activity heatmap with them.
  (function () {
    const section = document.getElementById("ratingHistory");
    if (!section) return;

    const panels = Array.from(section.querySelectorAll("[data-chart-panel]"));
    if (!panels.length) return;

    // The rating tiles are the selector, so a player's categories and their
    // charts are one list rather than two that can drift. The server renders
    // the active tile and panel already; this only moves them.
    const tabs = Array.from(section.querySelectorAll("[data-chart-tab]"));

    function activate(category) {
      panels.forEach(function (p) {
        p.classList.toggle("is-active", p.dataset.chartPanel === category);
      });
      tabs.forEach(function (t) {
        const on = t.dataset.chartTab === category;
        t.classList.toggle("is-active", on);
        t.setAttribute("aria-pressed", on ? "true" : "false");
      });
    }

    tabs.forEach(function (t) {
      t.addEventListener("click", function () {
        activate(t.dataset.chartTab);
      });
    });

    // --- hover readout ------------------------------------------------------
    //
    // The tooltip is a convenience, never the only way to read a value: the plot
    // direct-labels its endpoint and peak, the axis carries the rest, and each
    // panel ships a visually-hidden table of every point.
    panels.forEach(function (panel) {
      const plot = panel.querySelector("[data-chart-hover]");
      if (!plot) return;
      const svg = plot.querySelector("svg");
      const tip = plot.querySelector(".chart-tip");
      const cross = plot.querySelector(".chart-crosshair");
      const focus = plot.querySelector(".chart-focus");
      const data = readPoints(panel.dataset.chartPanel);
      if (!svg || !tip || !cross || !focus || data.length < 2) return;

      const box = svg.viewBox.baseVal;

      function nearest(clientX) {
        const rect = svg.getBoundingClientRect();
        if (!rect.width) return null;
        // client px -> SVG user units, the space the server emitted coordinates in
        const ux = ((clientX - rect.left) / rect.width) * box.width + box.x;
        let best = data[0];
        let bestDist = Infinity;
        for (const d of data) {
          const dist = Math.abs(d.x - ux);
          if (dist < bestDist) {
            bestDist = dist;
            best = d;
          }
        }
        return best;
      }

      // A touch reading is *pinned*: it survives the pointerleave that fires the
      // instant a tap ends, which is what made a tapped point flash and vanish.
      // A mouse reading tracks the cursor and clears when it leaves, as before.
      let pinned = false;

      function show(ev) {
        const d = nearest(ev.clientX);
        if (!d) return;
        const rect = svg.getBoundingClientRect();
        const px = ((d.x - box.x) / box.width) * rect.width;
        const py = ((d.y - box.y) / box.height) * rect.height;

        cross.setAttribute("x1", d.x);
        cross.setAttribute("x2", d.x);
        focus.setAttribute("cx", d.x);
        focus.setAttribute("cy", d.y);

        tip.innerHTML = "";
        const rating = document.createElement("span");
        rating.className = "chart-tip-rating";
        rating.textContent = d.rating + (d.provisional ? "?" : "");
        const when = document.createElement("span");
        when.className = "chart-tip-when";
        when.textContent = " " + d.when;
        tip.appendChild(rating);
        tip.appendChild(when);

        tip.style.left = px + "px";
        tip.style.top = py + "px";
        tip.hidden = false;
        plot.classList.add("is-hovering");
      }

      function hide() {
        pinned = false;
        tip.hidden = true;
        plot.classList.remove("is-hovering");
      }

      const isTouch = (ev) => ev.pointerType === "touch" || ev.pointerType === "pen";

      plot.addEventListener("pointerdown", function (ev) {
        pinned = isTouch(ev);
        show(ev);
      });
      plot.addEventListener("pointermove", function (ev) {
        // a touch drag scrubs along the curve; a mouse move just tracks
        if (!isTouch(ev) || ev.buttons || pinned) show(ev);
      });
      plot.addEventListener("pointerleave", function () {
        if (!pinned) hide();
      });
      plot.addEventListener("pointercancel", hide);

      // iOS treats a long press on an element as a selection/callout gesture,
      // which tore the readout away mid-read. The CSS kills the callout and the
      // selection; this kills the menu for the mouse case too.
      plot.addEventListener("contextmenu", function (ev) {
        ev.preventDefault();
      });

      // A pinned reading is dismissed by tapping anywhere else — the same gesture
      // that dismisses every other transient thing on the page. Capture phase so
      // it still fires when the tap lands on some other interactive element.
      document.addEventListener(
        "pointerdown",
        function (ev) {
          if (pinned && !plot.contains(ev.target)) hide();
        },
        true,
      );
      // scrolling away from a pinned point should not leave it stranded on screen
      window.addEventListener("scroll", function () {
        if (pinned) hide();
      }, { passive: true });
    });
  })();

  // --- activity heatmap ----------------------------------------------------
  (function () {
    const box = document.querySelector(".heatmap-scroll");
    const map = document.querySelector("[data-heatmap]");
    if (!box || !map) return;

    // The grid is a year wide. On a wide card it stretches to fill; on a phone
    // it overflows and this box scrolls. Start it at the *recent* end — left as
    // it lands it opens on last summer, and someone checking "have I played
    // this week" would have to discover a horizontal scroll to find out.
    //
    // Past days are then a scroll back to the left, and once someone has made
    // that scroll it is theirs to keep: `moved` stops the resize handler from
    // yanking them back to today on a rotation or a URL-bar collapse.
    //
    // It is *recomputed* from the box on every scroll rather than flagged around
    // our own writes, which makes it immune to the order these fire in during a
    // resize: it only ever asks "is this box away from its recent edge right
    // now". A wide enough card has no scroll range at all, and at max 0 there is
    // nowhere to be but the edge — a rotation into landscape must not read as
    // the reader scrolling away, or rotating back would strand them on last
    // summer.
    let moved = false;
    const toEnd = () => {
      if (moved) return;
      const max = box.scrollWidth - box.clientWidth;
      if (max > 0 && box.scrollLeft !== max) box.scrollLeft = max;
    };
    box.addEventListener(
      "scroll",
      function () {
        const max = box.scrollWidth - box.clientWidth;
        moved = max > 0 && Math.abs(box.scrollLeft - max) > 1;
      },
      { passive: true },
    );
    toEnd();
    // a second pass after layout settles: on a cold load the year of cells can
    // still be widening when the script runs, and a snap against a short
    // scrollWidth lands somewhere short of today
    requestAnimationFrame(toEnd);
    if (window.ResizeObserver) new ResizeObserver(toEnd).observe(box);

    // --- custom tooltip. A native title would take a second to appear and
    // could not be positioned clear of the pointer; this tracks the square.
    const wrap = box.closest(".heatmap-wrap") || map;
    const tip = wrap.querySelector(".heatmap-tip");
    if (!tip) return;
    let focused = null;

    function show(cell) {
      if (focused) focused.classList.remove("is-focus");
      focused = cell;
      cell.classList.add("is-focus");

      tip.textContent = cell.dataset.label || "";

      const wr = wrap.getBoundingClientRect();
      const cr = cell.getBoundingClientRect();
      tip.hidden = false; // measurable before it is placed
      const half = tip.offsetWidth / 2;
      tip.style.left =
        Math.max(half, Math.min(cr.left - wr.left + cr.width / 2, wr.width - half)) + "px";
      tip.style.top = cr.top - wr.top - 4 + "px";
    }

    function hide() {
      if (focused) focused.classList.remove("is-focus");
      focused = null;
      tip.hidden = true;
    }

    map.addEventListener("pointerover", function (ev) {
      const cell = ev.target.closest(".heatmap-day");
      if (cell && !cell.classList.contains("is-future")) show(cell);
    });
    map.addEventListener("pointerleave", hide);
    box.addEventListener("scroll", hide, { passive: true });
  })();

  // readPoints pulls one panel's samples out of the inline JSON the server
  // emitted beside it. The coordinates are the same ones the SVG was drawn
  // with, so the hover layer cannot disagree with the rendered line.
  function readPoints(category) {
    const el = document.getElementById("chartData-" + category);
    if (!el) return [];
    try {
      return (JSON.parse(el.textContent) || []).map(function (d) {
        return {
          x: parseFloat(d.X),
          y: parseFloat(d.Y),
          rating: d.Rating,
          when: d.When,
          provisional: !!d.Provisional,
        };
      });
    } catch (e) {
      return [];
    }
  }

  // --- follow --------------------------------------------------------------
  //
  // The follow control (arch/FOLLOWING.md). The server renders the button in
  // its current state, so the page is correct before this file runs; all this
  // adds is changing that state without a navigation.
  //
  // The write is pessimistic rather than optimistic: it is a single fast round
  // trip, and a button that flips, fails and flips back reads as a bug. The
  // control goes busy, waits, and then shows what actually happened.
  (function () {
    const btn = document.querySelector("[data-follow]");
    if (!btn) return;
    const status = document.querySelector("[data-follow-status]");
    const countEl = document.querySelector("[data-follower-count]");
    const username = btn.dataset.follow;
    let busy = false;

    function say(msg) {
      if (status) status.textContent = msg || "";
    }

    // The follower count is the one number this action moves — following
    // somebody does not change how many people *they* follow — so only the
    // first figure is rewritten. The phrasing is duplicated from the Go side
    // (view.NewFollowView) because the response carries a number, not a
    // sentence: an API that returned rendered copy would be deciding how the
    // page reads.
    function setCount(n) {
      if (!countEl || typeof n !== "number") return;
      countEl.textContent =
        n === 1 ? "1 follower" : n.toLocaleString() + " followers";
    }

    function setState(following) {
      btn.classList.toggle("is-following", following);
      btn.setAttribute("aria-pressed", following ? "true" : "false");
    }

    btn.addEventListener("click", async function () {
      if (busy) return;
      busy = true;
      btn.classList.add("is-busy");
      say("");

      // The button's rendered state decides the direction, so the two verbs
      // stay the only difference between following and unfollowing.
      const following = btn.classList.contains("is-following");
      try {
        const res = await fetch("/api/follow/" + encodeURIComponent(username), {
          method: following ? "DELETE" : "POST",
          headers: { Accept: "application/json" },
        });
        if (res.ok) {
          const data = await res.json().catch(() => null);
          // Trust the server's answer rather than the flip that was intended:
          // both writes are idempotent, so this is also what repairs a button
          // that rendered from a stale read.
          setState(data ? !!data.following : !following);
          if (data) setCount(data.followers);
        } else {
          const err = await res.json().catch(() => null);
          say((err && err.error) || "Couldn't save that. Try again.");
        }
      } catch (e) {
        say("Can't reach the server. Your change didn't save.");
      }
      btn.classList.remove("is-busy");
      busy = false;
    });
  })();
})();
