# 32 Dashboard and Overview stop waiting on slow reads

Status: built 21/12/2026 on `v066/u7b-dashboard-wait`, the "Dashboard body waits on
`/system/attention`" item of #193 (v0.66 plan, U7 part b). Web only. Not part of the MCP
scaffold.

## Touches

- `web/src/ui/useBriefWait.ts`
- `web/src/ui/useBriefWait.test.ts`
- `web/src/pages/Dashboard.tsx`
- `web/src/components/NeedsYou.tsx`
- `web/src/components/OverviewTab.tsx`
- `web/src/pages/slowReads.test.tsx`
- `docs/build/32-dashboard-wait.md`

## Fills

- `web/src/ui/useBriefWait.ts`: `useBriefWait(pending, key)` is true while a read is pending
  and less than one second has passed since it was first seen pending for that key, then false
  for good for that key. The key is the project name on the Overview tab (the tab is not
  remounted when moving between projects, so each project gets its own second) and empty on the
  Dashboard. The window is timed with `performance.now()`, and when its timer fires it marks
  the window over in state, so a wall clock stepping back cannot keep the body held. The
  decision is the plain function `briefWait`, tested on its own; the hook is tested under fake
  timers with a stand-in for React's two hooks that draws again on a state change, no DOM.
- `web/src/pages/Dashboard.tsx`: the body waits for the project list as before, and for
  `/system/attention` only during that second. It used to wait for attention with no limit
  (up to 20 seconds on a busy host).
- `web/src/components/NeedsYou.tsx`: while attention is pending the card holds the height of
  its header and one row with its title and detail line (every attention item has a detail),
  as a skeleton; it is absent once the list answers empty or fails.
- `web/src/components/OverviewTab.tsx`: the tab waits for compose ps as before, and for
  `/projects/{name}/drift` only during that second. It used to wait for drift with no limit.
  `DriftNotice.tsx` is unchanged: while drift is pending it draws nothing, as it always did.

## Decisions

- The plan said to render the body from projects and services and give Needs you and the drift
  notice their own reserved space. Done literally, the body would draw a moment before
  attention answers on almost every load, and the reserved space would then grow or collapse:
  a layout shift on the common, fast path, where today there is none. So each view keeps
  waiting for its fast read for at most one second; only a slower answer draws the body first
  and fills the reserved space when it lands. That late answer still moves what is below it
  once unless it is exactly the reserved size, because its length is unknown until it answers.
- Needs you reserves one row with a one-line detail. Measured in the browser with a real
  `no_backup` row: 116 px skeleton and 116 px card at 1440 wide; at 390 the card is 196 px,
  because the detail wraps and the action button drops below, so the skeleton (116 px) is
  short there by design. An empty list still collapses the whole space.
- The drift notice reserves no space, which departs from the plan's wording. A reserved
  space cannot match both outcomes: no drift, the usual answer, collapses it, and a real notice
  (title, one line per service, a closing line) is taller. A first build reserved one line, and
  the layout shift check showed the cost: drift answered just after the one-second wait on a
  scratch instance, the one-line space collapsed, and the services table moved on every load
  (8.4e-3 at 1440 wide, 2.6e-2 at 390, once per load of the tab), where main moves nothing.
  With no space reserved a late "no drift" moves nothing; only a real notice that is also
  slower than the wait pushes the table down, once.

## Risk

UI only, no API or data change. The worst case is a skeleton that stays while a read hangs,
with the rest of the view usable, which is the point of the change. On the Overview tab, a
project that has drifted and whose drift read takes over a second shows its notice late and
moves the services table down once. The drift read runs three or four `docker compose`
subprocesses one after another (about 0.4 s in total on an idle laptop, more on a small or busy
host), so a slow answer is plausible on a real server.

## Done when

`web/src/pages/slowReads.test.tsx` passes, and fails with the four view files reverted (the
Dashboard and Overview bodies are missing while their read is pending), and fails if drift
draws anything while pending past the wait. `web/src/ui/useBriefWait.test.ts` passes, and fails if the hook returns
`pending`, ignores a new key, never sets or clears its timer, or only redraws when the timer
fires (the clock-step case). `npm run build` and
`npm test` in `web/` pass. `node web/scripts/layout-shift.mjs` against a scratch instance
reports no new problem on the Overview page or the project Overview tab.

## Checked

21/12/2026 on a scratch instance (three projects, no Docker), layout shift check with
`--project website` against origin/main 3f94526. On `load /`, `load /projects/website`, the
project page and its Overview tab: main 0 shifts, this branch 0, at 1440 and 390 in both themes.
A first build with a one-line drift space had one shift per load on the tab, the reason for the
decision above. With attention and drift held back 5 seconds by a proxy, the Overview body
showed after 1.4 s (5.4 s on main) and the project Overview tab after 1.3 s.

Without Docker the drift read fails in about 0.2 s, but the tab asks again at once: the error
draws the body, DriftNotice mounts and refetches, the query is pending again and the tab holds.
On main that repeats for as long as the tab is open (16 requests in 4 seconds); here it stops
when the second runs out (4 requests). A server with Docker answers drift without an error, so
the loop needs a failing drift read.
