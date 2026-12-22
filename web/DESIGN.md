# Sindri UI design

The rules behind `static/sindri.css`. The stylesheet is one file under 30 KB, and
`web/contrast_test.go` fails when it grows past that, when it styles a class no
template uses, when a colour token is missing from this page, or when the contrast
table below disagrees with the stylesheet.

The look is fixed: hairline borders, 2px corners, no shadows, no gradients, one
steel-blue accent. `reference.html` shows every component in every state; a test
renders it and compares it with `internal/ui/testdata/reference.golden.html`. It has
no route.

## Colour: one meaning each

A colour token never gets a second meaning. If a new thing needs a colour, it needs
a new token.

| Token | Meaning |
|---|---|
| `--bg` | Page ground. |
| `--surface` | Cards, rows, tables, callouts. |
| `--surface-2` | Hover, code, and command blocks. |
| `--border` | Hairlines between rows and around panels. |
| `--border-strong` | Borders of buttons and neutral pills. |
| `--border-control` | Borders of text boxes and selects, 3:1 against every ground (WCAG 1.4.11). |
| `--text` | Body text and headings. |
| `--text-muted` | Secondary text, table headers, neutral pills. |
| `--text-faint` | Hints, meta lines, and "none" states. Still 4.5:1. |
| `--accent` | Links and the current item. The only interactive colour. |
| `--accent-hover` | A link under the pointer. |
| `--upstream` | The warm colour. Content crossed a trust boundary: it came from an upstream. Nothing else uses it. |
| `--approved` | Approved in a lifecycle stage; a healthy status dot; a scan with no findings. |
| `--revoked` | Revoked in a lifecycle stage; a failing status dot. |
| `--sev-critical` | Critical severity. Its pill is also bold. |
| `--sev-high` | High severity. |
| `--sev-medium` | Medium severity. |
| `--sev-low` | Low severity. |
| `--sev-unknown` | Unknown severity. Its pill has a dashed border. |
| `--new` | A finding that the last scan found and the one before did not. |
| `--warn` | A status dot that needs attention, such as a delivery waiting for a retry. A fill only, never text. |

Green is approved. Red is revoked or critical. Colour is never the only signal: every
pill carries text, every status dot sits beside a label, and a sortable header shows
its direction as an arrow glyph.

## Type

| Font | Where |
|---|---|
| Geist | All running text, labels, buttons. |
| Geist Mono | Anything a person may copy: digests, names, versions, commands, numbers in a stat tile. |
| Tektur | The wordmark and page and section titles. Nowhere else. |

Scale (`--text-*`): `xs` 11px (pills, table byline), `sm` 12px (hints, dense tables,
mono inline), `md` 13px (buttons, tile names), `base` 14px (body), `lg` 16px
(wordmark), `xl` 18px (section titles), `2xl` 24px (stat values, mono page titles),
`3xl` 30px (page titles), `4xl` 48px (empty-state figure).

## Space and size

Spacing is a 4px scale, `--space-N` being N times 4px: `1` 4, `2` 8, `3` 12, `4` 16,
`5` 20, `6` 24, `8` 32, `10` 40, `12` 48, `16` 64. Nothing else is used for padding,
gaps, or margins, apart from the 1px hairlines and the 2px and 6px optical nudges
inside pills and breadcrumbs.

| Token | Value | For |
|---|---|---|
| `--row-h` | 36px | Row lists, table rows, status line. |
| `--row-h-dense` | 28px | Dense table rows, tabs, pager and load-more buttons. |
| `--target` | 24px | The smallest thing a pointer or finger must hit. |

## Components

Each is shown, in every state below, on the reference page.

| Component | Classes | States |
|---|---|---|
| Pill | `.pill` | neutral; `.approve`; `.revoke`; `.none` (dashed); `.upstream`; `.new`; `.sev-critical`, `.sev-high`, `.sev-medium`, `.sev-low`, `.sev-unknown` (dashed), `.sev-none` (no findings) |
| Row list | `.rows` `.row` `.primary` `.secondary` | with secondary; link; `.empty` |
| Data table | `.table-wrap` `table` | sortable header with `aria-sort` and `.sort` link (unsorted, ascending, descending); 36px rows; `.dense` at 28px |
| Facts list | `.facts` `dt` `dd` | short value; long value that wraps; link; hint |
| Callout | `.callout` | note; `.upstream`; `.revoke` |
| Tabs | `.tabs` | default; hover; `aria-current` on the current link |
| Filter bar | `.filters` `.filter` | link; `.active` (a span) |
| Filter form | `.filter-form` | a GET form of a search box, selects, and a button; htmx swaps only the results below it |
| Search | `.search` `.search-results` `.search-menu` `.search-empty` | the header's GET form and live dropdown: 280px wide on desktop, a full-width row below 720px, at most 8 rows across groups, and an empty state naming the query; the full results page reuses the Row list and Empty state, grouped by kind |
| Group | `.group` `summary` | a native `<details open>` with the count in a `.pill`; open; closed |
| List bar | `.list-bar` | the status line and the view switch (`.filters`) on one row |
| Repository table | `table` `.num` `tr.upstream` | right-aligned numeric columns; a proxy row keeps the `--upstream` accent |
| Package rows | `table` `.col-size` `.col-owners` `td.more-row`; partials `stage-pill`, `severity-pills` | a tag or version row with owners, stage, findings, and size; a stage pill (`.approve`, or `.none` "not promoted"); severity pills, `.sev-none` "no findings", or `.none` "not scanned"; size goes below 900px and owners below 720px, the pills never |
| Verdict strip | `.pills.verdict`; partials `stage-pill`, `severity-pills` | at most five pills under the artifact title: stage (`.approve`, `.none` "not promoted", or `.revoke` "revoked from X"), signature state (OCI only; partial `signature-pill`: `.approve` "signature verified: signer" only when Sindri verified a bundle, `.none` "signature present, not verified" for an unverified Sigstore bundle referrer, `.none` "unsigned"; present and verified never share a class; only a Sigstore v0.3 bundle referrer counts as "present", legacy cosign `.sig` tags are not shown, ADR 36), worst severity or "not scanned", scan age, `.new` "new findings since approval"; none on upstream content |
| Section navigation | `.section-nav` `.sections` `.sections-menu` `.sections-panel` | sticky links to the artifact page's sections; under 720px a native `<details>` holds the same links; no script |
| Size bar | `.bar-track` `.bar` `[data-w]` | a layer's share of the image in tenths, 1 to 10, set by attribute because the page may carry no inline style |
| Referrer and fetch rows | `.row.fetch` | a referrer is a row with its artifact type, a link, and a size; under an evidence row, a `.row.fetch` carries the API path and a `curl` in a `.cmd` |
| Layer and name lines | `.build-step` `.name` `.sub-title` `.sub` | a layer's build step; a name that points at the digest; a sub-heading; the short digest after the title |
| Raw document | `.raw` | a collapsed `<details>` holding the manifest or index JSON |
| Command block | `.cmd` `pre` `.copy` | the copy button is hidden unless `html.js-enhanced` is set |
| Use panel | `.use` `.tabs` `.step` `.cmd` | one client tab current; a step with and without a caption; notes; the publicUrl fallback hint |
| Stat tile | `.stats` `.stat` `.stat-label` `.stat-value` | neutral; `.approve`; `.revoke`; `.upstream`; link (`a.stat`) |
| Empty state | `.empty-state`; or `.row.empty` | full (also the 404 and 500 pages, the latter with a request id in `.cmd.error-id`); inline |
| Pagination | `.pager` `.where` `.off`; `.more` | both links; first page (`.off`); load more; load more fetching (`.htmx-request`) |
| Status dot | `.dot` | `.ok`; `.warn`; `.bad`; `.none`, always beside a text label |

`code.command` on the notification log is the older inline form of the command
block. A later ticket moves it onto `.cmd`.

## Header, footer, and mark

The header is one 48px row (`--space-12`): the mark and wordmark on the left; the search
box (280px on a desktop, a full-width row below 720px), Repositories, System
(administrators only), the signed-in name as plain text, and Sign out on the right. Search
is a plain GET form to `/ui/-/search`, so Enter submits without a script; htmx swaps only
its dropdown, which shows at most 8 results after a 200ms typing debounce. The search
results page groups matches by kind and every row names its repository and protocol.
It lists only pages that exist. Below 720px the links give way to a native
`<details class="menu">` holding the same links, which needs no script. Both are always
in the markup, and the stylesheet shows one. The first focusable element is the
skip-to-content link, which targets `<main id="main">`.

The footer carries the version, the read-only note, and a Docs link to `ui.docsUrl`.

The mark is a squared, Tektur-style S in white on `--accent` (the light value, so it is
the same in both themes), in a square with 2px corners. The S is a path, because a
favicon cannot load a web font. `static/favicon.svg` and `static/favicon.png` (32x32) come
from one set of points in `web/genfavicon`; run `go run ./web/genfavicon` from the
repository root after changing it. The page header shows the SVG as an image.

## Contrast

Every foreground and background pair below is at least 4.5:1 (WCAG AA) in both
themes. `TestDesignContrast_TableMatchesTokensAndPasses` recomputes each ratio from
`sindri.css`, rounds to one decimal place, and fails when this table disagrees.
Pills sit on `--surface`, and on `--surface-2` when a tile or row is hovered.

| Pair | Light | Dark |
|---|---|---|
| `--text` on `--bg` | 17.0 | 16.1 |
| `--text` on `--surface` | 17.7 | 15.1 |
| `--text` on `--surface-2` | 16.1 | 13.8 |
| `--text-muted` on `--bg` | 5.9 | 7.2 |
| `--text-muted` on `--surface` | 6.1 | 6.8 |
| `--text-muted` on `--surface-2` | 5.6 | 6.2 |
| `--text-faint` on `--bg` | 5.0 | 5.9 |
| `--text-faint` on `--surface` | 5.2 | 5.5 |
| `--text-faint` on `--surface-2` | 4.7 | 5.1 |
| `--accent` on `--bg` | 6.4 | 7.1 |
| `--accent` on `--surface` | 6.6 | 6.7 |
| `--accent` on `--surface-2` | 6.0 | 6.1 |
| `--accent-hover` on `--surface` | 8.2 | 7.8 |
| `--accent-hover` on `--surface-2` | 7.4 | 7.2 |
| `--upstream` on `--surface` | 5.4 | 7.7 |
| `--upstream` on `--surface-2` | 4.9 | 7.1 |
| `--approved` on `--surface` | 5.0 | 7.2 |
| `--approved` on `--surface-2` | 4.6 | 6.6 |
| `--revoked` on `--surface` | 6.5 | 5.6 |
| `--revoked` on `--surface-2` | 5.9 | 5.2 |
| `--sev-critical` on `--surface` | 8.0 | 7.4 |
| `--sev-critical` on `--surface-2` | 7.3 | 6.8 |
| `--sev-high` on `--surface` | 6.5 | 5.6 |
| `--sev-high` on `--surface-2` | 5.9 | 5.2 |
| `--sev-medium` on `--surface` | 5.7 | 7.9 |
| `--sev-medium` on `--surface-2` | 5.2 | 7.3 |
| `--sev-low` on `--surface` | 5.4 | 8.4 |
| `--sev-low` on `--surface-2` | 4.9 | 7.7 |
| `--sev-unknown` on `--surface` | 5.8 | 6.8 |
| `--sev-unknown` on `--surface-2` | 5.3 | 6.2 |
| `--new` on `--surface` | 7.1 | 8.0 |
| `--new` on `--surface-2` | 6.5 | 7.4 |

Fills that carry no text, such as status dots, need 3:1 against what they sit on (WCAG 1.4.11).
`TestDesignContrast_FillsMatchTokensAndPass` checks this table the same way.

| Fill | Light | Dark |
|---|---|---|
| `--warn` fill on `--surface` | 3.7 | 11.5 |
| `--warn` fill on `--surface-2` | 3.4 | 10.5 |
| `--border-control` fill on `--bg` | 3.3 | 3.9 |
| `--border-control` fill on `--surface` | 3.4 | 3.6 |
| `--border-control` fill on `--surface-2` | 3.1 | 3.3 |
| `--accent` fill on `--bg` | 6.4 | 7.1 |
| `--accent` fill on `--surface` | 6.6 | 6.7 |

## Accessibility

Target: WCAG 2.2 AA. The mechanical rules are enforced by `internal/ui/a11y_test.go`,
which parses every golden page under `internal/ui/testdata` and runs in `make test`;
the colour rules by `web/contrast_test.go`. A rule that fails is fixed in the template
or the stylesheet, never relaxed in the test.

What the tests enforce:

- Each page has one `h1`; headings start at `h1` and never skip a level going down.
- One `main` (`id="main"`, the target of the skip link, which is the first link), one
  `header`, one `footer`, and every `nav` carries an `aria-label`. `<html>` has `lang`
  and the page has a `title`.
- Breadcrumbs are `<nav aria-label="Breadcrumb">` holding one `<ol>`; the current page is
  `aria-current="page"`. The header links carry `aria-current` for the section they are in
  (`page` on the page itself, `true` below it).
- Every link, button, `summary`, text box and select has an accessible name; every `img`
  has `alt` (empty for the decorative mark); no `tabindex` above 0; a `tabindex="0"`
  element has a name.
- Every table has a `<caption class="sr-only">`, and every `th` has a `scope`. A table
  sits in a `.table-wrap` that scrolls sideways and is itself focusable (`tabindex="0"`,
  `role="region"`, named) so a keyboard user can scroll it.
- `id`s are unique and `aria-labelledby` and `aria-controls` point at ids that exist.
- Text colours reach 4.5:1 on `--bg`, `--surface` and `--surface-2` in both themes. The
  focus ring (solid 2px `--accent`) and the border of text boxes and selects
  (`--border-control`) reach 3:1.

Behaviour that `sindri.js` adds, with no inline handlers:

- One visually hidden `aria-live="polite"` region (`#live`). "Load more" moves focus to the
  first new row (given `tabindex="-1"` at that moment) and announces "N more tags loaded".
  A filter swap announces its result line ("3 of 10 repositories match"). Copy announces
  "<what> copied".
- The result line is a plain `.hint`, not a `role="status"` of its own, so the swap is
  announced once.
- `/` focuses the header search box from anywhere unless a field has focus. Inside a
  dropdown, Down from the box enters the first result, Up and Down move between results
  (arrowing past the ends returns to the box), Enter follows the focused link, and Esc
  returns to the box. The input carries `aria-controls` naming the results container, and
  the empty state is visible text that names what was searched.

Styles: `prefers-reduced-motion: reduce` switches transitions, animations and smooth
scrolling off. `forced-colors: active` draws the size bar, the status dots and the current
tab with system colours and an underline, because backgrounds are dropped there.
Interactive elements are at least 24px (`--target`), and `scroll-padding-top` keeps a
focused element out from under the sticky section navigation.

### Manual pass

The machine cannot judge these. Walk them after any change to a template or the
stylesheet, in light and dark, and record the date.

- [ ] Keyboard only: Tab reaches every control in a sensible order; there is no trap
      (the keys dialog closes with Esc and returns focus); the focus ring is visible
      everywhere, including on rows, tiles, table scrollers and inside the sticky nav.
- [ ] Skip link: the first Tab shows "Skip to content" and Enter lands in `main`.
- [ ] VoiceOver (Safari) on an artifact page: landmarks and headings rotors read in a
      sensible order; the verdict strip, platform table and layer sizes make sense
      without the bars; "Load more" announces and lands on the first new row; a filter
      announces its count.
- [ ] 200% zoom: no loss of content and no horizontal page scroll (tables scroll inside
      their own region).
- [ ] 360px wide: every page reads without sideways page scroll; the menu and the section
      menu open and close; pointer targets are not crowded.
- [ ] Forced colours (Windows high contrast, or Chrome's emulation): text, borders, the
      size bar, status dots, the current tab and the focus ring are all visible.
- [ ] Reduced motion (System Settings, Reduce motion): nothing animates or scrolls smoothly.

Last manual pass:
