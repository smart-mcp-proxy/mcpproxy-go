# Web UI function inventory: Profiles pages (Spec 149 T112, FR-044)

Written from the code at `daccc30f7` **before** any Spec 149 Web UI change. Every
line is a function of the Profiles page, the profile editor or a component under
`frontend/src/components/profiles/` that must still work after the policy editor
lands. Column "Now at" is filled by the PR that changes the code; T127 ticks the
boxes after the final sweep.

Legend: `[x]` re-checked at T127 (slice 5b) · "Now at" = where the function lives after slice 5a, with what 5b added.

## `frontend/src/views/Profiles.vue` (`/profiles`)

| # | Function | Before (`daccc30f7`) | Now at |
|---|---|---|---|
| P1 | [x] Page heading "Profiles" and the one-line explanation | `Profiles.vue` header || Unchanged (same place, same test id) |
| P2 | [x] "Add profile" button (hidden for a server-edition tenant) opens the create dialog | `data-test=profiles-add` || Unchanged (same place, same test id) |
| P3 | [x] Load error alert with the 503 wording ("Profile evaluation is unavailable…") and Retry | `profiles-error`, `profiles-retry` || Unchanged (same place, same test id) |
| P4 | [x] Skeleton while the first load runs | `profiles-skeleton` || Unchanged (same place, same test id) |
| P5 | [x] "All servers" card: what unbound callers reach | `profile-card-all-servers` || Unchanged (same place, same test id) |
| P6 | [x] Anonymous callers line: the anonymous profile's title or "unconfined" | `profile-anonymous-status` || Unchanged (same place, same test id) |
| P7 | [x] "Change in Settings" link to `/settings?tab=security&focus=anonymous_profile` (admins) | `profile-anonymous-link` || Unchanged (same place, same test id) |
| P8 | [x] One `ProfileCard` per profile | `ProfileCard` loop || Unchanged; the policy health banner (`PolicyHealthBanner`, T125) now sits above the grid |
| P9 | [x] Live access counts per card from `GET /profiles/{name}/effective-tools` (admins), stale answers dropped by generation, refreshed 150 ms after `mcpproxy:servers-changed` | `refreshAccessCounts` || Unchanged (same place, same test id) |
| P10 | [x] Empty state "No profiles yet" with "Create a profile" | `profiles-empty`, `profiles-create-empty` || Unchanged (same place, same test id) |
| P11 | [x] `?create=1` (from "+ Add → Profile" and the palette) opens the create dialog once and drops the parameter | `consumeCreateParam` || Unchanged (same place, same test id) |
| P12 | [x] After create: refetch and open the new profile's editor | `onCreated` || Unchanged (same place, same test id) |
| P13 | [x] Assign dialog from a card's menu; refetch after assign | `AssignClientDialog` || Unchanged; Proposals (`ProposalsPanel`) and Policy history (`RevisionHistory`) are new sections below the grid; 5b: `?revision=N` / `?proposal=<id>` open a revision's diff or a proposal's review (links from Activity `policy_change` rows) |
| P14 | [x] Delete dialog from a card's menu; refetch profiles and client presence after delete | `ProfileDeleteDialog`, `onDeleted` || Unchanged (same place, same test id) |
| P15 | [x] Client presence refreshed on mount when missing or stale (admins) | `onMounted` || Unchanged (same place, same test id) |
| P16 | [x] Tenant: read-only page, no `used_by`, no Add, no menus | `tenant` computed || Unchanged; a tenant sees no health banner, proposals or history |

## `frontend/src/components/profiles/ProfileCard.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| C1 | [x] Title (or name) and the slug under it | card header || Unchanged (same place, same test id) |
| C2 | [x] "Servers only" badge for a legacy profile, with its tooltip | `profile-legacy-<name>` || Unchanged (same place, same test id) |
| C3 | [x] Max tier phrase ("No cap" when unset) | `profile-tier` || Unchanged (same place, same test id) |
| C4 | [x] Read / Write / Destructive "allowed by profile" counts | `profile-counts` || Unchanged (same place, same test id) |
| C5 | [x] "N callable now · N held · N hidden" (admins) | `profile-access-counts` || Unchanged (same place, same test id) |
| C6 | [x] "N unannotated hidden" | `profile-unannotated` || Unchanged (same place, same test id) |
| C7 | [x] "Used by …" (admins) | `profile-used-by` || Unchanged (same place, same test id) |
| C8 | [x] Calls and blocked in 24 h | `profile-stats` || Unchanged (same place, same test id) |
| C9 | [x] Scope links Tools, Activity (all), Clients, Tokens (admins) | `profile-link-*` || Unchanged (same place, same test id) |
| C10 | [x] Edit / View button to the editor | `profile-edit-<name>` || Unchanged (same place, same test id) |
| C11 | [x] "…" menu (keyboard: Escape and focus-out close it): Assign to client…, Create token with this profile (`/clients?tab=tokens&create=1&profile=`), Delete… | `profile-more-<name>` || Unchanged (same place, same test id) |

## `frontend/src/views/ProfileEditor.vue` (`/profiles/:name`)

| # | Function | Before | Now at |
|---|---|---|---|
| E1 | [x] "← All profiles" link | `profile-editor-back` || Unchanged (same place, same test id) |
| E2 | [x] Skeleton, "Profile not found" (404) with Back, load error with Retry | `profile-editor-skeleton`, `-not-found`, `-error` || Unchanged (same place, same test id) |
| E3 | [x] Heading (title or name) and slug | header || Unchanged (same place, same test id) |
| E4 | [x] Rename… dialog (impact list, new name, guard refusal), route replaced with the new name, events of the rename do not reload the old name | `profile-rename`, `ProfileRenameDialog` || Unchanged (same place, same test id) |
| E5 | [x] Delete… dialog (impact, move to / leave without profile, anonymous note), back to `/profiles` | `profile-delete`, `ProfileDeleteDialog` || Unchanged (same place, same test id) |
| E6 | [x] "This profile changed elsewhere" banner with Reload, never overwriting an unsaved draft (profiles.changed, client.binding_changed, credentials.changed) | `profile-changed-elsewhere` || Unchanged; `policy.changed` (SSE) also raises the banner |
| E7 | [x] `?focus=server:tool` for a server not in the profile: "Add <server> to this profile" | `profile-focus-add-server` || Unchanged (same place, same test id) |
| E8 | [x] Screen-reader announcement of the focused tool | `profile-focus-announce` || Unchanged (same place, same test id) |
| E9 | [x] Warnings returned by a save | `profile-warning` || Unchanged; in policy mode the write's warnings and the diff's warnings (`PolicyDiffDialog`) both show |
| E10 | [x] Title (80) and Description (500) with counters and field errors | `profile-title`, `profile-description` || Unchanged (same place, same test id) |
| E11 | [x] Servers checklist, unknown servers flagged "not a configured server" | `profile-servers` || Unchanged (same place, same test id) |
| E12 | [x] Max tool tier radio group and "Saved: …" summary | `profile-max-tier`, `profile-tier-summary` || Unchanged (same place, same test id) |
| E13 | [x] Unannotated tools radio with "Default (…)" | `profile-unannotated` || Unchanged (same place, same test id) |
| E14 | [x] Code execution On / Off / Inherit (with the effective global value) | `profile-code-execution` || Unchanged (same place, same test id) |
| E15 | [x] Management tools On / Off / Inherit | `profile-management-tools` || Unchanged (same place, same test id) |
| E16 | [x] Tool response limit Inherit / No limit / Custom (a bad custom value is refused locally, never sent as 0) | `profile-response-limit` || Unchanged (same place, same test id) |
| E17 | [x] Remote access checkbox (sent only when toggled, with its base; stale → 409 message) | `profile-allow-remote` || Same checkbox; in policy mode it is a field of the profile in the document, written with the whole document under `If-Match`; a moved head is the conflict alert (`policy-save-conflict`) with Reload |
| E18 | [x] Agent may switch to: Not set (legacy) / None / Only these | `profile-switchable` || Unchanged (same place, same test id) |
| E19 | [x] Assigned to: clients (Open, Unassign), tokens (Open), anonymous; "Assign to client…" | `profile-assigned`, `profile-assign` || Unchanged (same place, same test id) |
| E20 | [x] Guard refusal block, or save error, brought into view; a field error focuses its field | `GuardRefusal`, `profile-save-error`, `revealRefusal` || Unchanged block; in policy mode shown after the diff dialog's confirm; issues with a JSON pointer go to their field or rule (`policy-live-issues` for the rest) |
| E21 | [x] Tool table (see T-rows) | `ProfileToolTable` || Unchanged; the Rules list (`RuleList`/`RuleForm`, `policy-rules`) and the read-only source (`policy-source-section`) are new, between the settings and Assigned to; 5b: `?rule=<id>&revision=<n>` opens that rule and marks its lines (`policy-rule-link-older`, `policy-rule-link-missing`) |
| E22 | [x] Try it (see Y-rows) | `ProfileTryPanel` || Unchanged; plus Check one tool (`profile-try-explain`, `POST /policy/explain`); 5b: sample arguments (`profile-try-args`) and the deciding rule (`profile-try-rule`) |
| E23 | [x] Action row: "Unsaved changes" / "Saved", Discard, Save (Enter in a field saves) | `profile-editor-footer` || Same row; in policy mode Save opens `PolicyDiffDialog` (diff + backup notice above the confirm button) and sends `PUT /policy` with the loaded revision |
| E24 | [x] Save keeps edits typed while it was in flight; a save that settles after leaving the page touches nothing | `save` || Unchanged (`confirmPolicySave` keeps edits typed while the write was in flight) |
| E25 | [x] Tenant: read-only fieldset, no Rename / Delete / Save / Try | `canEdit` || Unchanged (same place, same test id) |

## `frontend/src/components/profiles/ProfileToolTable.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| T1 | [x] Counts line (saved profile) with "Saved profile:" prefix while unsaved | `profile-tool-counts` || Unchanged (same place, same test id) |
| T2 | [x] Semantics note (allowed by profile vs callable now vs held) | `profile-tool-semantics` || Unchanged (same place, same test id) |
| T3 | [x] Unsaved note pointing at Try it | `profile-tool-unsaved-note` || Unchanged (same place, same test id) |
| T4 | [x] Filters: server, access (incl. callable / held), search | `profile-tool-filters` || Unchanged (same place, same test id) |
| T5 | [x] Loading, "Choose servers…", "No tools indexed…" | `profile-tool-loading`, `-no-servers`, `-none` || Unchanged (same place, same test id) |
| T6 | [x] Stale classifications of missing tools with "Remove classification" | `profile-stale-orphans` || Unchanged (same place, same test id) |
| T7 | [x] Row: tool, tier (intrinsic → profile), state badge, reason | `profile-tool-row-*` || Unchanged (same place, same test id) |
| T8 | [x] "Explain access" on a held tool (AccessExplainer) | `profile-tool-explain-*` || Unchanged (same place, same test id) |
| T9 | [x] Allow toggle and Deny toggle per tool (edit the draft) | `tool-allow-*`, `tool-deny-*` || Same toggles; in policy mode they add/remove simple `allow-<n>`/`deny-<n>` rules, listed under Rules |
| T10 | [x] Classify select for an unannotated tool; "Remove classification" for a stale one | `tool-classify-*`, `tool-remove-classification-*` || Unchanged (same place, same test id) |
| T11 | [x] Hidden count for non-administrators | `profile-tool-hidden-count` || Unchanged (same place, same test id) |
| T12 | [x] `?focus=` scrolls to and rings the row, focuses its Allow toggle; `?reason=` deep link filters | `focusKey`, `initialReason` || Unchanged (same place, same test id) |

## `frontend/src/components/profiles/ProfileTryPanel.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| Y1 | [x] Search query posted with the draft profile to `POST /profiles/try`; nothing saved | `profile-try-query`, `profile-try-run` || Unchanged (same place, same test id) |
| Y2 | [x] Badge "Uses your unsaved edits" / "Uses the saved profile" | `profile-try-source` || Unchanged (same place, same test id) |
| Y3 | [x] Results list, hidden-by-profile count, hidden list with reasons, truncation note, error | `profile-try-results` || Unchanged (same place, same test id) |

## Dialogs

| # | Function | Before | Now at |
|---|---|---|---|
| D1 | [x] Create: name (slug help, field error), title, servers, starting point, guard refusal, error | `ProfileCreateDialog` || Unchanged (same place, same test id) |
| D2 | [x] Assign: eligible clients only, "No client has a client credential yet", guard refusal, done note | `AssignClientDialog` || Unchanged (same place, same test id) |
| D3 | [x] Delete: impact list, move target, leave without a profile, anonymous note, guard refusal | `ProfileDeleteDialog` || Unchanged (same place, same test id) |
| D4 | [x] Rename: impact list ("This moves:"), new name, field error, guard refusal | `ProfileRenameDialog` || Unchanged (same place, same test id) |
| D5 | [x] Impact list: clients with mode, tokens, anonymous, switchable lists of other profiles | `ProfileImpact` || Unchanged (same place, same test id) |
