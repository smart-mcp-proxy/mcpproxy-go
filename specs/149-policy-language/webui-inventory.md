# Web UI function inventory: Profiles pages (Spec 149 T112, FR-044)

Written from the code at `daccc30f7` **before** any Spec 149 Web UI change. Every
line is a function of the Profiles page, the profile editor or a component under
`frontend/src/components/profiles/` that must still work after the policy editor
lands. Column "Now at" is filled by the PR that changes the code; T127 ticks the
boxes after the final sweep.

Legend: `[ ]` not yet re-checked (T127) · "Now at" = where the function lives after slice 5a.

## `frontend/src/views/Profiles.vue` (`/profiles`)

| # | Function | Before (`daccc30f7`) | Now at |
|---|---|---|---|
| P1 | [ ] Page heading "Profiles" and the one-line explanation | `Profiles.vue` header | |
| P2 | [ ] "Add profile" button (hidden for a server-edition tenant) opens the create dialog | `data-test=profiles-add` | |
| P3 | [ ] Load error alert with the 503 wording ("Profile evaluation is unavailable…") and Retry | `profiles-error`, `profiles-retry` | |
| P4 | [ ] Skeleton while the first load runs | `profiles-skeleton` | |
| P5 | [ ] "All servers" card: what unbound callers reach | `profile-card-all-servers` | |
| P6 | [ ] Anonymous callers line: the anonymous profile's title or "unconfined" | `profile-anonymous-status` | |
| P7 | [ ] "Change in Settings" link to `/settings?tab=security&focus=anonymous_profile` (admins) | `profile-anonymous-link` | |
| P8 | [ ] One `ProfileCard` per profile | `ProfileCard` loop | |
| P9 | [ ] Live access counts per card from `GET /profiles/{name}/effective-tools` (admins), stale answers dropped by generation, refreshed 150 ms after `mcpproxy:servers-changed` | `refreshAccessCounts` | |
| P10 | [ ] Empty state "No profiles yet" with "Create a profile" | `profiles-empty`, `profiles-create-empty` | |
| P11 | [ ] `?create=1` (from "+ Add → Profile" and the palette) opens the create dialog once and drops the parameter | `consumeCreateParam` | |
| P12 | [ ] After create: refetch and open the new profile's editor | `onCreated` | |
| P13 | [ ] Assign dialog from a card's menu; refetch after assign | `AssignClientDialog` | |
| P14 | [ ] Delete dialog from a card's menu; refetch profiles and client presence after delete | `ProfileDeleteDialog`, `onDeleted` | |
| P15 | [ ] Client presence refreshed on mount when missing or stale (admins) | `onMounted` | |
| P16 | [ ] Tenant: read-only page, no `used_by`, no Add, no menus | `tenant` computed | |

## `frontend/src/components/profiles/ProfileCard.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| C1 | [ ] Title (or name) and the slug under it | card header | |
| C2 | [ ] "Servers only" badge for a legacy profile, with its tooltip | `profile-legacy-<name>` | |
| C3 | [ ] Max tier phrase ("No cap" when unset) | `profile-tier` | |
| C4 | [ ] Read / Write / Destructive "allowed by profile" counts | `profile-counts` | |
| C5 | [ ] "N callable now · N held · N hidden" (admins) | `profile-access-counts` | |
| C6 | [ ] "N unannotated hidden" | `profile-unannotated` | |
| C7 | [ ] "Used by …" (admins) | `profile-used-by` | |
| C8 | [ ] Calls and blocked in 24 h | `profile-stats` | |
| C9 | [ ] Scope links Tools, Activity (all), Clients, Tokens (admins) | `profile-link-*` | |
| C10 | [ ] Edit / View button to the editor | `profile-edit-<name>` | |
| C11 | [ ] "…" menu (keyboard: Escape and focus-out close it): Assign to client…, Create token with this profile (`/clients?tab=tokens&create=1&profile=`), Delete… | `profile-more-<name>` | |

## `frontend/src/views/ProfileEditor.vue` (`/profiles/:name`)

| # | Function | Before | Now at |
|---|---|---|---|
| E1 | [ ] "← All profiles" link | `profile-editor-back` | |
| E2 | [ ] Skeleton, "Profile not found" (404) with Back, load error with Retry | `profile-editor-skeleton`, `-not-found`, `-error` | |
| E3 | [ ] Heading (title or name) and slug | header | |
| E4 | [ ] Rename… dialog (impact list, new name, guard refusal), route replaced with the new name, events of the rename do not reload the old name | `profile-rename`, `ProfileRenameDialog` | |
| E5 | [ ] Delete… dialog (impact, move to / leave without profile, anonymous note), back to `/profiles` | `profile-delete`, `ProfileDeleteDialog` | |
| E6 | [ ] "This profile changed elsewhere" banner with Reload, never overwriting an unsaved draft (profiles.changed, client.binding_changed, credentials.changed) | `profile-changed-elsewhere` | |
| E7 | [ ] `?focus=server:tool` for a server not in the profile: "Add <server> to this profile" | `profile-focus-add-server` | |
| E8 | [ ] Screen-reader announcement of the focused tool | `profile-focus-announce` | |
| E9 | [ ] Warnings returned by a save | `profile-warning` | |
| E10 | [ ] Title (80) and Description (500) with counters and field errors | `profile-title`, `profile-description` | |
| E11 | [ ] Servers checklist, unknown servers flagged "not a configured server" | `profile-servers` | |
| E12 | [ ] Max tool tier radio group and "Saved: …" summary | `profile-max-tier`, `profile-tier-summary` | |
| E13 | [ ] Unannotated tools radio with "Default (…)" | `profile-unannotated` | |
| E14 | [ ] Code execution On / Off / Inherit (with the effective global value) | `profile-code-execution` | |
| E15 | [ ] Management tools On / Off / Inherit | `profile-management-tools` | |
| E16 | [ ] Tool response limit Inherit / No limit / Custom (a bad custom value is refused locally, never sent as 0) | `profile-response-limit` | |
| E17 | [ ] Remote access checkbox (sent only when toggled, with its base; stale → 409 message) | `profile-allow-remote` | |
| E18 | [ ] Agent may switch to: Not set (legacy) / None / Only these | `profile-switchable` | |
| E19 | [ ] Assigned to: clients (Open, Unassign), tokens (Open), anonymous; "Assign to client…" | `profile-assigned`, `profile-assign` | |
| E20 | [ ] Guard refusal block, or save error, brought into view; a field error focuses its field | `GuardRefusal`, `profile-save-error`, `revealRefusal` | |
| E21 | [ ] Tool table (see T-rows) | `ProfileToolTable` | |
| E22 | [ ] Try it (see Y-rows) | `ProfileTryPanel` | |
| E23 | [ ] Action row: "Unsaved changes" / "Saved", Discard, Save (Enter in a field saves) | `profile-editor-footer` | |
| E24 | [ ] Save keeps edits typed while it was in flight; a save that settles after leaving the page touches nothing | `save` | |
| E25 | [ ] Tenant: read-only fieldset, no Rename / Delete / Save / Try | `canEdit` | |

## `frontend/src/components/profiles/ProfileToolTable.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| T1 | [ ] Counts line (saved profile) with "Saved profile:" prefix while unsaved | `profile-tool-counts` | |
| T2 | [ ] Semantics note (allowed by profile vs callable now vs held) | `profile-tool-semantics` | |
| T3 | [ ] Unsaved note pointing at Try it | `profile-tool-unsaved-note` | |
| T4 | [ ] Filters: server, access (incl. callable / held), search | `profile-tool-filters` | |
| T5 | [ ] Loading, "Choose servers…", "No tools indexed…" | `profile-tool-loading`, `-no-servers`, `-none` | |
| T6 | [ ] Stale classifications of missing tools with "Remove classification" | `profile-stale-orphans` | |
| T7 | [ ] Row: tool, tier (intrinsic → profile), state badge, reason | `profile-tool-row-*` | |
| T8 | [ ] "Explain access" on a held tool (AccessExplainer) | `profile-tool-explain-*` | |
| T9 | [ ] Allow toggle and Deny toggle per tool (edit the draft) | `tool-allow-*`, `tool-deny-*` | |
| T10 | [ ] Classify select for an unannotated tool; "Remove classification" for a stale one | `tool-classify-*`, `tool-remove-classification-*` | |
| T11 | [ ] Hidden count for non-administrators | `profile-tool-hidden-count` | |
| T12 | [ ] `?focus=` scrolls to and rings the row, focuses its Allow toggle; `?reason=` deep link filters | `focusKey`, `initialReason` | |

## `frontend/src/components/profiles/ProfileTryPanel.vue`

| # | Function | Before | Now at |
|---|---|---|---|
| Y1 | [ ] Search query posted with the draft profile to `POST /profiles/try`; nothing saved | `profile-try-query`, `profile-try-run` | |
| Y2 | [ ] Badge "Uses your unsaved edits" / "Uses the saved profile" | `profile-try-source` | |
| Y3 | [ ] Results list, hidden-by-profile count, hidden list with reasons, truncation note, error | `profile-try-results` | |

## Dialogs

| # | Function | Before | Now at |
|---|---|---|---|
| D1 | [ ] Create: name (slug help, field error), title, servers, starting point, guard refusal, error | `ProfileCreateDialog` | |
| D2 | [ ] Assign: eligible clients only, "No client has a client credential yet", guard refusal, done note | `AssignClientDialog` | |
| D3 | [ ] Delete: impact list, move target, leave without a profile, anonymous note, guard refusal | `ProfileDeleteDialog` | |
| D4 | [ ] Rename: impact list ("This moves:"), new name, field error, guard refusal | `ProfileRenameDialog` | |
| D5 | [ ] Impact list: clients with mode, tokens, anonymous, switchable lists of other profiles | `ProfileImpact` | |
