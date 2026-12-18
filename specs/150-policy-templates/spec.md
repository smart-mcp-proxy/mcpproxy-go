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
- One language addition: a per-server restriction inside a profile (see "The server restriction"). It carries a stated tier per tool, a cap for that server and the refusal of tools it does not name.
- A repeatable check that compares each template with the current release of its server.

Out of scope:

- Fetching templates from the network, a separate template repository, signatures and version pins for templates (Phase 2).
- Templates contributed and loaded from the user's own directory. (A user can already write policy by hand.)
- Rules that depend on what else is in the session (combinations of servers).
- Automatic application of any template or template update.
- Server edition specifics (per-user templates, organisation-wide catalogues).

## Definitions

- **Template**: a reviewed description of one MCP server's tools for policy purposes. It is data. It is not part of the policy until applied.
- **Preset**: a named level inside a template. Every template has `read-only`. A template may add `guarded-write` (reads plus writes behind argument rules) and others. A preset says the cap for the server and which rules are added.
- **Parameter**: a blank in a template that the user fills in when applying, such as the allowed repositories or directory prefixes.
- **Fragment**: what a template adds to one profile for one server: one server restriction and rules that select only that server's tools. A fragment never replaces the profile and never changes what the profile allows on another server.
- **Reviewed tool set**: the tool definitions (name and hash) the template author looked at, with the server release they came from and the review date.
- **Drift**: a difference between the reviewed tool set and the tools the user's server offers now: a tool the template does not know, a tool that is gone, or a tool whose definition changed.
- **Provenance**: the record that a fragment in the policy came from a template: the template id, version and preset, the parameter values given, and the reviewed tool set of that version.

### The server restriction

Three facts about today's language stop a template from doing its job:

- A profile's `classify` entry applies only to a tool that has no annotations; for an annotated tool the annotations decide the tier. A server that marks a deleting tool as read-only passes a read cap.
- `max_tier` is one cap for the whole profile. A read-only GitHub fragment cannot lower it without also cutting Slack writes in the same profile.
- An `allow` rule lifts the cap. A profile that already has `allow gh:*` would keep every GitHub write reachable after a read-only fragment.

This spec therefore adds one thing to a profile: a **server restriction**, at most one per server. The plan fixes its form and field names. Its behaviour is fixed here:

1. **Stated tiers, stricter wins.** The restriction states a tier for named tools. A tool's **effective tier** is the highest-risk of the stated tier, the tier its annotations imply and the tier the profile already gives it through a `classify` entry or `unannotated: as_write` / `as_read`. A statement can raise a tool's tier; it never lowers it. The effective tier is the tool's tier everywhere a tier is used: profile admission, the token-permission check, the `call_tool_read|write|destructive` variant, listing, `match: {tier}` selectors and `tool.tier` in conditions.
2. **Unnamed tools are refused.** A tool of that server that the restriction does not name is refused, whatever its annotations say.
3. **A cap for that server.** The restriction has its own highest tier. A tool whose effective tier is above it is refused. The profile's `max_tier` still applies as well; the lower of the two decides.
4. **It only refuses.** Points 2 and 3 are checked in the refusing step, with `deny` and `require`, before any `allow` rule is looked at. No `allow` rule, conditional or not, admits a call the restriction refuses. A restriction never admits a call another gate refuses.
5. **No restriction, no change.** A profile without a restriction for a server treats that server exactly as today.

The restriction is a feature named in `requires`, so an older build that knows policy files refuses the document.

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
hash_version: 4                 # the tool-approval hash algorithm the hashes below use
tools:                          # every tool the author reviewed, with its tier and reviewed hash
  search_code:      {tier: read,        hash: "sha256:…"}
  create_issue:     {tier: write,       hash: "sha256:…"}
  delete_repository: {tier: destructive, hash: "sha256:…"}
presets:
  read-only:
    server_cap: read
  guarded-write:
    server_cap: write
    rules:
      - {id: repos-only, effect: require, tools: ["{server}:create_issue", "{server}:push_files"],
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
4. **Given** a server whose tool `purge_all` is annotated read-only but the template lists it as `destructive`, **When** an agent calls it under the `read-only` preset, **Then** it is refused, also when the profile has an `allow` rule that selects it.
5. **Given** a server that offers a tool the template does not know, annotated read-only, **When** an agent calls it under the preset, **Then** it is refused, and the drift report lists that tool as unknown.
6. **Given** an agent with permission to propose, **When** it applies a preset to its own profile and any part of the change widens, **Then** nothing changes, no part is applied, and one proposal is created that names the template; **When** an administrator approves it, **Then** the whole change applies on the revision it was made against.
7. **Given** a profile that lets Slack writes through and a GitHub server in the same profile, **When** the GitHub `read-only` preset is applied, **Then** GitHub writes are refused and Slack writes go through as before.
8. **Given** a token limited to read calls and a `guarded-write` preset, **When** the token calls a tool the template lists as `write` and the server annotates as read-only, **Then** the call is refused by the token's permission.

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
5. **Given** the filesystem template and a directory parameter, **When** applied, **Then** every tool that takes a path is covered by a path rule, including tools with a differently named path argument (source and destination of a move). The template's notes say that paths are compared as text and that symlinks are the server's to confine (Spec 149).

---

### User Story 4 - See drift before and after applying (Priority: P2)

A server update adds, removes or changes tools. The user wants to know what their template-based policy no longer covers.

**Why this priority**: Staleness is the main way a template misleads. It must be visible, but the policy stays safe without it because unknown tools are refused.

**Independent Test**: Apply a template, then change the fixture server's tool list in three ways (add, remove, change a definition) and read the drift report.

**Acceptance Scenarios**:

1. **Given** an applied template, **When** the server adds a tool, also after an upgrade to a build whose newer template knows that tool, **Then** the tool is refused under the profile, and the drift report and the server's attention state list it to an administrator as "not covered by the template".
2. **Given** an applied template, **When** a tool's definition changes, **Then** the stated tier still applies under the stricter-tier rule and the drift report lists it as "changed since review". The report says that this is not a hold: whether the changed tool is callable is decided by the tool-approval review (Spec 032) as today.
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
3. **Given** a rule, a stated tier or the server cap that the user edited or deleted, **When** they accept the update, **Then** it keeps the user's version unless they choose the template's for that item.
6. **Given** the user deleted the only rule that held a parameter's value, **When** the newer version needs that parameter, **Then** the value given at apply time is offered from provenance, and when provenance is gone the user is asked.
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
2. **Given** an agent with the right to propose on its own profile, **When** it submits a template for that profile, **Then** the change is taken as a whole: it applies at once only when every part narrows, and otherwise all of it waits as one proposal.
4. **Given** an agent with the right to propose, **When** it previews a template for a profile that is not its own, **Then** it is refused.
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
- The profile's `max_tier` is lower than the preset's cap: applying never raises `max_tier`. The preview says that the profile's cap keeps the preset's higher tiers out of reach.
- The profile has `allow` rules that select the templated server's tools: the preview lists them and says which calls they no longer admit.
- The profile's server list does not contain the server: the preview shows adding it as a widening change.
- The profile uses the "all servers" scope (issue #2315): a template fragment applies to its one server only.
- Downgrade after applying: a build that knows policy files but not this feature refuses the policy as Spec 149 defines. A build from before policy files reads the mirror in the configuration file; FR-015a keeps that mirror from admitting more.
- The server is disconnected or quarantined when applying: preview works from the reviewed set and says that drift could not be checked; apply is allowed and states the same.
- A template lists a tool as `read` and the server annotates it `destructive`: the tool is treated as `destructive` and the drift report says the two disagree.
- The policy file is edited by hand and provenance is removed: the rules keep working; only update offers stop.
- A parameter value contains characters with a meaning in YAML or in patterns: it is written as a literal and never interpreted as a pattern unless the parameter is declared as one.
- The built-in template set changes between builds and a template is removed: applied fragments stay; the list shows "no longer shipped" for that provenance.

## Requirements *(mandatory)*

### Functional Requirements

#### Template content

- **FR-001**: A template MUST describe exactly one MCP server product and MUST carry an id, a version that increases with every published change, a title, a review date and the server release it was reviewed against.
- **FR-002**: A template MUST state a tier (`read`, `write` or `destructive`) for every tool in its reviewed tool set. A template with a tool that has no tier MUST fail validation.
- **FR-003**: A template MUST record, for every reviewed tool, the hash of the reviewed definition, computed the same way the tool-approval review computes it, and the version of that hash algorithm, so a later build can still compare.
- **FR-004**: A template MUST have a `read-only` preset. It MAY have more. Each preset MUST state the highest tier it lets through and the rules it adds.
- **FR-005**: Template rules MUST use only the rule kinds and matchers of the policy language in force. A template MUST NOT contain anything the policy document cannot express.
- **FR-006**: A template MAY declare parameters with a name, a type, a description and an example. A parameter MUST NOT have a default value that makes a rule match everything.
- **FR-007**: A template MUST carry notes that say what it does not cover. The notes MUST be shown on show, preview and apply.
- **FR-008**: A template MUST carry identity hints (such as URL host, package name or image name). Hints MUST be used only to suggest a template; a template MUST NOT be applied because a hint matched.
- **FR-009**: A template MUST NOT contain a server name. The server name comes from the user's configuration at apply time.
- **FR-010**: The template format MUST carry its own format version, and a build MUST refuse a template whose format version it does not know.

#### The server restriction

- **FR-011**: A profile MUST be able to carry at most one server restriction per server, with a tier stated per named tool, a cap for that server, and the refusal of tools it does not name. A restriction for a server outside the profile's servers MUST be a validation error.
- **FR-012**: A tool's effective tier MUST be the highest-risk of the stated tier, the tier its annotations imply and the tier the profile already gives it through a `classify` entry or its `unannotated` handling, so that adding a restriction never lowers the tier a tool had in that profile. It MUST be used by every reader of a tool's tier: profile admission, the token-permission check, the call-variant check, listing and search, `match: {tier}` selectors, `tool.tier` in conditions, `policy explain` and the effective-tools view.
- **FR-013**: A tool the restriction does not name, and a tool whose effective tier is above the restriction's cap, MUST be refused in the refusing step, before any `allow` rule is considered, on every door that lists or dispatches a tool. No `allow` rule MUST admit such a call.
- **FR-014**: The restriction MUST be a feature named in `requires`. A document that uses it without naming it MUST fail validation with a message that names the feature. A build that does not know the feature MUST refuse the document.
- **FR-015**: A profile without a restriction for a server MUST decide every call to that server exactly as before.
- **FR-015a**: The mirror of the policy written into the configuration file for builds from before policy files MUST NOT let through a call the restriction refuses. Where the old format cannot express a restriction, the server MUST be left out of the mirrored profile.
- **FR-015b**: For each server that both profiles can reach, the binding guard MUST treat a profile reachable without a credential as wider than a bound profile when the bound profile has a server restriction that the other lacks or has in a weaker form (a higher cap, a lower stated tier, or a named tool the bound one does not name). A server the unauthenticated profile cannot reach MUST NOT count.
- **FR-015c**: Lowering a restriction's cap or removing a named tool MUST be labelled narrowing. Raising a cap, naming a further tool and removing a restriction MUST be labelled widening. Adding a restriction or changing a stated tier changes effective tiers, which other rules may read; it MUST be labelled narrowing only when no rule of the profile that can select a tool of that server selects by tier (`match: {tier}`) or reads `tool.tier` in a condition, and widening otherwise. Lowering a stated tier MUST always be labelled widening. Whatever the kind of change, it MUST be labelled widening when any call to a tool of that server that the profile refused or hid before could be admitted after it, for example an unannotated tool refused under `unannotated: deny` that the restriction now names.
- **FR-015d**: `policy explain`, the refusal and the activity row for a call refused by a restriction MUST say whether the tool was unnamed or above the server's cap, and MUST NOT disclose more to the caller than Spec 149 allows.

#### Listing, showing, preview

- **FR-016**: Users MUST be able to list templates, with for each configured server the templates suggested for it, and for each applied template its version and whether a newer one exists.
- **FR-017**: Users MUST be able to show a template in full (FR-001 to FR-008) without a matching server configured.
- **FR-018**: Users MUST be able to preview applying a preset to a profile and server. The preview MUST show the policy diff, the label narrowing or widening for each part, the drift report, the notes and the starting-point statement, and MUST write nothing.
- **FR-019**: List, show and preview MUST be available on the CLI, REST, the MCP `policy` tool and the Web UI with the same content.
- **FR-020**: A caller that is not an administrator MUST be able to preview and read drift only for its own profile and only for a server that both its credential and that profile let it see; for any other server the answer MUST be the same as for a server that does not exist. Its preview MUST show only the fragment it would submit, that change's label, the template's notes and, where it applies, the poor-fit warning of FR-037, as Spec 149 shows a proposer only the effect of its own operations, and MUST NOT show the profile's existing rules, their ids or their argument values. Its drift report MUST name only tools it can see under that profile and MUST NOT give a count or any other sign of the rest.

#### Applying

- **FR-021**: Applying MUST go through the same write path as any policy change: revision check, validation, activity row, and for a non-administrator or any MCP caller the proposal rule for widening changes. One apply is one change: it is applied whole or becomes one proposal, never partly applied.
- **FR-021a**: Applying a template MUST be its own operation for a caller that may only propose. Such a caller MAY submit it for its own profile only, although it contains a server restriction, which that caller cannot otherwise write. The right to submit it MUST be the existing right to propose; no new right is added.
- **FR-022**: Applying MUST add a fragment to one named profile for one named server. It MUST NOT change other profiles, bindings, the profile's `max_tier`, its handling of unannotated tools, its capabilities, or any rule that selects another server's tools. Fragment rules MUST select only tools of the named server.
- **FR-023**: Applying MUST refuse when a required parameter is missing, when a value has the wrong type, or when a value makes a rule match everything, and MUST say which.
- **FR-024**: Applied rules MUST be ordinary rules: readable in the file, editable by every door, explainable and suggestible like hand-written ones.
- **FR-025**: Rule ids from a template MUST be stable across versions of that template and MUST be unique within the profile for that server, so two servers using the same template in one profile do not collide.
- **FR-026**: Applying MUST record provenance for the fragment: template id, version, preset, server, the parameter values given and the reviewed tool set (names, hashes and the hash algorithm version) of the applied version. Losing provenance MUST NOT change enforcement.
- **FR-027**: The activity row for an apply MUST name the template, version and preset, and MUST NOT contain parameter values that Spec 149 would not put in a policy-change row.
- **FR-028**: A preview MUST show as a widening part: adding the server to the profile, and replacing an existing restriction by a weaker one. For an administrator it MUST list existing `allow` rules that select the server's tools and say that the restriction takes precedence over them; for any other caller FR-020 applies and those rules are not shown.
- **FR-029**: Nothing MUST apply a template or a template update without a request from a caller.

#### The built-in set

- **FR-030**: The first release MUST include templates for at least six servers: GitHub, filesystem, Slack, Notion, Postgres and Playwright. Further templates are chosen by the popularity ranking the registry already provides.
- **FR-031**: Built-in templates MUST be part of the binary. Listing, showing and applying MUST work with no network.
- **FR-032**: Every built-in template MUST pass the repository's validation (User Story 8, scenario 3) in the normal test run.
- **FR-033**: The format and loading MUST allow a later signed, fetched template set to replace or extend the built-in one without changing template files or applied policies.

#### Drift

- **FR-034a**: After applying, drift MUST be measured against the reviewed tool set stored in provenance and the tools the policy's restriction names, not against the template the current build ships. A tool that only a newer shipped template knows MUST be reported as not covered, with the newer template named as the fix.
- **FR-034**: The drift report MUST list, for a template and a live server: tools the template does not know, reviewed tools the server does not offer, tools whose definition differs from the reviewed one, and tools where the template's tier and the annotations disagree.
- **FR-035**: The drift report MUST be available before applying (in the preview) and at any time after, on all four surfaces.
- **FR-036**: A tool not covered by an applied template MUST be visible to an administrator as needing attention, with the action "review and classify" or "take the newer template".
- **FR-037**: When fewer than half of the live server's tools are in the reviewed set, preview and apply MUST warn that the template probably does not fit, and apply MUST need an explicit confirmation. For a caller that is not an administrator, both the warning and the confirmation MUST be computed over the tools that caller can see.
- **FR-038**: Drift MUST NOT change enforcement by itself, and a drift entry is not a review hold. Unknown tools are refused by FR-013; changed tools keep the effective tier of FR-012; whether a changed tool is callable stays with the tool-approval review.

#### Updates to an applied template

- **FR-039**: When a build ships a newer version of an applied template, the system MUST offer it and MUST NOT change the policy.
- **FR-040**: The offer MUST show a diff from the current policy, mark parts as narrowing or widening, and mark rules the user edited or removed since applying.
- **FR-041**: Accepting an update MUST by default keep the user's version of every edited or removed rule, stated tier and server cap. The template's version of such an item MUST be taken only when the user chooses it for that item, and a choice that lowers a stated tier or raises a cap MUST be shown as a widening part.
- **FR-042**: The user MUST be able to dismiss an offer for a version; it MUST NOT return for that version.
- **FR-043**: Parameter values given at apply time MUST be reused for the update preview, read from provenance. The user MUST be asked for a value when the parameter is new or provenance does not hold it.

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
- **Fragment**: the server restriction and rules a preset yields for one profile and one server after parameters are filled in.
- **Provenance record**: profile, server, template id, version, preset, parameter values, reviewed tool set of the applied version with its hash algorithm version, time applied, dismissed update versions.
- **Server restriction**: per profile and server: stated tier per named tool, cap for the server.
- **Drift report**: per template and server: unknown, missing, changed and disagreeing tools, and whether the live tool list could be read.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A user with a matching server reaches an enforced read-only profile for it in under two minutes and with at most three commands or one Web UI flow, without opening the policy file.
- **SC-002**: Under every preset of every built-in template, a test server that marks all its tools as read-only gets no call through that the template lists above the preset's cap (0 of N), also when the profile holds an `allow` rule for every tool of that server and the caller's token is limited to read calls.
- **SC-003**: Under every preset, 100% of calls to a tool the template does not name are refused, whatever the tool's annotations.
- **SC-004**: For each built-in template, at least 90% of the tools of the reviewed server release have a tier in the template at release time, and 100% of the reviewed tools do.
- **SC-005**: After an update is accepted, 100% of the rules the user edited or removed keep the user's version unless the user chose otherwise.
- **SC-006**: Within 60 days of the release, the share of installs with at least one policy that has template provenance is measurable from anonymous telemetry, and the figure is reported in the tracking issue. This needs one new count (policies with template provenance, per template id, no parameters or rule content) among installs that have telemetry on. (No threshold: the research gives no baseline.)
- **SC-007**: A change in a server's tool list is reported by the scheduled check within 7 days of the server's release.
- **SC-008**: A person who has not used policies before applies the filesystem `guarded-write` preset to one directory using only the documentation, and a write outside that directory is refused.
- **SC-009**: A profile that uses no template and none of the new features decides every call of the Spec 149 enforcement matrix as before (0 differences).

## Delivery order

1. The server restriction (FR-011 to FR-015d) with its `requires` feature: enforcement on every door, effective tier in every reader, the mirror, the binding guard, explain and refusals.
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
- Issue #2315 ("all servers" scope) lands independently; this spec depends on it only for the edge case named above.

## Open Questions for the Plan

1. The form and field names of the server restriction and its `requires` feature name.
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
