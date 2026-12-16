# Outbound server-side page (100k outpage)

The outbound list no longer fetches `api/load`'s full `outbounds` array or filters/slices it in the browser.
`frontend/src/views/Outbounds.vue` reads one bounded page from `GET api/outbounds/page`, resolves bulk
test targets through `POST api/outbounds/selection`, and loads full options (including credentials) only
when an edit is opened via `GET api/outbounds/:id`.

## API contract (same panel + apiv2 auth as other resource routes)

- `GET /api/outbounds/page` and `/apiv2/outbounds/page` — query: `limit` (1..100, default 50), `page` (>=1)
  or `cursor` (mutually exclusive), `sort` in `id|tag|type|server|server_port` (default `id` asc, tiebreak
  `outbounds.id ASC`), `order` `asc|desc`, `rev`, and filter `q` or `batch` (mutually exclusive).
  - `q`: one line, case-insensitive contains over `tag`, `server`, `server_port`; whitespace terms are AND.
  - `batch`: newline rows OR, whitespace terms per row AND; max 200 rows / 32 terms per row.
  - Response: `{ items, total, nextCursor, counts, revision, unchanged? }`.
    - `items` contains only display fields: `{ id, type, tag, server, server_port, tls? }` (`tls` boolean only
      when the stored `tls` key exists; credentials/options are never in list rows).
    - `total` is the filtered total for paging; `counts` has unfiltered `total/testable/selectable` and
      filtered `filteredTestable/filteredSelectable`.
    - `revision` identifies the snapshot. Passing it back as `rev` for the same query returns
      `{ items: [], revision, unchanged: true }` without re-querying rows (bounded poll).
    - `cursor` is bound to `sort`/`order`/filter; changing them without restarting returns `CURSOR_MISMATCH`.
    - Unknown/invalid params return HTTP 200 with the standard `{ success:false, msg, obj:{code,field} }`
      envelope (`INVALID_PAGINATION`, `INVALID_CURSOR`, `CURSOR_MISMATCH`, `INVALID_SORT`, `INVALID_FILTER`).
- `POST /api/outbounds/selection` and `/apiv2/outbounds/selection` — body `{ scope: "selectable"|"testable", q?, batch? }`.
  Returns the frozen matching display rows (up to 100000; `SELECTION_TOO_LARGE` above that) so a
  selection cannot silently absorb rows inserted later and does not shrink to the current page.
- `POST /api/outbounds/onlines` and `/apiv2/outbounds/onlines` — body `{ ids: number[] }` (at most 100
  current-page ids). Returns `{ online: number[] }` for those ids only. Every online publication
  (`SaveStats` empty/normal and `publishOnlineResources`) builds an immutable tag set before taking
  `statsMu`; the set travels with the `onlines` snapshot under one pointer swap. The handler captures that
  snapshot under the lock and does at most one map lookup per requested page id outside it — no lock-held
  full scan, no per-poll index rebuild, no `GetOnlines`/connected-user enumeration. `GetOnlines` keeps its
  copied first-appearance slices and JSON shape; failed commits leave the old snapshot and index intact.
  Invalid/oversized ids return `INVALID_IDS`.
- `POST /api/outbounds/options` and `/apiv2/outbounds/options` — body `{ kind?: "all"|"outbound"|"endpoint",
  q?, limit?, cursor?, ids?, tags? }` (limit 1..100, default 50; ids/tags at most 100 each). Returns
  `{ items: [{ id, kind, type, tag }], nextCursor }` — a credential-free projection covering both
  outbounds and endpoints for bounded on-demand search, cursor paging and selected-tag backfill.
  `options`/`ext`/credentials are never selected, so page/options/selection responses cannot leak them.
- `GET /api/outbounds/:id` and `/apiv2/outbounds/:id` — full outbound object (`NOT_FOUND` / `INVALID_ID`).

## Frontend behavior

- `frontend/src/outbounds/api.ts` builds only bounded page params; `useOutboundPage.ts` owns page/cursor-safe
  loading, per-request sequence guard (late/out-of-order responses discarded), empty-page fallback after
  deleting the last row, and `rev` polling every 5 s (skipped while hidden/loading). It no longer watches the
  legacy full `Data().outbounds` array.
- `frontend/src/router/index.ts` treats `/outbounds` as a migrated route: the router starts no full
  `api/load` or global `api/onlines` timer there. The view owns a bounded page poll (with `rev`
  short-circuit) and a bounded current-page `api/outbounds/onlines` poll that still runs when the page
  response is `unchanged`, so online markers refresh every round. Leaving it for an unmigrated page resets
  `Data().lastLoad` so the next full poll is fresh. Route switches replace one timer, `/login`/logout stop
  it, and in-flight route polls are invalidated so late responses cannot overwrite the store
  (`Data().invalidatePendingLoads()`).
- `Outbounds.vue` keeps the existing table columns/actions, cross-page row selection (`preserveSelectedRowKeys`)
  and batch-only "select all matches" snapshot selection. Test scopes use `counts` for labels and the bounded
  selection endpoint for the tag list. The local cache keeps only the current page rows plus selected rows
  (not all browsed pages); a selected tag that returns with a different id (delete + same-name rebuild) is
  dropped instead of targeting the new row. Select-all stays enabled when selections came from another filter.
- Action dependencies are fetched per action: edit loads only `GET api/outbounds/:id`; opening add/edit/bulk no
  longer walks a 100-option loop over the whole table. Selector/UrlTest/Dial in the outbound editor use
  `POST api/outbounds/options` on demand: selected tags are backfilled in one bounded request (missing tags
  are pruned only after a successful server answer), dropdown search is debounced and results page by
  cursor; non-outbound Dial users keep the existing global-store list. `Outbounds.vue` passes no full tag
  list to the modals. Duplicate-tag and stale-target checks are server-side: Save rejects duplicate tags /
  missing edit targets, bulk import asks `outbounds/options` with the candidate tags before renaming
  collisions, and bulk save records each server rejection instead of trusting the partial global store.
  Replace-IP targets are built from selected display rows; text/delete use existing
  `Save`/`ReplaceOutbounds` protocols, whose legacy full collection response is cleared from the store
  after use. `api/load`, full `api/outbounds` and global `api/onlines` are not requested on this route.

## Verification scope

- Backend (`service/outbound_page_test.go`, `service/outbound_page_options_test.go`,
  `api/outbound_page_test.go`): SQLite and private-socket PostgreSQL 17 cover first/middle/last/beyond pages,
  default/max limits, invalid inputs, cursor stability across concurrent inserts, search (single-line AND,
  batch OR/AND, literal `%`/`_`), counts, selection snapshot/top-limit, revision short-circuit, detail,
  bounded current-page online ids (no user enumeration/credential leak), credential-free outbound+endpoint
  options search/paging/backfill, and both `/api` and `/apiv2` auth fronts (`TestAPIv2CoversEveryPanelAction`
  also green). Online index coverage: concurrent publish replacement under `-race` on both backends, empty/nil
  sets and offline removal, same-tag delete+recreate, `GetOnlines` order/JSON unchanged, index publication
  from `SaveStats` empty/normal paths, failed commit preserving the old projection/index, and fixed-page
  lookup evidence for 10 vs 100000 published tags (same result; `testing.AllocsPerRun` 0/0; benchmark
  `BenchmarkOutboundOnlineLookupFixedPage` fixed 3-id page: ~17.82 ns/op / 0 B/op / 0 allocs at 10 tags and
  ~21.06 ns/op / 0 B/op / 0 allocs at 100000 tags).
- Revision `Count` cost (read-only observation, not changed): `service/outbound_page.go:317`
  `outboundPageBaseRevision` runs `SELECT count(*) FROM outbounds` on every page revision check (including
  `rev`-unchanged polls). SQLite `EXPLAIN QUERY PLAN` reports `SCAN outbounds USING COVERING INDEX
  idx_outbounds_tag` (O(total outbounds)), while `MAX(id)` uses `SEARCH`; the count is part of the revision
  token to detect delete+same-count changes and was deliberately not removed, cached or moved into writes.
  This count query is separate from the online query: online requests now do one bounded `id IN` read plus
  page-sized map lookups and never run the revision count.
- Frontend (`frontend/src/router/clientsPoll.test.ts`, `frontend/src/outbounds/useOutboundPage.test.ts`,
  `frontend/src/outbounds/outboundOptions.test.ts`, `frontend/src/outbounds/outboundModals.test.ts`,
  `frontend/src/views/Outbounds.ui.test.ts`, `frontend/src/utils/outboundSearch.test.ts`): `/outbounds` starts
  no full/global-online timer; switching among legacy pages, `/clients` and `/outbounds` replaces the timer,
  refreshes legacy data without `lu`, stops on login/logout and drops late responses; no reload when legacy
  `Data().outbounds` changes; bounded page request/page turn/late discard/unchanged poll/deletion fallback/
  selection snapshot/batch select-all/cross-page selection/on-demand detail/same-name rebuild selection drop;
  current-page onlines updates on unchanged polls and late online responses are discarded; remote
  Selector/UrlTest/Dial search/cursor-paging/selected backfill/pruning, Dial non-outbound mode unchanged, add/
  edit/bulk open without a full tag loop, and bulk/modal duplicate rejection comes from the server.
  `vue-tsc --noEmit` is clean.
- Request counts for a simulated 100k-row continuation fixture (frontend transport tests, no real load):
  first screen = 2 requests (`GET api/outbounds/page` limit 10 + `POST api/outbounds/onlines` with current
  page ids); opening one edit = 1 request (`GET api/outbounds/:id`; on-demand options are 0 for a plain
  SOCKS/HTTP row and 1 bounded backfill/search request only when a selector/detour tag is opened); next
  round = 2 requests (`GET api/outbounds/page` with `rev` returning `unchanged` + the bounded current-page
  online poll); next page = the same 2 bounded requests. No full `api/load`, `api/onlines`,
  `api/clients/options` loop or 1000-request serial chain.
- Not exercised here: live Linux install/restart (no core/installer files changed) and heavy-load/large-volume
  UI rendering. `service/stats.go` was not modified; all new queries live in `service/outbound_page*.go`
  and `api/outbound_page*.go`.
