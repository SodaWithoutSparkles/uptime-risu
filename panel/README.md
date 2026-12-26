# panel

The static dashboard of §12, built with Vite + React and embedded into the
daemon binary.

## Build

```sh
bun install --frozen-lockfile     # install locked dependencies with Bun 1.3.14+
bun run build                     # writes ./dist
```

`panel/embed.go` embeds the generated `dist/` directory. Build it before
compiling or testing the daemon from a fresh checkout. Git ignores both
`node_modules/` and `dist/`.

The pure state logic has tests using Bun's built-in runner with no extra test
dependency:

```sh
bun test src/                     # or: bun run test
go test ./panel                   # the embedded-file handler's contract
```

## Server URL

The API base is runtime configuration, not a build constant. It lives in
`localStorage["risu.apiBase"]`:

- **unset or empty (default)** — relative `/api/v1` on the origin that served
  the panel. This is the embedded case and needs no CORS.
- **set** — an absolute daemon URL such as `https://status.example.com`, used by
  a hosted panel (GitHub Pages) pointed at a remote `risud`.

The sign-in screen has a `probe URL` field that writes this key; clearing it
returns to same-origin. The authenticated topbar states the target as a `server`
chip (`this origin` when unset); its `change` link clears the token and reloads
into the connect form with the stored URL prefilled, so a signed-in panel can
switch probes — or fix a wrong URL — without clearing site data. The connect
form is also what renders when the daemon is unreachable (network, CORS, a 5xx)
or denies the token (403) and no snapshot is loaded yet, so the URL is never
locked behind a 401; once a snapshot exists, a failed refetch keeps the shell. The push
ingest URL is taken from the probe's `risu.public_url` when the probe sets one,
otherwise from the configured server. The server URL and the update tier
(`localStorage["risu.updates"]`, see below) are persisted; the bearer token stays
in `sessionStorage["risu.token"]` as `{origin, token}`, bound to the daemon
origin it was entered for. Because the server selection is shared by every tab
but the token is per tab, a token is sent only to its own origin: changing the
server in one tab makes the others stop sending the old credential, and a
legacy raw token (no bound origin) is ignored, so the user signs in again.

## Public status

After `/state` returns 401, the anonymous overview fetches `/api/v1/status`
on entry and every 15 seconds while the tab is visible. Returning from a
public detail page fetches a fresh overview. A failed refresh leaves the
last successful result visible with a stale warning and a retry button.
An HTTP 401, 403 or 404 clears the previous public data.

## Security headers

`embed.go` sets the headers on the panel's own responses: the HTML shell, the
SPA fallback and the static assets under `dist/`. Every such response carries a
Content-Security-Policy (`default-src 'self'`, same-origin scripts/styles,
`frame-ancestors 'none'`), `X-Frame-Options: DENY` and `Referrer-Policy:
no-referrer`; each served file also carries `X-Content-Type-Options: nosniff`
(§12). API responses under `/api/v1` are served by the API handler, not
`embed.go`, and do not carry these headers — framing and referrer protection
apply to the HTML document, not to JSON. The panel is normally same-origin
with the daemon, but `connect-src` is `'self' http:
https:` because the panel may connect to another daemon origin by design: the
server switcher and an absolute `risu.apiBase` both point the snapshot poll and
the SSE stream at a server other than the one that served the panel. Narrowing
that directive to `'self'` would break that supported case.

A panel deployed to GitHub Pages is served by GitHub's CDN, which does not send
these headers, and `embed.go` is not in the path at all. There the equivalent is
a `<meta http-equiv="Content-Security-Policy" content="...">` tag in
`index.html` (a meta tag cannot express `frame-ancestors` or `X-Frame-Options`;
those need a real server). That deployment also sets an absolute `risu.apiBase`,
so its `connect-src` must name the daemon origin instead of `'self'`.

## Layout

| File | What it holds |
|---|---|
| `src/store.js` | the whole client state model, as pure functions: snapshot application, `transition` deltas, `resync`, the tree builder, the group-decision narrative. No DOM, no React, no clock. |
| `src/api.js` | `fetch` wrappers and the `fetch`/`ReadableStream` SSE client (§10.2, §10.3). |
| `src/App.jsx` | shell: snapshot first, then the stream; connection indicator; layout; 401 → public view. |
| `src/publicStatus.js`, `src/PublicStatus.jsx` | the anonymous `/api/v1/status` data projection (pure) and the connect page: public status + form on a 401, the form alone on a 403 or an unreachable daemon (§16 Phase 6). |
| `src/Tree.jsx` | service tree with expand/collapse, the shared-dependency marker and the filter. |
| `src/MonitorDetail.jsx`, `src/GroupDetail.jsx` | the two detail views (§12.1). |
| `src/incidents.js` | the incident timeline's pure logic: duration, row projection, summary counts, the 200-character text bound. |
| `src/IncidentTimeline.jsx` | the monitor/group incident timeline, including acknowledgement (§9.1, §12.1). |
| `src/Chart.jsx` | the hand-rolled SVG timeline; it is the only place an availability figure is rendered, and it always renders both qualifiers and the covered-time denominator (§8.3.1). |
| `src/LatencyChart.jsx` | the hand-rolled SVG latency plot over the `include=results` samples; skipped for push monitors. |
| `src/format.js` | display helpers, including the qualifier string. |
| `src/panel.css` | the one stylesheet: neutral, compact, no animation. |
| `embed.go` | `Handler()`: serves `dist/` from the binary, SPA fallback, `/api/` always 404. |

Two rules the code is organised around:

1. **The snapshot is authoritative; SSE applies deltas** (§10.3). A transition
   replaces one resource's state; a `resync` frame refetches the snapshot. The
   order is the correctness argument: fetch `/api/v1/state` first, then open
   `/api/v1/events` at cursor 0 so the retained transition log is replayed from
   the beginning. A transition committed between the snapshot read and the
   stream opening is therefore delivered rather than lost, and it is applied
   idempotently — the store deduplicates by transition id, and the snapshot
   already reflects anything at or below its own position. The store keeps the
   highest applied transition id as its cursor; a reconnect resumes from that
   cursor instead of 0, carried in the non-secret `last_event_id` query
   parameter. The stream is a `fetch` response body, so the bearer token rides
   in `Authorization: Bearer` and never in a URL. A `resync` refetch replaces the
   document and keeps the cursor unless the server sends `reset_cursor: true`.
   This means the cursor is ahead of the restored log, so the panel clears it
   to accept live events with lower ids.
   The topbar's update tier (`localStorage["risu.updates"]`) picks the data
   path: `transitions` (default) streams transitions only; `results` also asks
   for live `result` frames (`?include=results`), which update a monitor's
   timing fields but never its state — transitions own that; `polling` opens no
   stream at all. In every tier the panel also refetches `/api/v1/state` on a
   fixed interval (`SNAPSHOT_REFRESH_MS`, 15s), skipping the tick while the tab
   is hidden: the schedule, the last check, the latency and the result class
   are kept current rather than frozen until a manual refresh, and
   a stream that cannot connect does not take the panel with it. The refetched
   document is merged by `applySnapshot`, which keeps the cursor, so no event is
   applied twice.
2. **The store is keyed by probe id** (D17), so a second probe is additive. The
   active probe renders; nothing assumes there is only one.

After any transition the store rebuilds every group's child counts from the
states it holds — a group's counts are a defined function of its children,
resolved monitor-or-group, with disabled/`EXCLUDED` children uncounted. The
`recomputeGroupCounts` pass covers monitor transitions (a group's inputs moved)
and group transitions (a parent group's input moved), so a group detail can
never explain its verdict with stale figures. The group view labels those counts
as client-rebuilt until the next snapshot replaces them.

## Manual verification

Everything below is a browser check; run it against a real probe with a
read-granting authorizer. The simplest setup is the embedded panel: `make panel`
and start the daemon, then open it on the daemon's origin.

For local development, `bun run dev` serves the panel on Vite's port. There is
no API proxy: `/api/v1` requests go to the Vite origin and fail unless a daemon
listens there. Either use the embedded panel as above, or enter the daemon's URL
in the `probe URL` field and allowlist the dev origin (for example
`http://localhost:5173`) in `risu.cors_origins`. The connect form appears even
when the dev origin cannot reach the daemon, so the URL can be corrected there.

1. **Tree.** Roots appear with groups before monitors; a resource that is a
   child of two groups appears once under each, each copy marked
   `shared ×N · also in <other parent ids>`. Expand/collapse works with the
   keyboard (`Tab` to the twisty, `Enter` toggles; the label button selects).
2. **Filter.** Typing an id or name keeps matching resources and the ancestors
   that lead to them; non-matching ancestors are shown but dimmed; clearing the
   box restores the tree.
3. **UNKNOWN is neutral.** A monitor that has never been checked shows a grey,
   dashed `UNKNOWN` badge and is counted in neither `UP` nor `DOWN`.
4. **Overdue.** A monitor whose `next_check_at` is in the past by more than the
   probe's configured grace (`risu.overdue_grace`, carried as
   `probe.overdue_grace_ms`; default `5s`, `0` disables) shows `overdue` in the
   tree and an explicit notice in the detail view — never as recently
   checked (§7, §12.2). Inside the grace the monitor is not flagged; once past
   it plus one snapshot refresh interval (15s of slack) the notice reports the
   true lateness (`now - next_check_at`), not the lateness minus the grace. A
   snapshot that does not carry the field is treated as no grace. The claim is
   made only while the snapshot is fresh relative to the monitor — younger
   than `max(2 × interval, 30s)`, the same per-monitor rule the tree uses — and
   is suppressed when it is older, where the stale banner already covers the
   unknown schedule; the panel then shows `schedule unknown — snapshot Ns old`
   instead and never says the check "has not run". The header states the snapshot's age
   (`snapshot 12:08:23Z · 4s ago`), so a stale view is self-evident.
5. **Monitor detail.** State, result class, last check with its age, next check,
   latency, scheduler lag when > 0, the bounded diagnostic, and the recent check
   results from `/api/v1/history?...&include=results` (200 rows). A latency plot
   renders those samples oldest first. A failed check and a sample with no
   numeric `latency_ms` have no point; the plot breaks the line instead of
   drawing a zero. A push monitor has no plot, and the detail view draws no
   plot when the window holds no results. For a push monitor the
   results table gains an `extras` column showing the recorded `push.extract`
   metadata as compact `key=value` text. Select a second monitor while delaying
   its history response. The first monitor's check results, latency plot and
   incidents must disappear as soon as the selection changes.
6. **Availability qualifiers.** Every percentage is followed by `coverage`,
   `max gap`, and `covered X of Y` — the covered-time denominator (§8.3.1).
   A resource with no evidence shows `no evidence`, never `0%`.
7. **Group detail.** The decision line names the threshold or the floor, e.g.
   `UP — quorum met (2/2 available children)`,
   `DEGRADED — 1 of 3 enabled children available: below the quorum 3 but at or
   above the floor 1`, `DOWN — below the floor 2`; `tolerate_degraded` shows
   "unlimited (default)" when null and marks the exceeded case (§6.4);
   `config_generation` is shown.
8. **Timeline.** The SVG bars follow the history `intervals` (UP green, DEGRADED
   amber, DOWN red, UNKNOWN grey) over the echoed window; the strip under them
   is coverage.
9. **Live updates.** With the panel open, a state change appears without a
   reload and the header's `events` counter increments. Nothing else on the page
   moves. A transition committed while the snapshot request is in flight is not
   lost: the stream opens at cursor 0 and replays it, and the counter shows it
   applied exactly once (no duplicate id is counted twice). Fields the stream
   does not carry — the schedule, the last check, the latency and the result
   class — refresh within `SNAPSHOT_REFRESH_MS` (15s) without a reload, and then
   only while the tab is visible. The history chart and results table refetch on
   each live result in the `results` tier, and the incident timeline refetches
   on every tier's snapshot poll. Switching the topbar tier to `results` adds a
   `results` counter and live latency samples; `polling` closes the stream,
   shows `POLLING`, and relies on the 15s snapshot poll. The choice survives a
   reload. Delay one poll, change a monitor name and refresh. Once the new name
   appears, completing the delayed poll must leave it in place.
10. **Resync.** Deleting retained transitions (or restarting the daemon with an
    older `Last-Event-ID`) sends `resync`; the panel refetches the snapshot once
    and `resyncs` increments. The connection indicator must stay `LIVE` — it
    only shows `RECONNECTING` when the stream itself dropped.
11. **Denied.** A token that authenticates but lacks a permission (403) shows
    the connect page headed `Connect to a probe` with
    `The probe denied this token (403)` and the form (no public tree), rather
    than a blank page or a fabricated state. With a snapshot already loaded, a
    later 403 keeps the shell and its badge.
12. **Public view and sign-in.** With no token (or a rejected one) the panel
    makes no full-view request: it shows the `Public status view` banner, the
    probe name and generation age, and only published monitors/groups. A
    filtered group shows `N unpublished resources`, never a hidden name. The
    public route answering 404 renders `No public status` with the sign-in
    form, not an error. A rejected saved token is stated explicitly. Signing
    in stores the token in `sessionStorage["risu.token"]` bound to the selected
    origin, reloads, and the full tree appears; every request, including the
    `fetch`-based event stream, then carries `Authorization: Bearer` and no URL
    ever contains the token. A tab whose shared server selection changed to
    another origin stops sending that token and asks the user to sign in. With
    no token and an unreachable
    daemon (or a wrong/CORS-blocked URL) the page is the connect form alone,
    headed `Connect to a probe` with a `Not connected: <error>` notice; the
    form is prefilled from `localStorage["risu.apiBase"]`. Submitting a blank
    token keeps the stored one (unless it was just rejected), so editing only
    the URL does not sign the user out. Signed in, the topbar shows the `server`
    chip (`this origin` when unset); `change` clears the token, reloads, and
    the same prefilled form appears.
13. **Filtered snapshots.** A status-only token renders the reduced projection
    without blank rows or `undefined`: absent monitor diagnostics are omitted,
    and a group whose policy is absent is not explained. `weights_complete:false`
    shows `evidence withheld` rather than an unverified/contradictory verdict;
    `withheld_children` is shown as a count and client-side recounting is
    skipped for that group.
14. **Incident timeline.** A monitor or group detail ends with its incidents:
    id, open/resolved, opened, resolved, duration, ack, class and
    `result_class`. An open incident's duration counts up with the panel clock;
    a resolved one shows the daemon's `duration_seconds`. An open,
    unacknowledged incident has an `acknowledge` button; on success the row
    becomes `yes` after a refetch, and a denied acknowledgement (403) is shown
    as a permission notice while the incident stays unchanged. A denied
    listing is stated as unauthorized; an empty listing says no incidents were
    recorded. The timeline has no timer of its own. It refetches when the
    selection changes, after an acknowledgement, and when the refresh key
    changes — that is, after a transition, a live result, or a snapshot poll. A
    background refresh keeps the current rows visible; only the first load
    shows the loading state. A newly opened or resolved incident therefore
    appears without a reload.
