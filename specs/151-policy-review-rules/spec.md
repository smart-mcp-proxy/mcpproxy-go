# Feature Specification: Review rules in the policy document

**Feature Branch**: `151-policy-review-rules`
**Created**: 2026-12-18
**Status**: Draft
**Input**: Maintainer question of 2026-12-18: "can we embed quarantine rules and asking for reviewing tools policy into this language, so all policy and quarantine will be fully defined like a text?" and the answer agreed in that conversation (settings yes, approval records no).

**Related**: Spec 149 (policy document `mcpproxy.policy/v1`), Spec 032 (tool quarantine), Spec 086 (trust modes), Specs 119 and 120 (scan mode and the structural gate), Spec 100 (prompts), Spec 125 (skills), Spec 137 (titles), Spec 146 (server instructions), Spec 150 (policy templates and the server restriction).

---

## Why

mcpproxy has two kinds of access rules, kept in two places and changed in two ways.

- **Who may call what** is the policy document of Spec 149: one text file with versions, a diff, a history, rollback, an activity row for every change, and a rule that an agent's widening change waits for a person.
- **What must be reviewed before anyone may call it** is quarantine. Its settings are fields in `mcp_config.json`: `quarantine_enabled`, a `trust_mode` per server, and the older `auto_approve_tool_changes` and `skip_quarantine`. They have no revision, no diff, no history and no rollback. A change to them writes no dedicated activity row. An MCP client with an administrator credential can set a server to `trust_mode: auto` in one call, with no person involved.

So the weaker of the two controls protects the stronger one: turning review off for a server is easier and less visible than adding one `allow` rule.

This spec moves the review *settings* into the policy document. The review *records* (which definition was approved, when, by whom, with which scan evidence) stay where they are.

## Decisions (2026-12-18, not reopened by this spec)

| # | Decision |
|---|---|
| D1 | Review settings move into the policy document as a top-level section. Approval records, hashes and scan results stay in the database. |
| D2 | Review stays its own gate. It runs before profiles and no profile rule can admit what review holds. Only its settings change home. |
| D3 | The section is top level, never per profile: whether a server's content is trusted does not depend on who calls. |
| D4 | A missing or invalid policy never loosens review. |
| D5 | Making review stricter is an ordinary change. Making it looser needs a person: an administrator on the CLI, the Web UI, REST or the file. Over MCP it becomes a proposal, whatever the credential. |
| D6 | The existing vocabulary is kept: the modes `auto`, `scan` and `manual` mean what they mean today. This spec adds no new scan behaviour. |

## Scope Boundary

In scope:

- A `review` section in `mcpproxy.policy/v1`: on or off, a default mode, a mode per server, and stricter holds per kind of content.
- One-time migration of `quarantine_enabled`, `trust_mode`, `auto_approve_tool_changes` and `skip_quarantine` into it, and a generated mirror of those fields for older builds.
- The existing doors that set a trust mode keep working and write the policy.
- Loosening and tightening labels for review changes, with the proposal rule over MCP.
- Activity rows, history, diff and rollback for review settings, through the Spec 149 machinery.
- An explanation of why an item is held or was admitted, naming the setting and the revision.
- Web UI: the review settings shown and edited where server trust is edited today, with no function lost.

Out of scope:

- Approval records and the acts of approving, blocking and releasing. They stay as they are.
- A server's admitted or quarantined state, including `"quarantined": false` written by hand in the configuration file. That is a decision about one server, recorded as today.
- New scan rules, new detectors, new structural-gate rules.
- The informational scans (`auto_baseline_scan`, `auto_rescan_on_change`). They gate nothing and stay in the configuration file.
- Who may approve (per-person approval rights). Server edition work.
- Pre-approving tools from a template's reviewed hashes (Spec 150 follow-up).

## Definitions

- **Review setting**: a statement of how new or changed content from a server is treated. It is text in the policy document.
- **Review record**: the stored fact that one definition was approved, held or blocked. It is state and is not in the document.
- **Mode**: `auto`, `scan` or `manual`, as documented for trust modes today.
- **Kind**: a class of reviewed content: a new server, a new tool, a changed tool, a prompt, a skill, a tool title, server instructions.
- **Stricter / looser**: `manual` is stricter than `scan`, which is stricter than `auto`. Review on is stricter than off. Holding a kind for a person is stricter than not holding it.
- **Effective setting**: what applies to one server and one kind after the default, the server's entry and the kind holds are combined.

### The section

Illustration; the plan fixes field names.

```yaml
version: mcpproxy.policy/v1
requires: [review]

review:
  enabled: true            # today's quarantine_enabled
  default_mode: scan       # for every server without an entry, now and later
  hold: [skills]           # under scan, these kinds always wait for a person
  servers:
    github:      {mode: scan, hold: [changed_tools]}
    internal-db: {mode: manual}
    time:        {mode: auto}

profiles:
  # … as in Spec 149
```

- A document with no `review` section means: review on, default mode `scan`, no entries. That is today's default.
- `hold` lists kinds that wait for a person even when the scan is clean. It only has an effect under `scan`. Under `manual` everything waits already. Under `auto` it is a contradiction and a validation error.
- An entry for a server that is not configured is kept, with a warning. It applies when a server of that name is added.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Existing review settings survive the upgrade (Priority: P1)

A user has three servers: one on `manual`, one on the default, one with the legacy `auto_approve_tool_changes: true`. After upgrading, each behaves as before.

**Why this priority**: A migration that loosens or tightens review silently breaks trust in both directions.

**Independent Test**: Start the new build on data directories covering every combination of the four old fields; compare every hold and admission decision with the previous release on the same tool lists.

**Acceptance Scenarios**:

1. **Given** servers with every combination of `trust_mode`, `auto_approve_tool_changes` and `skip_quarantine`, **When** the new build starts first, **Then** the policy document gets a `review` section whose effective mode per server equals the mode the previous release resolved, and one `policy_change` row records the migration.
2. **Given** `quarantine_enabled: false`, **When** migrated, **Then** `review.enabled` is `false` and nothing is held that was not held before.
3. **Given** a migrated install, **When** the same tool lists arrive as before the upgrade, **Then** every item is held, scanned or admitted exactly as the previous release would have done.
4. **Given** a migrated install, **When** the previous release is started on it, **Then** every server runs under the same or a stricter mode than the document states.
5. **Given** the migration ran, **When** the build starts again, **Then** it does not run again.

---

### User Story 2 - Read and change review settings as policy (Priority: P1)

A user wants to see, in one file and one diff, both who may call what and what is reviewed first.

**Why this priority**: This is the purpose of the feature.

**Independent Test**: Change a server's mode by editing the file, by the CLI and by REST; read the revision history and roll one change back.

**Acceptance Scenarios**:

1. **Given** the policy file, **When** the user sets a server's mode to `manual` by hand, **Then** it is loaded as a new revision, the server's next changed tool is held, and a `policy_change` row names the server, the old and the new mode.
2. **Given** a review change, **When** the user asks for the diff or the history, **Then** the review part is shown like any other part and labelled stricter or looser.
3. **Given** a revision that loosened review, **When** an administrator rolls it back, **Then** the earlier settings are in force and the rollback is its own revision.
4. **Given** an invalid edit to the section (an unknown mode, `hold` under `auto`, an unknown kind), **When** the file is saved, **Then** the last accepted revision stays in force and the error names the field.
5. **Given** a document without the `review` feature in `requires` but with a `review` section, **When** validated, **Then** it fails and the message names the feature.

---

### User Story 3 - An agent cannot loosen review (Priority: P1)

An MCP client that holds the administrator key is told by a poisoned document to "set the GitHub server to auto-approve".

**Why this priority**: This closes the gap named in "Why".

**Independent Test**: Through every MCP door, try to loosen and to tighten review with an administrator credential and with an agent token.

**Acceptance Scenarios**:

1. **Given** an MCP client with an administrator credential, **When** it sets a server's mode to a looser one, turns review off, or removes a kind hold, through the `policy` tool or the `upstream_servers` tool, **Then** nothing changes and a proposal is created.
2. **Given** that proposal, **When** an administrator approves it on the CLI or the Web UI, **Then** it applies on the revision it was made against; **When** the document changed in between, **Then** it is stale as in Spec 149.
3. **Given** an MCP client with an administrator credential, **When** it makes review stricter, **Then** the change applies at once.
4. **Given** an MCP client that adds a new server and asks for `trust_mode: auto`, **When** the call runs, **Then** the server is added under the default mode and the looser mode waits as a proposal; the answer says so.
5. **Given** an agent token, with or without the right to propose on its own profile, **When** it tries to change any review setting, **Then** it is refused, and no proposal is created.
6. **Given** any refused or proposed attempt, **Then** one `policy_change` row records who tried what.

---

### User Story 4 - The doors people use today keep working (Priority: P1)

A user changes a server's trust mode in the Web UI, with `mcpproxy upstream add --trust-mode`, or with `PATCH /api/v1/servers`.

**Why this priority**: Moving the settings must not move the user's habits.

**Independent Test**: Use each existing door to set and read a mode; read the policy file after each.

**Acceptance Scenarios**:

1. **Given** each existing door that writes a trust mode, **When** an administrator uses it, **Then** the policy document's entry for that server changes in a new revision and the door's answer has the same shape as today.
2. **Given** each existing door that reads a trust mode, **When** read, **Then** it shows the effective mode from the document.
3. **Given** a server added by editing the configuration file with a `trust_mode` in its entry and no entry in the document, **When** it is first seen, **Then** that mode is taken into the document once, as a change by actor `file`.
4. **Given** a server that has an entry in the document, **When** the mirrored field in the configuration file is edited by hand, **Then** the edit is ignored and reported in health and `doctor`, as for mirrored profiles in Spec 149.
5. **Given** a server is renamed, **When** the rename commits, **Then** its review entry moves to the new name in the same operation; **When** a server is removed, **Then** its entry stays and a warning says it names no configured server.

---

### User Story 5 - Hold chosen kinds for a person without going fully manual (Priority: P2)

A user is content with `scan` for new tools on GitHub but wants a person to see every changed tool and every skill.

**Why this priority**: It is the one new thing the text form makes easy, and it only makes review stricter.

**Independent Test**: With `hold: [changed_tools]` on a `scan` server, send a clean-scanning changed tool and a clean-scanning new tool.

**Acceptance Scenarios**:

1. **Given** `hold: [changed_tools]` on a server in `scan` mode, **When** a tool's definition changes and scans clean, **Then** it is held with a reason that names the policy setting, and a clean new tool is admitted as today.
2. **Given** a kind in the top-level `hold` and none on the server, **When** content of that kind arrives on any `scan` server, **Then** it is held.
3. **Given** a kind hold, **When** content that today's rules already hold arrives (a finding, a structural change), **Then** it is held for that reason as today; the two reasons are both recorded.
4. **Given** `hold` on a server in `auto` mode, **When** validated, **Then** it is an error that names the server.
5. **Given** a kind hold is removed, **Then** the change is labelled looser, and items already held stay held until reviewed.

---

### User Story 6 - See why something is held or was let through (Priority: P2)

A user sees a held tool, or a tool that was admitted without them, and wants to know which setting decided.

**Why this priority**: Without it, text settings are no easier to reason about than the old fields.

**Independent Test**: For one held and one admitted tool, ask for the explanation on the CLI, REST and the Web UI.

**Acceptance Scenarios**:

1. **Given** a held item, **When** the user asks why, **Then** the answer names the kind, the effective mode, whether it came from the default or the server's entry, any kind hold, and the policy revision in force when it was held.
2. **Given** an item admitted automatically, **When** the user asks why, **Then** the answer names the same things and the scan verdict that let it through.
3. **Given** the review screen and the server page, **When** opened, **Then** the effective mode and its source are shown, with a link to the policy revision.
4. **Given** a caller that is not an administrator, **When** it asks, **Then** it gets what it gets today about a held item and nothing about the settings.

---

### Edge Cases

- The policy file is invalid and a last accepted revision is stored: that revision's review settings stay in force.
- The policy file is invalid and no revision is stored: review is on and every server is treated as `manual`.
- A whole-document replace omits the `review` section: the effective settings become the defaults; every server that was `manual` becomes `scan`, so the change is labelled looser, and every server that was `auto` becomes `scan`, which is stricter. The label is looser when any server gets looser.
- `default_mode` changes: the label compares the effective mode of every configured server without an entry, and of servers added later (a looser default is looser even when no server is affected today).
- A mode gets stricter: nothing already approved is held again. A mode gets looser: items already held follow today's behaviour for a change of trust mode; this spec adds no retroactive release.
- Review is turned off and on again: records are untouched; behaviour equals today's `quarantine_enabled` toggle.
- Two servers with the same template or the same upstream: each has its own entry.
- A profile uses the "all servers" scope (issue #2315) and a new server arrives: review decides first, under `default_mode`.
- The environment overrides for the informational scans are set: they are not review settings and are unaffected.
- A proposal to loosen review is open and the server is removed: the proposal goes stale.
- The mirror cannot express a kind hold: the mirrored mode for that server is `manual`.
- An older build that knows policy files but not this feature reads the document: it refuses it, as for any unknown `requires` feature.

## Requirements *(mandatory)*

### Functional Requirements

#### The section

- **FR-001**: The policy document MUST accept a top-level `review` section with: an on/off switch, a default mode, kind holds, and per-server entries with a mode and kind holds. It MUST be a feature named in `requires`.
- **FR-002**: The modes MUST be `auto`, `scan` and `manual`, with the meaning they have today for every kind of reviewed content. Unknown values MUST be validation errors.
- **FR-003**: A document without the section MUST mean: review on, default mode `scan`, no entries, no kind holds.
- **FR-004**: The kinds MUST cover everything review covers today: new servers, new tools, changed tools, prompts, skills, tool titles and server instructions. A new kind of reviewed content added later MUST get a kind name before it ships.
- **FR-005**: A kind hold MUST make content of that kind on a `scan` server wait for a person when today's rules would have admitted it. It MUST NOT admit anything today's rules hold.
- **FR-006**: A kind hold on a server whose effective mode is `auto` MUST be a validation error.
- **FR-007**: An entry for a server that is not configured MUST be accepted with a warning and MUST apply when a server of that name exists.
- **FR-008**: The section MUST NOT appear inside a profile, and no profile field or rule MUST change a review decision.

#### Source of truth and migration

- **FR-009**: Once migrated, the document MUST be the only source of review settings read by this build.
- **FR-010**: On first start, the build MUST write the section from `quarantine_enabled`, `trust_mode`, `auto_approve_tool_changes` and `skip_quarantine`, such that every server's effective mode equals the mode the previous release resolved, including the legacy precedence between those fields. It MUST run once.
- **FR-011**: The migration MUST back up the configuration file as Spec 149 does and MUST write one `policy_change` row.
- **FR-012**: After migration the four fields in the configuration file MUST be kept as a generated mirror for older builds. The mirror MUST never be looser than the document; where the old fields cannot express a setting, the mirror MUST state the stricter mode.
- **FR-013**: A hand edit of a mirrored field for a server that has an entry in the document MUST be ignored and reported in health and `doctor`.
- **FR-014**: A `trust_mode` in the configuration-file entry of a server first seen by this build, with no entry in the document, MUST be taken into the document once, as a change by actor `file`.
- **FR-015**: Starting the previous release on a migrated install MUST run every server under the same or a stricter mode. This MUST be pinned by a test that runs that release against migrated data directories.

#### Fail closed

- **FR-016**: With an invalid policy file and a stored last accepted revision, that revision's review settings MUST stay in force.
- **FR-017**: With an invalid policy file and no stored revision, review MUST be on and every server MUST be treated as `manual`.
- **FR-018**: No state of the policy file, the mirror or the database MUST make this build treat a server more loosely than the last accepted document states.

#### Changing the settings

- **FR-019**: Every change to the section MUST go through the Spec 149 write path: revision check, validation, diff, history, rollback and one `policy_change` row that names each server and kind whose effective setting changed, with the old and new value.
- **FR-020**: A change MUST be labelled looser when the effective setting of any configured server or of servers added later gets looser, and stricter otherwise.
- **FR-021**: A looser change over any MCP door MUST NOT take effect and MUST become a proposal, whatever the credential. This MUST hold for the `policy` tool and for every other MCP tool that can set a trust mode.
- **FR-022**: A caller that is not an administrator MUST NOT change the section and MUST NOT create a proposal for it. The right to propose on one's own profile MUST NOT extend to the section.
- **FR-023**: A stricter change from an administrator MUST apply at once on every door.
- **FR-024**: An MCP call that adds a server with a mode looser than the default MUST add the server under the default mode and create a proposal for the looser mode, and MUST say so in its answer.
- **FR-025**: Every existing door that reads or writes a trust mode or the global switch MUST keep working with the same request and answer shapes, MUST write the document, and MUST read the effective setting from it.
- **FR-026**: Renaming a server MUST move its entry in the same operation.
- **FR-027**: A change of settings MUST NOT by itself approve, release, block or re-hold any existing review record beyond what changing the corresponding old field does today.

#### The gate

- **FR-028**: Review MUST stay a gate of its own, decided before any profile. No `allow` rule, tier setting, server restriction (Spec 150) or template MUST admit content that review holds.
- **FR-029**: Every place that today reads `quarantine_enabled` or resolves a trust mode MUST read the effective setting from the document, for every kind and on every door that lists, describes or dispatches.

#### Explaining

- **FR-030**: An administrator MUST be able to ask why an item is held or was admitted, on the CLI, REST and the Web UI. The answer MUST name the kind, the effective mode, its source (default or server entry), kind holds, the policy revision and, for an admission, the verdict.
- **FR-031**: A hold caused by a kind hold MUST be recorded with a reason distinct from findings and from `manual` mode, and MUST be shown wherever hold reasons are shown.
- **FR-032**: Review activity rows written after this feature MUST carry the policy revision in force.
- **FR-033**: A caller that is not an administrator MUST learn nothing about review settings from any answer.

#### Web UI

- **FR-034**: The Web UI MUST show and edit the effective mode and kind holds where a server's trust mode is edited today, and the default and the global switch where those are edited today. A looser change MUST show a diff and its label before saving.
- **FR-035**: No existing function of the review, server and settings pages MUST be lost.

### Key Entities

- **Review section**: enabled, default mode, kind holds, server entries.
- **Server entry**: server name, mode, kind holds.
- **Kind**: one of the reviewed content classes.
- **Effective setting**: for a server and a kind: mode, whether held for a person, and the source of each.
- **Review record** (unchanged, not in the document): item, definition hash, status, evidence, approver, time.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: Across data directories covering every combination of the four old fields (at least 24 cases), the migrated build makes the same hold-or-admit decision as the previous release for every item of a fixed set of tool lists (0 differences).
- **SC-002**: Across a fuzzed set of at least 200 broken policy files, no server is ever treated more loosely than under the last accepted revision.
- **SC-003**: 100% of attempts to loosen review over MCP, through every MCP tool that can reach a review setting, end as a proposal or a refusal, and 0 take effect.
- **SC-004**: Every change of a review setting, through every door, produces exactly one `policy_change` row that names what changed.
- **SC-005**: The previous release started on a migrated install treats every server the same or more strictly (0 looser cases across the SC-001 directories).
- **SC-006**: A user can answer "why was this tool admitted without me?" in one command or one click, and the answer names a setting they can find in the policy file.
- **SC-007**: Every existing door for trust modes passes its current tests unchanged.

## Delivery order

1. The section, validation, the effective-setting resolver and its use at every reader of the old fields (FR-001 to FR-008, FR-028, FR-029), behind the migration.
2. Migration, mirror, downgrade test, fail-closed behaviour (FR-009 to FR-018).
3. Write path: labels, the MCP proposal rule, existing doors writing the document, rename (FR-019 to FR-027).
4. Kind holds (FR-005, FR-006, FR-031).
5. Explanation and activity (FR-030, FR-032, FR-033).
6. Web UI (FR-034, FR-035) and documentation.

Slices 1 and 2 ship together: neither is safe alone.

## Assumptions

- The mode the previous release resolves for a server is a pure function of the four old fields, so the migration can be tested by table.
- Spec 149's proposal machinery can carry a change that touches no profile.
- The Spec 150 server restriction, if it ships first, shares the mirror and `requires` code with this spec; neither depends on the other's behaviour.
- A server's admitted state stays a per-server decision recorded outside the document, so "fully defined as text" means the rules, not each approval.

## Open Questions for the Plan

1. Field names, the `requires` feature name and the kind names.
2. Which release is the supported downgrade target for FR-015.
3. The complete list of readers of `quarantine_enabled` and of trust-mode resolution (FR-029), and of MCP tools that can set a mode (FR-021).
4. How the Web UI presents a proposal that changes review and no profile.
5. Whether `policy explain` is extended or a `review explain` command is added (FR-030).

## Commit Message Conventions *(mandatory)*

When committing changes for this feature, follow these guidelines:

### Issue References
- ✅ **Use**: `Related #[issue-number]` - Links the commit to the issue without auto-closing
- ❌ **Do NOT use**: `Fixes #[issue-number]`, `Closes #[issue-number]`, `Resolves #[issue-number]` - These auto-close issues on merge

**Rationale**: Issues should only be closed manually after verification and testing in production, not automatically on merge.

### Co-Authorship
- ❌ **Do NOT include**: `Co-Authored-By: Claude <noreply@anthropic.com>`
- ❌ **Do NOT include**: "🤖 Generated with [Claude Code](https://claude.com/claude-code)"

**Rationale**: Commit authorship should reflect the human contributors, not the AI tools used.

### Example Commit Message
```
feat(policy): [brief description of change]

Related #[issue-number]

[Detailed description of what was changed and why]

## Changes
- [Bulleted list of key changes]

## Testing
- [Test results summary]
```
