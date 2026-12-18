# Feature Specification: Policy templates for popular MCP servers

**Feature Branch**: `150-policy-templates`
**Created**: 2026-12-18
**Status**: Draft
**Input**: Research run of 2026-12-18 on how other projects ship curated policies (summary in "Research basis" below) and the maintainer decisions listed below.

**Related**: Spec 149 (policy document `mcpproxy.policy/v1`: profiles, rules, proposals, `requires`), Spec 108 (profiles v3: tiers, `classify`, `unannotated`), Spec 032 (tool quarantine and tool hashes), Spec 086 (signed detection-rules bundle with embedded fallback), issue #2315 ("all servers" scope for a profile).

---

## Why

Spec 149 gave mcpproxy a policy language. Writing a good policy for one server is still slow work that every user repeats:

1. **Each tool must be sorted by risk.** The GitHub server has dozens of tools. Deciding which read, which write and which destroy means reading every definition.
2. **The useful argument rules are not obvious.** "Only these repositories", "only under this directory", "no force push", "no `DROP`" each need the right tool names, argument names and matcher kinds.
3. **Annotations cannot be trusted for this.** The MCP project and OWASP both state that tool annotations are hints a server can set wrongly. A profile that takes every tier from annotations is only as good as the server's honesty.

A template is this work done once, reviewed, and shipped with mcpproxy: for one well-known MCP server, the tier of every tool and a small set of argument rules with blanks the user fills in.

## Maintainer decisions (2026-12-18, not reopened by this spec)

| # | Decision |
|---|---|
| D1 | Templates are starting points, not security guarantees. Every surface says so. |
| D2 | Phase 1 ships templates as files in the mcpproxy repository, built into the binary. No network fetch. |
| D3 | A template states the tier of each tool itself. It never takes a tier from the server's annotations. |
| D4 | Applying a template is a policy change like any other: shown as a diff, and a widening change from an agent becomes a proposal. |
| D5 | A template is copied into the policy once. After that the rules are the user's. A newer template is offered as a suggested diff and never overwrites. |
| D6 | Phase 2 (a separate repository with signed updates) is out of scope. The template format must not need to change for it. |
| D7 | Personal edition first. No new dependencies. |

## Research basis

- No surveyed MCP gateway ships a curated per-server, tool-level policy library. ToolHive ships per-server sandbox defaults (network and file access), Docker MCP Gateway ships profiles that group servers, and Microsoft's design for signed policy bundles (agent-governance-toolkit ADR-0029) is a proposal.
- The MCP project blog (2026-03-16) and the OWASP MCP Security Cheat Sheet both say annotations are untrusted hints and recommend pinning reviewed tool definitions by hash.
- A tool's risk also depends on what else is in the session (private data, untrusted content, an outbound channel). A per-server template cannot see that.
- The research found no adoption figures for any template system. The value claim in this spec is a judgement, and SC-006 exists to measure it.

## Scope Boundary

In scope:

- A template format: one file per MCP server, with server identity hints, one or more presets, a tier for every tool, argument rules with parameters, and the tool definitions it was written against.
- A first set of templates built into the binary (see FR-030).
- List, show, preview and apply over the CLI, REST, the MCP `policy` tool and the Web UI.
- A drift report: how the live server's tools differ from the ones the template was written against.
- A record of which template was applied where, and a suggested diff when a newer template exists.
- One language addition, if the plan confirms it is needed: a way for a profile to set a tool's tier that is stricter than the tool's own annotations, and to refuse tools of a server that the profile does not name (see "The annotation gap").
- A repeatable check that compares each template with the current release of its server.

Out of scope:

- Fetching templates from the network, a separate template repository, signatures and version pins for templates (Phase 2).
- Templates contributed and loaded from the user's own directory. (A user can already write policy by hand.)
- Rules that depend on what else is in the session (combinations of servers).
- Automatic application of any template or template update.
- Server edition specifics (per-user templates, organisation-wide catalogues).

## Definitions

- **Template**: a reviewed description of one MCP server's tools for policy purposes. It is data. It is not part of the policy until applied.
- **Preset**: a named level inside a template. Every template has `read-only`. A template may add `guarded-write` (reads plus writes behind argument rules) and others. A preset says which tiers are reachable and which rules are added.
- **Parameter**: a blank in a template that the user fills in when applying, such as the allowed repositories or directory prefixes.
- **Fragment**: what a template adds to one profile for one server: tier entries and rules. A fragment never replaces the profile.
- **Reviewed tool set**: the tool definitions (name and hash) the template author looked at, with the server release they came from and the review date.
- **Drift**: a difference between the reviewed tool set and the tools the user's server offers now: a tool the template does not know, a tool that is gone, or a tool whose definition changed.
- **Provenance**: the record that a rule or tier entry in the policy came from a template, with the template id, version and preset.

### The annotation gap

Today a profile's `classify` entry applies only to a tool that has no annotations; for an annotated tool the annotations decide the tier. A tool unknown to the profile that carries annotations is admitted or hidden by those annotations alone. So with today's language a template cannot fulfil D3: a server that marks a deleting tool as read-only would pass a `read-only` preset.

This spec therefore requires two behaviours, and leaves the form to the plan:

1. **Stricter tier wins.** When a profile states a tier for a tool, and the tool's annotations imply a different tier, the higher-risk of the two applies. A profile statement can raise a tool's tier above its annotations; it never lowers it.
2. **Unknown tools of a templated server are refused by default.** A profile can say that, for a named server, a tool it does not name is refused whatever its annotations say.

Both are new language features and are listed in `requires`, so an older build refuses the document (Spec 149 FR for unknown features).

### What a template looks like

Illustration only; the plan fixes the exact field names.

```yaml
template: mcpproxy.policy-template/v1
id: github
version: 3
title: "GitHub (official remote server)"
reviewed: {date: 2026-12-10, server_release: "v0.24.1"}
identity:                       # hints for suggesting this template; never applied without confirmation
  - {url_host: api.githubcopilot.com}
  - {package: "@github/github-mcp-server"}
  - {image: "ghcr.io/github/github-mcp-server"}
parameters:
  repos: {type: string_list, required_by: [guarded-write], example: ["acme/app"],
          description: "Repositories the agent may change, as owner/name"}
tools:                          # every tool the author reviewed, with its tier and reviewed hash
  search_code:      {tier: read,        hash: "sha256:…"}
  create_issue:     {tier: write,       hash: "sha256:…"}
  delete_repository: {tier: destructive, hash: "sha256:…"}
presets:
  read-only:
    max_tier: read
  guarded-write:
    max_tier: write
    rules:
      - {id: repos-only, effect: require, tools: ["{server}:*"], match_tier: write,
         args: {repo: {one_of: "{repos}"}}}
      - {id: no-force-push, effect: deny, tools: ["{server}:push_files"], args: {force: {equals: true}}}
notes:
  - "Does not restrict which repositories can be read. Use a fine-grained token for that."
```

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Find and read a template (Priority: P1)

A user who runs the GitHub and filesystem servers wants to know whether mcpproxy has a ready policy for them and what it would do.

**Why this priority**: Nothing else works until a user can see what is offered and judge it.

**Independent Test**: With two configured servers, one of which matches a built-in template, list templates and show one; no policy changes.

**Acceptance Scenarios**:

1. **Given** a configured server whose URL or package matches a template's identity hints, **When** the user lists templates, **Then** the list shows that template as suggested for that server and the others as available.
2. **Given** any template, **When** the user shows it, **Then** they see its presets, parameters, the tier of every tool, its rules in plain words, its review date and server release, its notes on what it does not cover, and the statement that it is a starting point.
3. **Given** a server that matches no template, **When** the user lists templates, **Then** no template is suggested for it and nothing is said to be wrong.
4. **Given** a server the user named `gh`, **When** it matches the GitHub template, **Then** the suggestion names `gh`, and every command shown uses `gh`.

---

### User Story 2 - Apply a read-only preset to a server (Priority: P1)

A user wants an agent to read GitHub and nothing else, without sorting the tools by hand.

**Why this priority**: This is the smallest complete use of a template and needs no parameters.

**Independent Test**: Apply the `read-only` preset of a template to a profile for a matching fixture server; reads go through, writes are refused with the rule or tier named, and a tool that falsely declares itself read-only is refused.

**Acceptance Scenarios**:

1. **Given** a profile and a matching server, **When** the user previews the `read-only` preset, **Then** they see the exact change to the policy as a diff, whether it widens or narrows, and the drift report, and nothing is written.
2. **Given** the preview, **When** an administrator applies it from the CLI or the Web UI, **Then** the policy gets a new revision that contains the fragment, and the change is in the activity log as a policy change that names the template, version and preset.
3. **Given** the applied preset, **When** an agent calls a tool the template lists as `read`, **Then** the call goes through; **When** it calls one listed as `write` or `destructive`, **Then** it is refused before reaching the server.
4. **Given** a server whose tool `purge_all` is annotated read-only but the template lists it as `destructive`, **When** an agent calls it under the `read-only` preset, **Then** it is refused.
5. **Given** a server that offers a tool the template does not know, annotated read-only, **When** an agent calls it under the preset, **Then** it is refused, and the drift report lists that tool as unknown.
6. **Given** an agent with permission to propose, **When** it applies a preset that widens its profile, **Then** nothing changes and a proposal is created that names the template; **When** an administrator approves it, **Then** it applies on the revision it was made against.

---

### User Story 3 - Apply a preset with argument rules (Priority: P1)

A user wants an agent to write to two repositories and one directory, and nowhere else.

**Why this priority**: Argument rules are where a template saves the most work and where Spec 149 has its value.

**Independent Test**: Apply `guarded-write` with a list of repositories; a write to a listed repository passes, a write to another is refused naming the template's rule.

**Acceptance Scenarios**:

1. **Given** a preset with a required parameter, **When** the user applies it without a value, **Then** it is refused, and the message names the parameter, its meaning and an example.
2. **Given** a value that would make a rule meaningless (an empty list, the root directory `/`, a pattern that matches everything), **When** the user applies it, **Then** it is refused with the reason.
3. **Given** valid values, **When** the preset is applied, **Then** the rules in the policy contain those values as literals, and the policy file reads as if written by hand.
4. **Given** the applied preset, **When** an agent writes outside the given values, **Then** the refusal names the rule id, and "Fix this" and `policy suggest` work on it as on any rule.
5. **Given** the filesystem template and a directory parameter, **When** applied, **Then** every tool that takes a path is covered by a path rule, including tools with a differently named path argument (source and destination of a move).

---

### User Story 4 - See drift before and after applying (Priority: P2)

A server update adds, removes or changes tools. The user wants to know what their template-based policy no longer covers.

**Why this priority**: Staleness is the main way a template misleads. It must be visible, but the policy stays safe without it because unknown tools are refused.

**Independent Test**: Apply a template, then change the fixture server's tool list in three ways (add, remove, change a definition) and read the drift report.

**Acceptance Scenarios**:

1. **Given** an applied template, **When** the server adds a tool, **Then** the tool is refused under the profile, and the drift report and the server's attention state list it as "not covered by the template".
2. **Given** an applied template, **When** a tool's definition changes, **Then** the tier from the template still applies under the stricter-tier rule, the drift report lists it as "changed since review", and the existing tool-approval review (Spec 032) is unaffected.
3. **Given** an applied template, **When** a tool is removed from the server, **Then** the drift report lists the entry as unused and nothing is refused because of it.
4. **Given** no drift, **When** the user asks for the report, **Then** it says the server's tools match the reviewed set and gives the review date.
5. **Given** a template whose reviewed tool set matches less than half of the live server's tools, **When** the user previews it, **Then** the preview warns that this is probably a different server or a much newer release, and applying needs an explicit confirmation.

---

### User Story 5 - Take a newer template without losing edits (Priority: P2)

After an upgrade, mcpproxy ships version 4 of the GitHub template. The user applied version 3 and then changed two rules by hand.

**Why this priority**: Without this, applied templates go stale silently or updates destroy the user's work. It is not needed for first use.

**Independent Test**: Apply version N, edit one template rule and delete another, install a build with version N+1, and review the suggested diff.

**Acceptance Scenarios**:

1. **Given** an applied template and a newer built-in version, **When** the user lists templates or opens the profile, **Then** an update is offered and nothing has changed in the policy.
2. **Given** the offer, **When** the user opens it, **Then** they see a diff from their current policy to the new fragment, with each part marked as narrowing or widening, and their hand-edited rules marked as theirs.
3. **Given** a rule the user edited or deleted, **When** they accept the update, **Then** that rule keeps the user's version unless they choose the template's for that rule.
4. **Given** the offer, **When** the user dismisses it, **Then** it is not offered again for that version.
5. **Given** an update, **When** an agent accepts it and any part widens, **Then** it becomes a proposal.

---

### User Story 6 - Use templates from the Web UI (Priority: P2)

A user who manages profiles in the browser wants to start a profile from a template there.

**Why this priority**: The Web UI is the main editor for most personal-edition users, but the CLI proves the feature first.

**Independent Test**: In the profile editor, add a server from a template, fill parameters, review the diff, save, and see the rules in the rule editor.

**Acceptance Scenarios**:

1. **Given** the profile editor with a server that matches a template, **When** the user opens that server's section, **Then** a "Start from template" action is shown with the template's title and review date.
2. **Given** the action, **When** the user picks a preset and fills the parameters, **Then** the diff, the drift report and the starting-point notice are shown before the save button.
3. **Given** a saved fragment, **When** the user opens the rule editor, **Then** template rules look and edit like any rule and carry a "from template" mark with the template name and version.
4. **Given** the existing profile and policy pages, **When** this feature is added, **Then** no existing function of those pages is lost.

---

### User Story 7 - An agent sets up policy from templates (Priority: P3)

An agent asked to "lock down my GitHub access" finds the template and proposes it.

**Why this priority**: It follows from the first stories once the MCP door exists.

**Independent Test**: Through the MCP `policy` tool, list templates, preview one and submit it; a widening submission yields a proposal id.

**Acceptance Scenarios**:

1. **Given** an agent with the right to read policy, **When** it lists templates, **Then** it gets the same list and suggestions as the CLI, limited to the servers it can see.
2. **Given** an agent with the right to propose on its own profile, **When** it submits a template for that profile, **Then** narrowing parts apply and widening parts wait as a proposal, as for any change in Spec 149.
3. **Given** an agent without those rights, **When** it tries to apply, **Then** it is refused as for any policy write.

---

### User Story 8 - Maintainers keep templates current (Priority: P3)

The maintainer wants to learn that the Slack server changed its tools without checking by hand.

**Why this priority**: It decides whether the template set stays trustworthy, but it is not a user-facing function.

**Independent Test**: Run the check against a fixture server whose tools differ from a template; it reports the differences and exits non-zero.

**Acceptance Scenarios**:

1. **Given** the template set, **When** the check runs against the current release of each server, **Then** it lists added, removed and changed tools per template.
2. **Given** a difference, **When** the check runs on its schedule, **Then** one issue per template is opened or updated, and no template changes by itself.
3. **Given** a template file, **When** the repository's tests run, **Then** the file is validated: every preset yields a policy fragment that passes policy validation, every rule names a tool in the reviewed set, and every tool has a tier.

---

### Edge Cases

- Two configured servers match the same template (two GitHub accounts): each is suggested and applied separately, with its own parameters and provenance.
- One server matches two templates (a fork with the same package name): both are suggested and none is preferred; the user picks.
- The same template is applied twice to the same server in one profile: the second apply is shown as an update of the first, not as duplicate rules.
- A template rule id collides with a rule the user already has: apply refuses and names the id; nothing is renamed silently.
- The profile already has a `max_tier` lower than the preset's: the preset never raises it without showing that as a widening change.
- The profile's server list does not contain the server: the preview shows adding it as a widening change.
- The profile uses the "all servers" scope (issue #2315): a template fragment applies to its one server only.
- The user's build is older than the policy file's `requires` features (downgrade after applying): the build refuses the policy as Spec 149 defines; templates add no weaker path.
- The server is disconnected or quarantined when applying: preview works from the reviewed set and says that drift could not be checked; apply is allowed and states the same.
- A template lists a tool as `read` and the server annotates it `destructive`: the tool is treated as `destructive` and the drift report says the two disagree.
- The policy file is edited by hand and provenance is removed: the rules keep working; only update offers stop.
- A parameter value contains characters with a meaning in YAML or in patterns: it is written as a literal and never interpreted as a pattern unless the parameter is declared as one.
- A template has no preset the user's existing cap allows (profile capped at `read`, user asks for `guarded-write`): preview shows the cap change.
- The built-in template set changes between builds and a template is removed: applied fragments stay; the list shows "no longer shipped" for that provenance.

## Requirements *(mandatory)*

### Functional Requirements

#### Template content

- **FR-001**: A template MUST describe exactly one MCP server product and MUST carry an id, a version that increases with every published change, a title, a review date and the server release it was reviewed against.
- **FR-002**: A template MUST state a tier (`read`, `write` or `destructive`) for every tool in its reviewed tool set. A template with a tool that has no tier MUST fail validation.
- **FR-003**: A template MUST record, for every reviewed tool, the hash of the reviewed definition, computed the same way the tool-approval review computes it, so the two can be compared.
- **FR-004**: A template MUST have a `read-only` preset. It MAY have more. Each preset MUST state the highest tier it lets through and the rules it adds.
- **FR-005**: Template rules MUST use only the rule kinds and matchers of the policy language in force. A template MUST NOT contain anything the policy document cannot express.
- **FR-006**: A template MAY declare parameters with a name, a type, a description and an example. A parameter MUST NOT have a default value that makes a rule match everything.
- **FR-007**: A template MUST carry notes that say what it does not cover. The notes MUST be shown on show, preview and apply.
- **FR-008**: A template MUST carry identity hints (such as URL host, package name or image name). Hints MUST be used only to suggest a template; a template MUST NOT be applied because a hint matched.
- **FR-009**: A template MUST NOT contain a server name. The server name comes from the user's configuration at apply time.
- **FR-010**: The template format MUST carry its own format version, and a build MUST refuse a template whose format version it does not know.

#### Tier pinning (the annotation gap)

- **FR-011**: When a profile states a tier for a tool and the tool's annotations imply another, the higher-risk tier MUST apply on every door that lists or dispatches the tool.
- **FR-012**: A profile MUST be able to say, per server, that a tool it does not name is refused whatever the tool's annotations say. Every template preset MUST use this.
- **FR-013**: FR-011 and FR-012 MUST be features named in `requires`. A document that uses them without naming them MUST fail validation with a message that names the feature. A build that does not know the feature MUST refuse the document.
- **FR-014**: A profile that does not use these features MUST behave exactly as before.
- **FR-015**: `policy explain`, the refusal and the activity row for a call refused under FR-011 or FR-012 MUST say which of the two applied and MUST NOT disclose more than Spec 149 allows to the caller.

#### Listing, showing, preview

- **FR-016**: Users MUST be able to list templates, with for each configured server the templates suggested for it, and for each applied template its version and whether a newer one exists.
- **FR-017**: Users MUST be able to show a template in full (FR-001 to FR-008) without a matching server configured.
- **FR-018**: Users MUST be able to preview applying a preset to a profile and server. The preview MUST show the policy diff, the label narrowing or widening for each part, the drift report, the notes and the starting-point statement, and MUST write nothing.
- **FR-019**: List, show and preview MUST be available on the CLI, REST, the MCP `policy` tool and the Web UI with the same content.
- **FR-020**: A caller MUST see suggestions and drift only for servers it is allowed to see.

#### Applying

- **FR-021**: Applying MUST go through the same write path as any policy change: revision check, validation, activity row, and for a non-administrator or any MCP caller the proposal rule for widening changes.
- **FR-022**: Applying MUST add a fragment to one named profile for one named server. It MUST NOT change other profiles, other servers' rules, or bindings.
- **FR-023**: Applying MUST refuse when a required parameter is missing, when a value has the wrong type, or when a value makes a rule match everything, and MUST say which.
- **FR-024**: Applied rules MUST be ordinary rules: readable in the file, editable by every door, explainable and suggestible like hand-written ones.
- **FR-025**: Rule ids from a template MUST be stable across versions of that template and MUST be unique within the profile for that server, so two servers using the same template in one profile do not collide.
- **FR-026**: Applying MUST record provenance: template id, version, preset and server, for the fragment. Losing provenance MUST NOT change enforcement.
- **FR-027**: The activity row for an apply MUST name the template, version and preset, and MUST NOT contain parameter values that Spec 149 would not put in a policy-change row.
- **FR-028**: Applying a preset that would raise a profile's cap, add a server to it or change an existing tier downward MUST show each as a widening part.
- **FR-029**: Nothing MUST apply a template or a template update without a request from a caller.

#### The built-in set

- **FR-030**: The first release MUST include templates for at least six servers: GitHub, filesystem, Slack, Notion, Postgres and Playwright. Further templates are chosen by the popularity ranking the registry already provides.
- **FR-031**: Built-in templates MUST be part of the binary. Listing, showing and applying MUST work with no network.
- **FR-032**: Every built-in template MUST pass the repository's validation (User Story 8, scenario 3) in the normal test run.
- **FR-033**: The format and loading MUST allow a later signed, fetched template set to replace or extend the built-in one without changing template files or applied policies.

#### Drift

- **FR-034**: The drift report MUST list, for a template and a live server: tools the template does not know, reviewed tools the server does not offer, tools whose definition differs from the reviewed one, and tools where the template's tier and the annotations disagree.
- **FR-035**: The drift report MUST be available before applying (in the preview) and at any time after, on all four surfaces.
- **FR-036**: A tool not covered by an applied template MUST be visible to an administrator as needing attention, with the action "review and classify" or "take the newer template".
- **FR-037**: When fewer than half of the live server's tools are in the reviewed set, preview and apply MUST warn that the template probably does not fit, and apply MUST need an explicit confirmation.
- **FR-038**: Drift MUST NOT change enforcement by itself. Unknown tools are refused by FR-012; changed tools keep the stricter tier by FR-011.

#### Updates to an applied template

- **FR-039**: When a build ships a newer version of an applied template, the system MUST offer it and MUST NOT change the policy.
- **FR-040**: The offer MUST show a diff from the current policy, mark parts as narrowing or widening, and mark rules the user edited or removed since applying.
- **FR-041**: Accepting an update MUST keep the user's version of an edited or removed rule unless the user chooses the template's for that rule.
- **FR-042**: The user MUST be able to dismiss an offer for a version; it MUST NOT return for that version.
- **FR-043**: Parameter values given at apply time MUST be reused for the update preview, read from the policy's current rules, so the user is not asked again unless a new parameter exists.

#### Honest labelling

- **FR-044**: Show, preview, apply and the Web UI MUST state that a template is a starting point reviewed against a named server release on a named date, that it does not cover combinations with other servers, and that the user should review the result.
- **FR-045**: No surface MUST call a templated profile "secure", "safe" or "protected".

#### Maintenance

- **FR-046**: The repository MUST contain a check that compares each template with the tool list of the current release of its server and reports added, removed and changed tools.
- **FR-047**: That check MUST be runnable on a schedule and MUST report by opening or updating one issue per template. It MUST NOT change templates.
- **FR-048**: The documentation MUST explain how a template is written and reviewed, including that tiers come from reading the tool's behaviour and never from its annotations.

### Key Entities

- **Template**: id, version, format version, title, review date, server release, identity hints, parameters, reviewed tool set, presets, notes.
- **Reviewed tool**: tool name, tier, reviewed definition hash.
- **Preset**: name, highest tier let through, rules.
- **Parameter**: name, type, description, example, the presets that need it.
- **Fragment**: the tier entries and rules a preset yields for one profile and one server after parameters are filled in.
- **Provenance record**: profile, server, template id, version, preset, time applied, dismissed update versions.
- **Drift report**: per template and server: unknown, missing, changed and disagreeing tools, and whether the live tool list could be read.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A user with a matching server reaches an enforced read-only profile for it in under two minutes and with at most three commands or one Web UI flow, without opening the policy file.
- **SC-002**: Under every preset of every built-in template, a test server that marks all its tools as read-only gets no call through that the template lists above the preset's tier (0 of N).
- **SC-003**: Under every preset, 100% of calls to a tool the template does not name are refused, whatever the tool's annotations.
- **SC-004**: For each built-in template, at least 90% of the tools of the reviewed server release have a tier in the template at release time, and 100% of the reviewed tools do.
- **SC-005**: After an update is accepted, 100% of the rules the user edited or removed keep the user's version unless the user chose otherwise.
- **SC-006**: Within 60 days of the release, the share of installs with at least one policy that has template provenance is measurable from existing anonymous telemetry counts, and the figure is reported in the tracking issue. (No threshold: the research gives no baseline.)
- **SC-007**: A change in a server's tool list is reported by the scheduled check within 7 days of the server's release.
- **SC-008**: A person who has not used policies before applies the filesystem `guarded-write` preset to one directory using only the documentation, and a write outside that directory is refused.
- **SC-009**: A profile that uses no template and none of the new features decides every call of the Spec 149 enforcement matrix as before (0 differences).

## Delivery order

1. Language addition (FR-011 to FR-015) with its `requires` features, enforcement on every door, explain and refusals.
2. Template format, validation, loading of the built-in set, list and show on CLI and REST.
3. Preview and apply with parameters, provenance and the drift report (CLI, REST, MCP).
4. The six templates, each with its review record, and the template tests.
5. Web UI: start from template, diff and drift before save, "from template" marks.
6. Update offers for applied templates.
7. The scheduled drift check and the authoring documentation.

Slices 2 and 4 can start beside slice 1. Slice 3 needs slice 1.

## Assumptions

- The tool-approval hash of Spec 032 is stable enough to compare a reviewed definition with a live one. If its version changes, templates record which hash version they used.
- Server identity hints from URL host, package name and image name cover the six first servers. Where a server has several distributions with different tool sets (GitHub local and remote), each distribution is its own template.
- An administrator on the CLI or Web UI applies directly after the diff, as for any Spec 149 change; the proposal rule applies to agents and to every MCP caller.
- Provenance can be stored without making the policy file unreadable to a build that does not know templates. The plan decides whether it lives in the document or beside it.
- Existing anonymous telemetry can count policies with provenance without sending template parameters or rule content.
- Issue #2315 ("all servers" scope) lands independently; this spec depends on it only for the edge case named above.

## Open Questions for the Plan

1. The form of the language addition: a per-tool tier entry that is honoured for annotated tools when stricter, and a per-server "refuse unnamed tools" switch, or another shape with the same two behaviours. Its `requires` feature names.
2. Where provenance lives: inside the policy document (a new field, which older builds refuse) or in a record beside it.
3. Whether template rule ids carry a fixed prefix and how the server name enters them.
4. Which GitHub, Slack, Notion and Postgres server distributions are reviewed first, by the popularity ranking.
5. How the scheduled check obtains each server's current tool list without credentials for the service behind it.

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
