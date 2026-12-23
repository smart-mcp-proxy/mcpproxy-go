# Feature Specification: Configuration as code

**Feature Branch**: `152-config-as-code`
**Created**: 2026-12-23
**Status**: Approved (decisions D1 to D10, 2026-12-23)
**Input**: Issue #1894 (keep the whole mcpproxy setup in a dotfiles repository, tool approvals included) and the maintainer's answers of 2026-12-23: start from the design "shared file, local file and a lock file", and a copied file may approve tools after one local confirmation.

**Related**: Spec 032 (tool quarantine), Spec 086 (trust modes), Specs 116 and 117 (config commits, incarnations, baseline marker), Specs 119 and 120 (scan mode, structural gate), Spec 149 (policy document), Spec 151 (review settings in the policy document, not built yet), #2122 (sparse config file that keeps comments).

---

## Why

A user wants to keep the mcpproxy setup in git and use it on a second computer. Since #2122 `mcp_config.json` is close to that: it holds only the user's choices, keeps comments, follows an owned symlink and reloads on change. Five gaps remain. They were found by reading the code; none was reproduced on two machines, so each slice starts with a test that shows its gap.

1. **Trust travels, caution does not.** Approving a server writes `"quarantined": false` into the file. On another machine that line admits the server, and its first tool list becomes the baseline: every tool with a clean offline scan is approved, in `manual` mode too. A tool the user switched off, or left pending, on the first machine can be live on the second. The documentation is of two minds: the configuration page recommends the line for servers "you trust everywhere", the quarantine page says not to use it as an approval shortcut.
2. **A pulled file can change what a known server runs.** Approvals belong to the server name and the tool. When a `git pull` changes a server's `command`, it reconnects with the new command and identical tool definitions stay approved.
3. **`policy.yaml` cannot live in a repository.** A write swaps the directory entry, so a symlink becomes a regular file and the repository copy stops updating. The profile mirror in `mcp_config.json` carries a revision number counted per database, so two machines that share both files keep rewriting it.
4. **Machine data lands in the shared file**: a generated `api_key`, the telemetry id and state, quarantine flags.
5. **Some configuration is only in the database**: scanner plugin settings, and which tools are switched off.

## Decisions

| # | Decision | State |
|---|---|---|
| D1 | The files stay the live source of truth: `mcp_config.json` and `policy.yaml`, plus a local override file and a lock file. No export bundle, no plan/apply folder. | Maintainer, 2026-12-23 |
| D2 | A file from another machine may approve tools, after **one local confirmation** tied to a hash of what was shown. The file alone never approves anything. | Maintainer, 2026-12-23 |
| D3 | A file may narrow access at once. It may widen access only after confirmation. | Follows from D2 |
| D4 | The lock is opt-in. Without it, admission, baseline and reload behave as today, for containers and existing setups. | Maintainer, 2026-12-23 |
| D5 | When the local file is in use, mcpproxy writes quarantine flags there and never into the shared file. A `false` that is already in the shared file is still obeyed when the lock is off. | Maintainer, 2026-12-23 |
| D6 | With the lock on, a server definition changed through a file asks again before it runs. | Maintainer, 2026-12-23 |
| D7 | With the lock on, a server dropped by a file edit keeps its records for 7 days, unusable. They come back only for an identical definition. | Maintainer, 2026-12-23 |
| D8 | A headless machine confirms with a CLI command that names the digest. There is no "accept everything" flag. | Maintainer, 2026-12-23 |
| D9 | Personal edition only. | Maintainer, 2026-12-23 |
| D10 | Comments in `policy.yaml` are not preserved by mcpproxy's own writes in this spec. `description` fields are the place for notes. | Maintainer, 2026-12-23 |

The maintainer approved D4 to D10 as proposed on 2026-12-23.

## Threat model

- **In scope**: someone who can change the user's dotfiles repository, or whose dotfiles the user copied. They control every shared file, including the lock file.
- **Out of scope**: a program that already runs as the user on this machine. It can edit the database too.
- **Known limit**: on a machine that never turned the lock on, an attacker who removes the lock file from the repository gets today's behaviour. The setup guide therefore turns the lock on *before* the first start (FR-020).
- **Known limit**: an unpinned package can change its code and keep its tool definitions. Neither review today nor the lock sees that. The guide recommends pinned versions.

## Scope Boundary

In scope: the policy file behind a symlink and a stable mirror; `mcp_config.local.json`; scanner plugin settings in the config file; `tools.lock`; the local confirmation on CLI, REST and Web UI; a setup guide.

Out of scope:

- OAuth tokens, agent tokens and client credentials in any file, also encrypted. Signing in again on a new machine is the accepted cost.
- Syncing `config.db`, activity or scan reports.
- Moving the config to YAML or to `~/.config/mcpproxy`.
- Prompts, skills, server instructions and tool titles in the lock file. On a second machine they are reviewed as today, and FR-032 keeps the lock from making them looser. A later spec may add them.
- A widening change in a pulled `policy.yaml`. Spec 149 treats the file as the administrator and applies it at once. The policy never admits a server or a tool that review holds, so it cannot get around this spec. The confirmation screen says so (FR-029).
- Contents of `scripts/`. Stored scripts keep today's behaviour.
- The server edition, team distribution and signing of lock files.

## Definitions

- **Shared file**: `mcp_config.json`, and through it `policy.yaml` and `tools.lock`.
- **Local file**: `mcp_config.local.json`, for this machine only.
- **Machine-only setting**: a setting whose value makes sense on one machine only. The marking is in the code, next to the setting.
- **Guarded setting**: a setting whose change can start a program, expose mcpproxy, or loosen a security control. The marking is also in the code.
- **Definition digest**: a digest of everything that decides what a server or service is and how it is reached, over the merged configuration. Literal values are included. A reference is included as text, and in two cases also as its resolved value: when it stands in a field that decides what runs or where it connects (command, arguments, address, working directory, image), and when it reads a file from the repository or directory the shared file really lives in. Everything else, such as a secret in the keyring, can be rotated without a new question. The digest is stored in the database only and never shown in a file or an answer. The set of fields starts from the ones that force a reconnect today, plus those of a service.
- **Source hash**: the part of a server's definition that may be published in the lock file. It is taken from the shared file before the local file is applied, and it leaves out literal `env` and header values (their names stay).
- **Approval hash**: today's tool approval hash. It has no machine-specific input, so equal definitions give equal hashes everywhere.
- **Lock line**: the record of one tool in `tools.lock`: source hash of its server, approval hash, state (`approved` or `off`), and whether a person or a scan approved it.
- **Off**: a tool switched off or blocked. mcpproxy stores both the same way today, and so does the lock file.
- **Confirmation**: a person's yes on this machine, stored in the database with the digests of exactly what was shown.
- **Waiting**: present in a file, needs confirmation, and not in force.

### The files

Illustration; the plan fixes names and layout.

```text
dotfiles/mcpproxy/             in git
  mcp_config.json              servers and settings
  policy.yaml                  profiles, rules, bindings
  tools.lock                   what was reviewed

~/.mcpproxy/                   this machine
  mcp_config.json -> …         links into the repository
  policy.yaml -> …
  tools.lock -> …
  mcp_config.local.json        overrides, api_key, quarantine flags
  config.db                    decisions, tokens, history
```

```yaml
# Written by mcpproxy. Commit it. It approves nothing by itself.
version: mcpproxy.lock/v1
servers:
  github:
    source: s1-7c1e…
    tools:
      create_issue: {hash: v5-91ab…, state: approved, by: person}
      delete_repo: {hash: v5-0d44…, state: off}
```

## User Scenarios & Testing *(mandatory)*

### User Story 1 - The policy file lives in a repository (Priority: P1)

A user links `~/.mcpproxy/policy.yaml` into a dotfiles repository, as they already do with the main config.

**Why this priority**: It repairs a shipped feature and is useful alone.

**Independent Test**: Link the file, change a profile in the Web UI, look at the repository; then share both files between two data directories and restart each in turn.

**Acceptance Scenarios**:

1. **Given** `policy.yaml` is a symlink owned by the user, **When** any door writes the policy, **Then** the linked file has the new content and the link is still a link.
2. **Given** the same link, **When** the target is edited, **Then** the edit is loaded as fast as an edit of a regular file.
3. **Given** a link owned by another user, **When** mcpproxy writes, **Then** the rule of the main config applies and the other file is untouched.
4. **Given** an editor saves the target while mcpproxy writes it, **Then** no save is lost, as Spec 149 guarantees for a regular file.
5. **Given** two machines with different policy histories and the same two files, **When** each is started and stopped in turn, **Then** neither file changes.

---

### User Story 2 - Machine data stays on the machine (Priority: P1)

A user commits `mcp_config.json`. One path and one port differ on the laptop.

**Why this priority**: Without a place for local values, every machine makes changes in the shared file.

**Independent Test**: Start a fresh data directory with a linked shared file, use the Web UI for a while, and check that the repository is clean.

**Acceptance Scenarios**:

1. **Given** a linked shared file and no local file, **When** mcpproxy first has a machine-only value to store, **Then** it creates the local file, private to the user, beside the link and not beside the link's target.
2. **Given** a local file with a `working_dir` for one server, **When** the config loads, **Then** that field comes from the local file and the rest of the server from the shared file.
3. **Given** a setting present in the local file, **When** the user changes it in the UI, **Then** the local file changes. **Given** a setting not present there and not machine-only, **Then** the shared file changes.
4. **Given** any setting, **When** the user looks at it in the Web UI or the CLI, **Then** they can see whether the value comes from the shared file, the local file, the environment or the default.
5. **Given** an existing install with a regular config file and no local file, **When** it is upgraded, **Then** nothing moves and both read and write behave as before.
6. **Given** that install, **When** the user runs the split command, **Then** they see what would move and to where, and nothing changes until they agree.
7. **Given** the whole `~/.mcpproxy` directory is inside a git work tree and the local file is not ignored, **When** `doctor` runs, **Then** it warns and gives the ignore line.

---

### User Story 3 - Scanner settings are in the file (Priority: P2)

A user configured a scanner's environment and image and wants the same on the second machine.

**Independent Test**: Configure a scanner, copy the shared file to a new data directory, and compare the scanner's effective settings.

**Acceptance Scenarios**:

1. **Given** scanner settings in the database, **When** the new build starts first, **Then** they are taken into the config once, and the scanner behaves the same.
2. **Given** a setting that holds a literal secret, **When** it is migrated, **Then** it goes to the local file and never to the shared file.
3. **Given** a scanner is configured in the UI, **Then** the config file changes, and a hand edit of the file takes effect without a restart.
4. **Given** the previous release is started afterwards, **Then** the scanner still has the settings it had at migration.

---

### User Story 4 - Set up a second computer with one confirmation (Priority: P1)

A user reviewed 9 servers and 84 tools on one machine. On a new one they clone the repository, link the files, turn the lock on and start mcpproxy.

**Why this priority**: This is what the issue asks for.

**Independent Test**: Two data directories and a set of test servers; review on one, copy the shared files, confirm on the other, compare every tool's state.

**Acceptance Scenarios**:

1. **Given** the files on a new machine with the lock on, **When** mcpproxy starts, **Then** no server or service from the files is started or contacted, and `doctor`, the Web UI and the CLI say that a confirmation is waiting.
2. **Given** the waiting set, **When** the user opens it, **Then** they see each server with its command or address, each service, each guarded setting with its value, and for each server how many tools the lock lists as approved and off. The screen does not claim that tools match, because no server was contacted yet.
3. **Given** the user confirms once, **When** the servers connect, **Then** a tool whose server and definition equal the lock line is approved without another question.
4. **Given** a tool that differs from its line, or has no line, on a server not in `auto` mode, **When** its server connects for the first time, **Then** it is held for review with a reason that names the lock, and is not taken as a baseline, also in `scan` mode.
5. **Given** a line with state `off`, **Then** the tool is off, before and after the confirmation.
6. **Given** a server not in `auto` mode and a matching tool approved by a person, **When** the local scan is incomplete or finds something dangerous, **Then** it is held with that evidence. **Given** such a server and a matching tool approved by a scan, **Then** any finding holds it.
7. **Given** a missing secret or a missing sign-in, **Then** the server shows it as today, after the confirmation.
8. **Given** the user confirms only some servers, **Then** the others stay waiting and nothing of theirs runs.

---

### User Story 5 - A pull cannot widen access silently (Priority: P1)

The lock is on. Someone changed the repository, and the user pulls.

**Why this priority**: It is the security promise of the feature.

**Independent Test**: For each row of the table in FR-025, change the files under a running core and under a stopped one, and look at what is in force.

**Acceptance Scenarios**:

1. **Given** a pull changes a known server's command, **Then** the new command does not run and the server stops serving calls. The waiting item shows the old and the new definition.
2. **Given** a pull adds an approved line for a tool pending here, **Then** the tool stays pending until confirmed.
3. **Given** a pull changes a line from `approved` to `off`, **Then** the tool is off at once.
4. **Given** a pull removes an `off` line, removes a server from the lock, or deletes the lock file, **Then** nothing becomes available and the lock stays on.
5. **Given** a pull adds `"quarantined": false`, a looser trust mode, or turns quarantine off, **Then** the stricter value stays in force until confirmed.
6. **Given** a pull adds a service or changes its command or image, **Then** it does not run until confirmed.
7. **Given** a waiting set the user has open, **When** the files change again, **Then** confirming the old digest is refused.
8. **Given** an agent with an administrator credential over MCP, **Then** it cannot confirm, and a definition it changes through `upstream_servers` waits too.

---

### User Story 6 - My own work does not ask me twice (Priority: P1)

The lock is on, and the user works normally on the first machine.

**Independent Test**: Run the everyday admin flows with the lock on and count the confirmations.

**Acceptance Scenarios**:

1. **Given** an administrator adds a server, edits it, or changes a guarded setting in the Web UI, the CLI, the tray or REST, **Then** that act is the confirmation of exactly that change. Review of the server and its tools follows as today.
2. **Given** the user approves, blocks, enables or disables a tool, **Then** the decision is in force and the lock line follows without another step.
3. **Given** the user edits a server's command in a text editor, **Then** it waits, and one command confirms it.
4. **Given** two machines approve different tools and the lock files are merged by git, **Then** each tool's change is a change of its own line.
5. **Given** the lock file cannot be written, **Then** the local decision stands, the write is retried, health shows it, and the old line does not undo the decision.

---

### User Story 7 - A short visit to an old branch (Priority: P2)

With the lock on, the user checks out an old commit that lacks two servers, and comes back.

**Acceptance Scenarios**:

1. **Given** a file edit drops a server, **Then** it disconnects at once and none of its records can be used.
2. **Given** the same definition returns within 7 days, **Then** its approvals and sign-in are back. **Given** a different definition returns, **Then** the kept records are deleted and it is a new server.
3. **Given** the user removes a server through a door (UI, CLI, REST, MCP), **Then** everything is purged at once, as today.
4. **Given** 7 days pass, also while mcpproxy was stopped, **Then** the records are deleted before anything can use them.

---

### Edge Cases

- **Broken lock file** (syntax, unknown version, git conflict markers, duplicate names): local decisions stay in force, nothing in the file is applied, a server seen for the first time gets no baseline (its tools wait for a person, unless its confirmed mode is `auto`), mcpproxy does not overwrite the file, and health names the line.
- **Broken local file**: startup and reload treat it as they treat a broken main file. It is never silently ignored, because it can hold the stricter value.
- **A local entry for a server the shared file does not have**, with no command or address: ignored with a warning, for example on an old branch.
- **Tool descriptions that contain a path or a date**, or an unpinned package: the tool differs and is held. The guide explains it.
- **A literal secret in a server's arguments or address**: the source hash would cover it, so mcpproxy writes no lock lines for that server and `doctor` says to use a reference.
- **`trust_mode: auto`, confirmed**: this is the one exception to the holds of FR-022, FR-022a and FR-033. The user confirmed that this server is not reviewed, so its tools are admitted as today for that mode. The confirmation screen says so in words, and `off` lines still apply.
- **The same file is changed while mcpproxy is stopped**: the comparison is with the last state seen, so it gives the same result as a change under a running core.
- **A renamed server**: a rename through a door moves its lock lines. In a file it is one server removed and one added.
- **`config.db` is deleted**: confirmations are gone with it. Everything waits again when the lock file is present.
- **An older build is started**: it ignores the local file and the lock. FR-013 and FR-035 say what that means.

## Requirements *(mandatory)*

### Functional Requirements

#### Slice 1: the policy file in a repository

- **FR-001**: Every write of the policy file MUST go to the file a symlink points to, under the ownership rule the main config file uses, and leave the link in place. When the user's own link points to a file that does not exist, the write MUST create that file, or fail with a message when its directory is missing; it MUST NOT replace the link. The guarantee of Spec 149 that an editor's save is never lost MUST hold for the target, with its conflict file beside the target.
- **FR-002**: A change of the target MUST be noticed as fast as a change of a regular policy file.
- **FR-003**: What mcpproxy writes about the policy into the shared config MUST depend on the policy's content only, and MUST be written only when the file differs from what that content gives, so a hand-edited mirror is still repaired. Two machines on this build MUST NOT rewrite it in turn. A v0.78 build on the same files may still rewrite the revision number, as it does today; hand-edit detection and the fail-closed downgrade of Spec 149 MUST keep working with it.

#### Slice 2: the local file

- **FR-004**: mcpproxy MUST read `mcp_config.local.json` (derived from the config file's name) from the directory of the configured path, before links are resolved. It accepts the same format as the main file, comments included.
- **FR-005**: A value in the local file MUST win over the shared file. Objects merge by key, servers and other named lists merge by name, and any other list is replaced as a whole. Environment variables and flags MUST win over both, as today.
- **FR-006**: The **local layer is in use** when the local file exists or the config path is a symlink. Otherwise nothing in FR-007 to FR-009 applies and writes behave as today.
- **FR-007**: With the layer in use, mcpproxy MUST write machine-only settings to the local file only. A value the shared file already has is left there and overridden.
- **FR-008**: The machine-only settings MUST include the generated API key, the telemetry id and state, and quarantine flags written by mcpproxy. Data paths and listen addresses are ordinary settings the user may override.
- **FR-009**: A write to any other setting MUST go to the file that holds it now: the local file when present there, else the shared file. A new server goes to the shared file. A write MUST never report success when another layer hides the new value; it says which layer does.
- **FR-010**: Every configuration setting, server fields included, MUST be classed in the code as shared or machine-only and as guarded or not. A test MUST fail for a setting with no class.
- **FR-011**: Both files MUST keep their comments and their sparse form under mcpproxy's writes, and MUST hot-reload. The shared file keeps its symlink. The local file MUST be a regular file, created readable by its owner only: a symlink in its place is a configuration error that names the file, because following it could put the API key into a repository. A change that touches both files MUST NOT leave a state after a crash that is looser than before or after the change.
- **FR-012**: The Web UI, REST and the CLI MUST tell an administrator which layer each value comes from.
- **FR-013**: A split command MUST move machine-only values out of the shared file after showing the moves. No upgrade does it by itself. The command MUST say that an older build does not read the local file, so it would generate a new API key.
- **FR-014**: `doctor` MUST warn when the local file is inside a git work tree and not ignored, and when the shared file holds a literal secret that a reference could replace.

#### Slice 3: scanner settings

- **FR-015**: Scanner plugin settings chosen by the user (environment, image, enabled state, user-added scanners) MUST live in the config file, which becomes their only source. Installation status, pull state and times stay in the database.
- **FR-016**: Existing settings MUST be migrated once, with a backup of the config file that is private to the user and never placed in the link's target directory. Any value that is not a reference MUST go to the local file, creating it if needed, unless it is known to be harmless. The database copy MUST stay readable for a downgrade.
- **FR-017**: Scanner image and command are guarded settings.

#### Slice 4: the lock file

- **FR-018**: `tools.lock` MUST sit beside the config path, follow the same link and watch rules, be deterministic (sorted, one line per tool, no times, no machine data), and carry a version. It MUST hold no secret, no tool description and no person's name.
- **FR-019**: With the lock on, every local decision or automatic approval that changes a tool's state MUST update its line. A pending or changed tool has no approved line for its new definition. A server that is waiting or quarantined MUST NOT have its lines removed because its tools are not known here.
- **FR-020**: The lock MUST be turned on by `mcpproxy lock on` (also before the first start), in the Web UI, or by itself when a new data directory first starts beside a lock file. An existing data directory that finds a lock file while the lock is off MUST say so and change nothing. Once on, it stays on until an administrator turns it off on this machine. No file content MUST turn it off or on again. Whether the lock is on MUST be recorded where no setting in a file can redirect it, and read before the database is opened: a pulled `data_dir` MUST NOT make a locked machine look like a new one.
- **FR-021**: Turning the lock on for an existing install MUST take what is in force as confirmed and write the lock file from it. When a lock file is already there, its `off` lines apply at once, its other lines stay in the file and wait, and only lines the file lacks are added. In general, mcpproxy MUST NOT overwrite or remove a waiting line except through a person's decision on that tool here. An automatic approval of a tool with a waiting line is in force locally and is published only once that line is decided, and only if it is still the tool's state here: a person's decision always replaces it. Turning it off MUST show what stops being held before it does so.
- **FR-022**: With the lock on, a server that is new to this machine and listed in the lock MUST NOT get an automatic baseline: its first tool list is compared line by line. A server that arrives in a file and is not listed, or whose lock file cannot be read, waits for a person's review after its definition is confirmed, whatever its scan says. A server whose confirmed trust mode is `auto` is exempt from every hold in this requirement, also when the lock file cannot be read. After the first list, new and changed tools follow the server's trust mode as today.
- **FR-022a**: When a file changes the definition of a server that is known here, confirming the new definition MUST NOT carry over the server's tool approvals by itself. Each tool is compared with the lock lines for the new source hash, and a tool without a match is held. When the definition digest changed and the source hash did not (a change in the local file, or in a literal value the source hash leaves out), the existing `approved` lines do not count for the new definition and every tool is held. `off` lines always count (FR-023), also with the choice below. The holds of this requirement do not apply to a server whose confirmed trust mode is `auto`. The confirmation screen MUST offer, as a separate choice, to keep the approvals of tools whose approval hash is unchanged; that is the normal choice after the user's own edit.
- **FR-023**: An `off` line MUST apply to the tool of that server and name whatever its hashes or hash version. An `approved` line MUST count as a match only when the source hash of its server and the approval hash are both equal. A different hash version MUST count as no match.
- **FR-024**: Lock changes MUST be compared with the last state this machine saw, line by line. A local decision MUST never be undone by an unchanged line.
- **FR-025**: With the lock on, a change that arrives in a file MUST act as follows, whether mcpproxy was running or not:

| Change in a file | Effect |
|---|---|
| Lock line becomes `off` | At once |
| Quarantine set to true, stricter trust mode, server disabled or removed, other guarded setting made stricter | At once |
| Lock line becomes `approved`, or an `off` line disappears | Waits; the tool keeps its local state |
| An `approved` line disappears | No effect on a tool approved here |
| New server or service, or a changed definition | Waits; the new definition is neither started nor contacted, and the old one stops |
| Quarantine set to false, looser trust mode, review turned off, a tool taken off `disabled_tools` or added to `enabled_tools` | Waits; the stricter value stays in force |
| Any other guarded setting | Waits; the value in force stays (a stricter value that took effect at once counts), or the default when there is none |
| Anything not guarded | At once, as today |

- **FR-025a**: The decision of FR-025 MUST be made before any value from a file is used, startup included: the API key, the listener, the data directory and TLS settings are guarded settings that are read early.
- **FR-025b**: What was confirmed MUST be checked again when a server or service starts or reconnects, so a changed file behind a reference waits like any other change.
- **FR-026**: The rule of FR-025 for loosening review MUST hold wherever the setting lives. When Spec 151 moves it into `policy.yaml`, a loosening edit of its review settings MUST still wait while the lock is on. This is decided for each effective setting of each server, for the default and for the global switch: a stricter value applies at once, a looser one keeps the value in force and becomes a waiting item. The rest of the document applies as Spec 149 says. Spec 151's rule that a file edit applies as a whole does not hold in this case.
- **FR-027**: Both the shared and the local file are files in this sense. The local file gets no trust of its own.

#### Slice 5: the confirmation

- **FR-028**: One confirmation MUST be able to cover the whole waiting set, and the user MUST be able to confirm it per server.
- **FR-029**: Before confirming, the user MUST see: every definition in full, with secret values masked and a note where a masked value changed; for a change, the old and the new one; guarded settings with old and new value; per server the count and the list of approved and off lines, marked by person or by scan; servers in `auto` mode; and a statement that profiles, rules and bindings in the policy file are not part of the confirmation. Masking applies to guarded settings too, the API key included.
- **FR-030**: A confirmation MUST name a digest of exactly the shown set and MUST be refused when the set changed, compared with the files as they are at that moment and not as last loaded. It MUST cover hidden changes (a masked value) in the digest.
- **FR-031**: Confirming MUST be possible for an administrator on the CLI, REST and the Web UI. The macOS app and the tray MUST show that something waits and open the Web UI. No MCP tool MUST confirm, turn the lock off, or make a guarded change effective. A scoped caller MUST get no detail of the waiting set.
- **FR-032**: Confirming a server MUST allow it to start and accept its listed lines. It counts as releasing the server from quarantine only when the lock lists that server with the same source hash and no quarantine set by a person or stated in either file is in force; otherwise the server is reviewed as today. mcpproxy MUST NOT write a quarantine flag for a server only because it waits. Prompts, skills, instructions and titles MUST be held for a person on a server released this way, when they have no local approval and quarantine is on.
- **FR-033**: A matching, confirmed line approves a tool only when the offline scan of the live definition is complete. For a line approved by a person, a dangerous finding holds the tool. For a line approved by a scan, any finding that would hold it today does.
- **FR-034**: An administrator's own act on the CLI, REST, the Web UI or the tray MUST confirm exactly the change it makes. It MUST NOT confirm anything else that waits in the same file or server.
- **FR-035**: The documentation MUST say that an older build does not know the lock and applies files as before. While an item waits, mcpproxy MUST NOT write the waiting value anywhere an older build would take as an admission.
- **FR-036**: Turning the lock on or off, each item that starts to wait, each confirmation, and each tool held or approved because of the lock MUST write an activity row. Rows that name a waiting definition are for administrators only.

#### Records of a dropped server

- **FR-037**: With the lock on, a server that a file edit drops MUST keep its records for 7 days in a form that no gate, search, sign-in or read door can use, except an administrator's list of kept servers.
- **FR-038**: The records MUST come back only when a server of the same name and an equal definition digest returns through a file. In every other case, also when the name is added through a door, they MUST be deleted first. The kept records MUST include the last seen lock lines of the server and any local decision not yet written to the lock. While the server is away, every change of its lock lines and settings in the files MUST be applied to the kept records under FR-025, as if it were present, so a restriction that came and went still needs a confirmation to be lifted. Before anything of a returned server can be used, the files as they are now MUST be compared with that kept state under FR-024 and FR-025. So an `off` line or stricter setting that arrived while the server was away applies, and an old line does not undo a local decision. Removal through a door MUST purge at once.

#### Slice 6: guide

- **FR-039**: A guide "Set up a new computer from your dotfiles" MUST cover plain links and one dotfiles manager, secrets, sign-in, the order of steps (lock on before the first start) and the known limits. The two statements about `"quarantined": false` in the documentation MUST be made consistent.

### Key Entities

- **Configuration layer**: shared or local; a value has one winning layer.
- **Setting class**: shared or machine-only; guarded or not.
- **Lock file**: version; per server a source hash and lines.
- **Last seen lock**: this machine's copy of the lock at the last comparison.
- **Confirmation**: digests covered, time, door.
- **Waiting item**: kind (definition, guarded setting, lock line), old and new value, reason.
- **Kept record set**: a dropped server's records, its definition digest and the deletion time.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: With both files linked into a git repository, a scripted session that uses every Web UI and CLI door writing shared settings leaves both links in place, and starting and stopping two machines ten times in turn leaves `git status` clean.
- **SC-002**: On a second machine, a setup of 9 servers and 84 unchanged tools reaches the same state for every tool with one confirmation, apart from secrets and sign-ins.
- **SC-003**: For every row of FR-025 marked "waits", tested with a running and a stopped core, 0 processes are started, 0 network requests go to the new address and 0 tools become callable before the confirmation.
- **SC-004**: Through every MCP tool and every scoped credential, 0 attempts to confirm, to turn the lock off or to make a guarded change effective succeed.
- **SC-005**: Of a set of tools altered in one hashed field each, 100% are held on the second machine.
- **SC-006**: With no local file, no lock and a regular config file, the existing admission, baseline, config and reload tests pass unchanged.
- **SC-007**: A test secret placed in every secret-bearing field is found in 0 files other than the ones the user put it in, the local file and the private migration backup.
- **SC-008**: A person who did not build the feature sets up a second machine from the guide without help.

## Delivery order

1. Policy file (FR-001 to FR-003). Useful alone; needs no other decision.
2. Local file and setting classes (FR-004 to FR-014).
3. Scanner settings (FR-015 to FR-017). After slice 2, because literal secrets need the local file.
4. Lock file (FR-018 to FR-027).
5. Confirmation and kept records (FR-028 to FR-038).
6. Guide (FR-039).

Slices 4 and 5 are built separately but become available together: a lock that holds and cannot be confirmed is of no use. They need a security review of their own.

## What changed from the research report

- **Tools that are off stay in the database and travel in the lock file.** The report proposed moving them to `disabled_tools`. Today that list means "set by the operator, cannot be lifted in the UI", so writing user choices into it would mix two meanings and need a migration.
- **The confirmation comes before the comparison.** The report showed "84 tools match" on the first screen. Knowing that needs the servers' tool lists, and getting them would run commands nobody confirmed.
- **Services and guarded settings are part of the confirmation**, not only servers. A service runs a program too.

## Assumptions

- The approval hash stays free of machine data. Changing its formula is a new hash version, and lines of the old version then count as no match.
- The offline scan is fast enough to run on every matching tool at first connection, as the baseline scan does today.
- Users who share one config between machines want the same servers on both; differences are small.

## Open Questions for the Plan

1. The complete class table of FR-010, starting from the setting types.
2. The exact fields of the definition digest and the source hash, and how `args` with a path that differs per machine are handled in the guide.
3. How the revision number is written so that v0.78 builds neither rewrite the file nor lose hand-edit detection (FR-003).
4. How a waiting definition is represented so that every reader of the configuration sees the held state (one place in the config commit, not a check in each reader).
5. The write order of the two files and the database that satisfies FR-011 and FR-035.
6. Command names: `lock on|off|status|review|confirm` are placeholders.

## Commit Message Conventions *(mandatory)*

Use `Related #1894`, never a closing keyword: the issue is closed by hand after the feature is verified in a release. Titles follow the conventional types (`docs(spec)`, `feat(config)`, `fix(policy)`).
