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
- `GET /api/outbounds/:id` and `/apiv2/outbounds/:id` — full outbound object (`NOT_FOUND` / `INVALID_ID`).

## Frontend behavior

- `frontend/src/outbounds/api.ts` builds only bounded page params; `useOutboundPage.ts` owns page/cursor-safe
  loading, per-request sequence guard (late/out-of-order responses discarded), empty-page fallback after
  deleting the last row, and `rev` polling every 5 s (skipped while hidden/loading). It no longer watches the
  legacy full `Data().outbounds` array.
- `frontend/src/router/index.ts` treats `/outbounds` as a migrated route: it calls `GET api/onlines` on entry
  and every 10 s, never `api/load`; leaving it for an unmigrated page resets `Data().lastLoad` so the next full
  poll is fresh. Route switches replace one timer, `/login`/logout stop it, and in-flight route polls are
  invalidated so late responses cannot overwrite the store (`Data().invalidatePendingLoads()`).
- `Outbounds.vue` keeps the existing table columns/actions, cross-page row selection (`preserveSelectedRowKeys`)
  and batch-only "select all matches" snapshot selection. Test scopes use `counts` for labels and the bounded
  selection endpoint for the tag list. The local cache keeps only the current page rows plus selected rows
  (not all browsed pages); a selected tag that returns with a different id (delete + same-name rebuild) is
  dropped instead of targeting the new row. Select-all stays enabled when selections came from another filter.
- Action dependencies are fetched per action: edit loads `GET api/outbounds/:id`; add/edit/bulk load tag choices
  and duplicate-check rows from the credential-free `GET api/clients/options?kind=outbound` (paged, limited to
  the modal lifetime and cleared on close/unmount). Replace-IP targets are built from selected display rows;
  text/delete use existing `Save`/`ReplaceOutbounds` protocols, whose legacy full collection response is cleared
  from the store after use. `api/load` and full `api/outbounds` are not requested on this route.

## Verification scope

- Backend (`service/outbound_page_test.go`, `api/outbound_page_test.go`): SQLite and private-socket PostgreSQL 17
  cover first/middle/last/beyond pages, default/max limits, invalid inputs, cursor stability across concurrent
  inserts, search (single-line AND, batch OR/AND, literal `%`/`_`), counts, selection snapshot/top-limit,
  revision short-circuit, detail, and both `/api` and `/apiv2` auth fronts (`TestAPIv2CoversEveryPanelAction` also green).
- Frontend (`frontend/src/router/clientsPoll.test.ts`, `frontend/src/outbounds/useOutboundPage.test.ts`,
  `frontend/src/views/Outbounds.ui.test.ts`, `frontend/src/utils/outboundSearch.test.ts`): direct `/outbounds`
  and 10 s ticks send `api/onlines` only (no `api/load`); switching among legacy pages, `/clients` and
  `/outbounds` replaces the timer, refreshes legacy data without `lu`, stops on login/logout and drops late
  responses; no reload when legacy `Data().outbounds` changes; bounded page request/page turn/late discard/
  unchanged poll/deletion fallback/selection snapshot/batch select-all/cross-page selection/on-demand detail/
  per-action options and same-name rebuild selection drop. `vue-tsc --noEmit` is clean.
- Not exercised here: live Linux install/restart (no core/installer files changed), heavy-load/large-volume
  UI rendering, and endpoint tags in detour selectors (no credential-free endpoint option projection exists;
  only already-present endpoint tags are merged, without fetching full endpoint credentials).
