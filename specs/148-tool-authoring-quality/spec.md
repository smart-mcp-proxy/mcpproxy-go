# Feature Specification: Tool-authoring quality report, kept apart from security

**Feature Branch**: `148-tool-authoring-quality`
**Created**: 2026-12-09
**Status**: Draft
**Input**: Feature request #2208 (outside reporter): "Separate optional tool-authoring quality reports from security risk." Maintainer decision: "Yes, spec it."

## What this spec is about

Some tools are hard for an agent to call well. A tool may have no description. A parameter may be called `data` and have no description, so the agent must guess what to put in it. These are **authoring problems**. They are not attacks. A tool can be badly written and completely safe, and a well-written tool can be poisoned.

MCPProxy today has only one kind of finding: a **security** finding. It goes into the risk score, the scan verdict and, for the built-in checks, quarantine and approval. If we put authoring advice into that path, a safe but untidy server would look dangerous, and the meaning of a clean security verdict would get weaker.

This spec adds a second, separate thing: an **opt-in tool-authoring quality report**. It reads the tool definitions MCPProxy already captured, runs a small fixed set of offline checks, and shows each result as advice: which rule, where in the tool, and what to change. It never changes anything security does.

Words used in this spec:

- **Quality finding**: one piece of authoring advice about one place in one tool. It is never a security finding.
- **Security path**: everything that decides or shows security state today: scan findings, risk score, scan verdict, trust mode, tool approval records, hold evidence, quarantine, the needs-attention list, the review queue, the security scan report.
- **Rule set**: the fixed list of quality checks in one MCPProxy build, with a version string (first version `q1`).

## Verified background (code on `main` at 7d92464, 2026-12-09)

What the issue says, checked against the code:

1. **External SARIF findings are turned into security findings.** `NormalizeFindings` (`internal/security/scanner/sarif.go`) maps every SARIF result to a `ScanFinding`. `mapSARIFLevel` maps `error`→`high`, `warning`→`medium`, `note`→`low`, `none`→`info`. A missing result level falls back to the rule's `defaultConfiguration.level`, then to `medium`. `ClassifyThreat` then gives each finding a `threat_type` and a `threat_level` from keyword matches on rule id, category, title and description. With no keyword match it sets `uncategorized` and `warning` (for high/critical) or `info` (for everything else).
2. **Every external finding adds to the risk score.** `CalculateRiskScore` counts each finding in the Dangerous (weight 25), Warning (6) or Info (2) bucket by its threat level. There is no "does not count" bucket for a classified finding. (Findings with the same rule id and location count once, and each bucket has a cap, so one more finding can add 0 points when the bucket is full or a twin exists.) **True.**
3. **A SARIF level of `none` still adds to the score.** A throwaway test on `main` with one result (rule `H3.1`, result property `category: "quality"`) gave: `error` → score 6, `warning` → 2, `note` → 2, `none` → 2. **True.** Filed as bug #2217; fixed by #2218 (merged): a result with level `none` adds 0, and so does a result with kind `pass`, `notApplicable` or `informational`. A `review` or `open` result adds 0 only when it states no level; with an explicit `error`, `warning` or `note` it still scores (see Decision D5). The reporter reproduced the same 6 / 2 / 2 / 2 numbers independently.
4. **The category field cannot opt a finding out.** `Category` is a free string taken, in this order, from the result's `category` property, the result's first tag, the rule's `category` property, or the rule id prefix. It only feeds the keyword classifier. A category keyword can move a finding to another bucket, but no category value removes it from the score. `threat_type` has six fixed values (`tool_poisoning`, `prompt_injection`, `rug_pull`, `supply_chain`, `malicious_code`, `uncategorized`), all of them security meanings. **There is no way today for an external scanner to say "this is advice, not risk".**
5. **The server verdict is not moved by external findings.** `deriveBaselineVerdict` (`internal/security/scanner/service.go`) derives `clean` / `warnings` / `dangerous` only from built-in baseline findings (those with a tier). External (tierless) findings change the counts and the risk score, not the server verdict. But the per-tool verdict in the review queue (`reviewToolScanVerdict`, `internal/runtime/review.go`) does read a tierless finding's threat level when the scan covered the tool's current definition and the finding's location names the tool. So an external `error` result at `tool:<name>` shows that tool as `warnings`, and one that the keyword classifier calls dangerous shows it as `dangerous`.
6. **Unreadable external output is reported as clean.** When no known format matches, `Engine.parseResults` logs "could not be parsed, treating as clean" and returns zero findings. (Output that looks like SARIF but fails to parse is an error, not clean.) The quality report must not copy this: "could not check" is never "no findings" (FR-012).

So the issue is right: putting quality SARIF into the existing scanner path would give advice a security meaning.

## What exists to build on

- **Captured tool definitions.** `config.ToolMetadata` holds the raw name, description, input schema (`ParamsJSON`), output schema (`OutputSchemaJSON`) and annotations for every discovered tool. The quality report reads only this. It makes no upstream call.
- **Field paths.** `detect.FieldStrings` (`internal/security/detect/fields.go`) walks a tool's description and schema string values and names each with a path: `description`, or `input_schema:<json-pointer>` / `output_schema:<json-pointer>`. Since #2201 every security span carries this `path`, and since #2203 the tool card shows a finding's field as `inputSchema › properties › statusId › description`. The quality report uses the **same path format**, so the Web UI can reuse the same field label. `FieldStrings` itself walks string *values* only, not object keys, so the quality checks need their own walk over schema properties (parameter names are keys). They reuse its caps (depth 32, 512 fields per schema, 1 MiB schema).
- **Tool card UI.** `ServerDetail.vue` renders tool cards; `FindingChip.vue` and `ToolFindingDetails` (from #2203) show security findings on a card. The quality section is a different, neutral component on the same card (FR-020).
- **Needs-attention list and review queue.** Spec 109 attention kinds and `internal/runtime/review.go`. The quality report adds nothing to either (FR-007).
- **CLI.** `mcpproxy security report <server>` is the security report. The quality report gets its own command under `mcpproxy upstream` (FR-017), next to `mcpproxy upstream instructions`.
- **Telemetry.** `feature_flags` in the telemetry payload (`internal/telemetry/feature_flags.go`) already reports on/off switches such as `deep_scan_enabled`. The quality report adds one boolean there and nothing else (FR-024).

## User Scenarios & Testing *(mandatory)*

### User Story 1 - See authoring advice for a server's tools (Priority: P1)

An operator turns on the quality report. They open a server in the Web UI. Under each tool that has a problem, they see a short, calm section called "Authoring tips". For a tool `get_invoice` with a parameter `data` that has no description, the section says: rule `param-description-missing`, place `inputSchema › properties › data`, advice "Add a description that says what value to pass, for example the invoice ID format." It also says the name `data` is generic.

**Why this priority**: This is the whole feature. It helps the operator understand why an agent keeps calling a tool wrong, and gives them something concrete to send to the server author.

**Independent Test**: Enable the report, connect a fixture server with the three controls from #2208 (good tool, empty description, undocumented `data`), open the server page, and check that the first tool has no tips, the second has one, and the third has two.

**Acceptance Scenarios**:

1. **Given** the report is on and a tool has an input property `data` with no description, **When** the operator opens the server page, **Then** the tool card shows an "Authoring tips" section with two tips: `param-description-missing` and `param-name-generic`, both at `inputSchema › properties › data`.
2. **Given** the same tool after the author renames `data` to `invoice_id` and adds a description, **When** the tools are discovered again, **Then** the tool card shows no tips.
3. **Given** the report is off (the default), **When** the operator opens any server page, **Then** no tips section, no tip count and no quality wording appear anywhere.
4. **Given** a tool whose input schema cannot be parsed, **When** the operator opens the card, **Then** the section says "Could not check this tool" with the reason, and does not say "no tips".
5. **Calibration controls.** Each row is one input property (or one schema) and the exact tips `q1` MUST give. These are fixture cases for PR-1; several came from the reporter's review on #2208.

| # | Input | Tips |
|---|---|---|
| C1 | `payload`, description "Exact JSON body to forward without rewriting" | none (a generic name with a description is fine) |
| C2 | `payload`, no description | `param-description-missing` (`fix`) and `param-name-generic` (`consider`) |
| C3 | `invoice_id`, no description | `param-description-missing` only (not a generic name) |
| C4 | `order`, `enum: ["ascending","descending"]`, description "Sort direction" | none (the values explain themselves) |
| C5 | `mode`, `enum: ["A","B","C"]`, description "Write mode" | `param-enum-undocumented` (`consider`): 3 of 3 choices not explained |
| C6 | `mode`, `enum: ["A","B","C"]`, description "Write mode: A appends, B backs up, C clears" | none |
| C7 | `mode`, description "Write mode", `oneOf` of `{"const":"A","description":"Append"}` and `{"const":"B","description":"Back up first"}` | none (branch descriptions document the values) |
| C8 | as C7 with a third branch `{"const":"C"}` and no description on `B` | `param-enum-undocumented` (`consider`): 2 of 3 choices not explained |
| C9 | schema `{"type":"object","properties":{"label":{"type":"string"}},"required":["id"]}` | none (valid JSON Schema: `id` is allowed as an additional property) |
| C10 | C9 plus `"additionalProperties": false` | `schema-description-disagree` (`fix`) at `input_schema:/required`: `id` is required but cannot be sent |
| C11 | `speed`, `enum: ["slow","fast"]`, `default: "medium"` | `schema-description-disagree` (`fix`): unusable default |
| C12 | `limit`, `type: "integer"`, `default: "ten"` | `schema-description-disagree` (`fix`): unusable default |

---

### User Story 2 - Advice never changes security (Priority: P1)

An operator turns the quality report on for a server that has a clean security scan and auto-approved tools. The tools have many authoring problems. Nothing about security changes: the verdict stays `clean`, the risk score stays the same, no tool is held, nothing appears in needs-attention or in the review queue, and the security report looks exactly as before.

**Why this priority**: This is the guarantee the reporter and the maintainer both asked for. Without it the feature does harm.

**Independent Test**: A test runs the full security path on a fixture fleet twice, once with the report off and once with it on and every quality rule firing, and compares all security outputs byte for byte.

**Acceptance Scenarios**:

1. **Given** a server with a `clean` verdict and risk score 0, **When** the report is turned on and finds 20 tips on its tools, **Then** the verdict is still `clean`, the risk score is still 0, and the security finding counts are unchanged.
2. **Given** a tool that is pending approval, **When** the report finds tips on it, **Then** its approval record, hold reason and hold evidence are unchanged, and approving or rejecting it works exactly as before.
3. **Given** a server in trust mode `scan`, **When** a changed tool comes in with a clean security scan and many tips, **Then** the change is auto-approved exactly as it would be with the report off.
4. **Given** the report is on, **When** the operator opens the needs-attention list, the review queue or `mcpproxy security report`, **Then** none of them mention quality tips.

---

### User Story 3 - Check a server from the command line (Priority: P2)

A server author, or an operator, runs `mcpproxy upstream quality my-server`. They get a list of tips grouped by tool, with rule, place and advice. `-o json` gives the same data for scripts. With `--fail-on-tips` the command exits with code 1 when there is at least one tip, so a server author can use it in CI against a test instance of their own server.

**Why this priority**: Useful for server authors and automation, but the Web UI view is enough for the first release.

**Independent Test**: Run the command against the fixture server with and without `--fail-on-tips` and check text output, JSON output and exit codes.

**Acceptance Scenarios**:

1. **Given** the report is on, **When** the operator runs `mcpproxy upstream quality fixture`, **Then** the output lists each tool with its tips and ends with a line like "5 tips on 2 of 3 tools. Tips are advice. They do not affect security."
2. **Given** the report is off, **When** the operator runs the command, **Then** it prints "The tool quality report is off. Turn it on with enable_tool_quality_report." and exits with code 0. It runs no checks. With `--fail-on-tips` it exits with code 1, because nothing was checked.
3. **Given** `--fail-on-tips` and at least one tip, **When** the command finishes, **Then** it exits with code 1. With no tips it exits 0. If any tool was not fully checked (`partly_checked` or `not_checked`), or the server has no captured tools yet, it exits 1. A check that did not run is not a pass.

---

### Edge Cases

- **No input schema, or no properties.** Only the tool-description rule applies. No parameter tips.
- **Nested objects and arrays.** Properties inside nested `properties`, `items`, `oneOf` / `anyOf` / `allOf` branches are checked when they are present in the stored schema, up to the depth cap. Their path is the full JSON pointer.
- **Which schema is checked.** The report checks the input schema exactly as MCPProxy stored it (`ToolMetadata.ParamsJSON`). For some old-style schemas discovery stores a reduced form (`internal/upstream/core/legacy_schema.go` keeps only `type`, `properties`, `required`, `$defs` and `additionalProperties`). Then the report checks that reduced form, and parts the server sent but MCPProxy did not keep are not checked. This is on purpose: the stored schema is what agents are given.
- **`$ref`.** A `$ref` is not followed in `q1`, wherever it appears: on a property, in `items`, in a combinator branch, or at the schema root. Each such schema is counted in the tool's `skipped` count with reason `ref`. A property whose own schema is only a `$ref` is not reported as missing a description. A tool with `skipped > 0` is `partly_checked` (FR-012).
- **Very large schema.** The walk stops at the caps (depth 32, 512 properties per schema, 1 MiB). The tool's result is "partly checked" with the reason. Tips found before the cap are shown.
- **Hostile text.** Parameter names and descriptions come from the upstream server and may be an attack. A quality tip never quotes description text. It names the rule, the path and a fixed advice sentence. A parameter name or path shown in a tip is made safe first (FR-013a): control characters are replaced, then it is cut to its length limit. The Web UI renders it as plain text, never as HTML.
- **Tool that is held by the security scan, on a server that is not quarantined.** If its card is shown, its tips are shown in the separate section. The security hold looks the same as before.
- **Quarantined server.** Its tool definitions are withheld from the Tools tab by design. The report MUST NOT show them either: the endpoint returns `server_status: "quarantined"` and no tool results, the CLI says "Tips are not shown while the server is quarantined", and `--fail-on-tips` exits 1.
- **No captured tools yet** (server still connecting). The endpoint returns `server_status: "no_capture"` and no tool results. This is never shown as "no tips".
- **Tool definition changes.** Tips always describe the current captured definition. They are recomputed when the tool's hash changes.
- **The report is turned off while the Web UI is open.** The next read returns `enabled: false` and the section disappears. No stored tips remain (they are not persisted).
- **Server edition.** The report works the same. It is admin-only there too.

## Requirements *(mandatory)*

### Functional Requirements

**Switch and cost**

- **FR-001**: A config field `enable_tool_quality_report` (boolean, default `false`) MUST turn the report on. Env override `MCPPROXY_ENABLE_TOOL_QUALITY_REPORT`. It MUST apply on hot reload without a restart.
- **FR-002**: When the switch is off, MCPProxy MUST run no quality check, store nothing, and show no quality field, section, count or command output other than the "off" message (US3-2).
- **FR-003**: Quality checks MUST run only when a quality report is read (REST, CLI or Web UI), never in the background, never during discovery, never during a security scan.
- **FR-004**: Results MUST be cached in memory per (server, tool, tool hash, rule-set version). A cached result is reused until the tool's hash or the rule-set version changes. On each read, entries for tools that the server no longer has MUST be dropped; entries for a removed server, and all entries when the switch is turned off, MUST be dropped. The whole cache MUST hold at most 5,000 tool results; past that, the least recently read are dropped. Nothing is written to `config.db`.
- **FR-005**: Work MUST be bounded: per tool, the walk stops at depth 32, 512 properties per schema and 1 MiB of schema; per tool, at most 200 tips are kept (the rest are counted in `tips_dropped` and the tool is `partly_checked`); per request, at most 1,000 tools are checked and the rest are reported as "not checked: limit". Every check MUST run under a panic guard; a failing check marks that tool "could not check" and never stops other tools.

**Separation from security (the guarantee)**

- **FR-006**: A quality finding MUST NOT change any of: a scan finding list, a risk score, a server or per-tool scan verdict (including `clean`), finding counts, trust-mode decisions, tool approval records, hold reason or hold evidence, quarantine state (server or tool), scan jobs, or security activity rows.
- **FR-007**: A quality finding MUST NOT appear in the needs-attention list, the review queue, the security scan report (REST, CLI, Web UI), the server list's security column, the tray, or any notification.
- **FR-008**: The quality checks MUST live in their own package. That package MUST NOT import the scanner, runtime, storage or server packages, and MUST NOT produce `scanner.ScanFinding` values. The scanner, the approval code and the runtime decision code MUST NOT import the quality package. A standing import-guard test MUST enforce both directions.
- **FR-009**: A **separation test** MUST run the full security path (baseline scan, risk score, verdict, approval decision in each trust mode, attention list, review queue) on a fixture fleet with the report off, then with it on, and MUST assert that every security output is byte-identical. The fleet MUST include: a clean, auto-approved server; a server with a pending tool; a server with a held tool and hold evidence; and a quarantined server. The outputs compared MUST include: risk score, server verdict, per-tool verdicts, finding counts, trust-mode decisions, approval records, hold reason and evidence, quarantine state, the needs-attention list, the review queue, and the security report (REST and CLI). In the enabled run the test MUST read the quality report itself and assert that each of the five `q1` rules fired at least once on the fixtures meant for it, so the run cannot pass because the report did nothing. A separate case MUST assert that `mcpproxy upstream quality --fail-on-tips` exits 1 for a server with tips and for one with incomplete coverage, while the security outputs stay identical. The PR that adds it MUST show the test bites: a temporary mutation that feeds quality findings into the risk score or the verdict makes it fail (recorded in the PR body, not committed).
- **FR-010**: The quality result type MUST use its own words for level (`fix`, `consider`). It MUST NOT use the security words `severity`, `threat_level`, `threat_type`, `dangerous`, `warning`, `risk` or `verdict`.

**Rules (rule set `q1`)**

- **FR-011**: Rule set `q1` MUST contain exactly these five rules. Each is deterministic, offline and reads only the captured definition:

| Rule id | Fires when | Level | Path | Why it helps an agent |
|---|---|---|---|---|
| `tool-description-missing` | The tool description is empty or only whitespace. | `fix` | `description` | Without it, an agent picks the tool by name alone and often picks the wrong one. |
| `param-description-missing` | An input property has no `description`, or only whitespace. | `fix` | `input_schema:/properties/<name>` (nested: full pointer) | The agent must guess what value to pass. This is the main case in #2208. |
| `param-name-generic` | An input property **with no description** (the same condition as `param-description-missing`) has a name that, lowercased with `_` and `-` removed, is in a fixed list: `data`, `input`, `inputs`, `value`, `val`, `params`, `param`, `parameters`, `args`, `arg`, `arguments`, `payload`, `body`, `obj`, `object`, `item`, `info`, `stuff`, `thing`, `misc`. A described property never gets this tip, whatever its name (C1). | `consider` | as above | With neither a helpful name nor a description, the agent has nothing to go on; renaming is one of two ways to fix it. |
| `param-enum-undocumented` | An input property offers 2 or more choices, either as `enum` or as a `oneOf` / `anyOf` whose every branch has a `const`, and at least one choice is **opaque and not explained**. A choice is *opaque* when it is not a string, or is a string with no run of 4 or more ASCII letters (for example `A`, `B2`, `01`, `ro`; `ascending`, `draft`, `desc` are not opaque). An opaque choice is *explained* when the property's description contains it as a whole word (case-insensitive for strings, exact for numbers), or when its `const` branch has a non-empty `description`. One tip per property; the advice gives the count ("2 of 3 choices are not explained") and never quotes the values. | `consider` | as above | The agent sees codes but not what each one means, so it picks by guess (C5, C8). Self-explaining words need no glossary (C4). |
| `schema-description-disagree` | One of these four, each a real contradiction: (a) **required but cannot be sent**: when the whole input schema contains no `allOf`, `anyOf`, `oneOf`, `$ref`, `patternProperties` or `dependentSchemas` anywhere, a schema object with `"additionalProperties": false` lists a name in its `required` that is not in its `properties` (without `additionalProperties: false` the name is allowed, so no tip: C9, C10); (b) **unusable default**: a `default` is not one of the property's `enum` values (C11); (c) **unusable default**: a `default` does not match the declared `type` (C12); (d) a property description starts with "optional" (case-insensitive) while the property is in `required`. `default` is only an annotation and does not make a sent value invalid; it is flagged because an agent that copies it sends a value the schema rejects. | `fix` | path of the property, or `input_schema:/required` | The agent follows the text or the default, the server follows the schema, and the call fails. |

- **FR-012**: A tool's result MUST be one of: `checked` (with zero or more tips), `partly_checked` (with a reason and the tips found), or `not_checked` (with a reason: `schema_unparseable`, `limit`, `check_failed`). A tool is `partly_checked` when a walk cap was hit, `tips_dropped > 0`, or `skipped > 0` (reason lists each cause). `partly_checked` and `not_checked` MUST never be shown as "no tips".
- **FR-013**: Each tip MUST carry: rule id, level, path, the property name when there is one, and a fixed advice sentence per rule. A tip MUST NOT include any upstream description text.
- **FR-013a**: Tool names, property names and paths come from the upstream and MUST be made safe before they leave the quality package: every C0/C1 control character, DEL, and Unicode bidi/format character (category Cf) is replaced by U+FFFD; then the tool name and the property name are each cut to 128 characters and the path to 512 bytes (on a character boundary), with "…" added when cut. The CLI table output MUST print only these safe values. JSON output carries the safe values, plus the exact raw tool `name` as the identifier (FR-016). In `name`, every control and Unicode format/bidi character (category Cc or Cf) MUST be written as a `\uXXXX` escape, so the raw value stays exact but never renders as a control.
- **FR-014**: The rule set MUST have a version string (`q1`) in every result. Changing a rule's logic or the generic-name list MUST change the version.
- **FR-015**: Output order MUST be deterministic: tools by name, tips by path, then rule id.

**Surfaces**

- **FR-016**: `GET /api/v1/servers/{id}/tools/quality` MUST return `{enabled, rule_set, server_status, tools: [{name, display_name, status, reason?, skipped, tips_dropped, tips: [...]}], totals}`. `server_status` is `ok`, `quarantined` or `no_capture`; only `ok` carries tool results. `name` is the exact raw upstream tool name (JSON-escaped, never cut or changed) and is the key the Web UI uses to attach tips to a card; `display_name` is the safe form from FR-013a and is what humans see. When the switch is off it MUST return `200 {"enabled": false}` and run nothing. It MUST be admin-only: an agent token gets `403` before any check runs. The existing tools list (`GET /api/v1/servers/{id}/tools`) MUST NOT gain quality fields.
- **FR-017**: CLI `mcpproxy upstream quality <server> [--tool <name>] [--fail-on-tips] [-o table|json|yaml]` MUST print the same data. Exit codes: 0 normally; 1 with `--fail-on-tips` when there is a tip, a tool was not fully checked, `server_status` is not `ok`, or the report is off; the usual codes for errors.
- **FR-018**: MCPProxy MUST NOT show quality results to agents: no MCP tool, no field in `retrieve_tools`, `describe_tool` or any tool listing, no resource, no skill.
- **FR-019**: There MUST be no SSE event for quality results in `q1`. The Web UI reads the endpoint when the tools tab opens, and again when a `servers.changed` or `review.changed` event for that server arrives or a `config.reloaded` or `config.saved` event arrives.
- **FR-020**: In the Web UI, tips MUST appear only on the server's tool cards (so never for a quarantined server, whose cards are withheld), in a section titled "Authoring tips" with neutral styling (no red or amber, no security icon), and the line "Advice for the server author. This does not affect security." The tools tab MAY show one neutral line "N tools have authoring tips". Tips MUST NOT reuse `FindingChip` or the security colours.
- **FR-021**: The Web UI MUST show the field with the same label format as security findings (`inputSchema › properties › data`).
- **FR-022**: Docs MUST explain the report in `docs/features/tool-quality-report.md`, state the separation guarantee, list the rules, and say that third-party authoring linters (for example LintLang) can be run by server authors on their own, outside MCPProxy.

**External scanners**

- **FR-023**: `q1` MUST NOT add a quality or advisory channel to the external scanner contract. Until a later spec adds one, quality SARIF fed to an external scanner slot keeps today's security meaning, and the docs MUST say: do not register an authoring linter as a security scanner.

**Telemetry**

- **FR-024**: Telemetry MAY add one boolean `feature_flags.tool_quality_report_enabled`. It MUST NOT send tip counts, rule ids, tool names, server names or paths. If the flag is added, the schema version goes up by one and the docs are updated.

### Key Entities

- **Quality result (per tool)**: tool name, status (`checked` / `partly_checked` / `not_checked`), reason, rule-set version, list of tips. Lives only in memory, keyed by server, tool, tool hash and rule-set version.
- **Tip**: rule id, level (`fix` / `consider`), path, optional property name, advice sentence.
- **Rule set**: version string and the five rules. Compiled into the binary; no download, no config to edit rules.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: On the three #2208 controls, the report gives exactly: 0 tips, 1 tip (`tool-description-missing`), 2 tips (`param-description-missing`, `param-name-generic`). On the calibration controls C1–C12 (US1 scenario 5) it gives exactly the listed tips.
- **SC-002**: The separation test (FR-009) passes on every CI run, and the recorded mutation makes it fail.
- **SC-003**: With the switch off, a full run of the existing test suites shows no change in any API payload, CLI output or Web UI snapshot.
- **SC-004**: Checking a 3,000-tool fleet once takes under 1 second of CPU on a CI runner, and a repeat read with no tool changes does no new checks (cache hit).
- **SC-005**: An operator who sees a tip can tell, without other help, which tool, which field and what to change (checked in the Web UI review with a non-native English reader).

## Decisions

Each decision gives the choice, the reason, and the alternative that was rejected.

- **D1 — Native checks in a new leaf package, not in the detect engine and not as an external scanner.** Reason: anything inside the detect engine or the scanner plugin path becomes a `ScanFinding` and flows into the risk score, counts and per-tool verdict; keeping it out needs a filter at every reader, and one missed reader breaks the guarantee. A separate package with an import guard makes the separation structural. *Rejected: (a) a new detect check with an "advisory" tier — every reader of findings would need to learn to skip it; (b) an external-scanner plugin (for example a LintLang wrapper in Docker) — needs Docker, a new output contract and a second channel through the SARIF path, which is exactly the coupling the issue warns about. An external quality channel can be a later spec once `q1` shows the need.*
- **D2 — Write our own small rule set; cite LintLang, do not copy it.** LintLang is Apache-2.0, so copying would be allowed with attribution. But its H1/H3 checks are simple, a Python dependency is not acceptable in the core, and five rules written for MCP tool schemas are easy to own and test. The docs cite LintLang H1/H3 as prior art and point server authors to it. If an implementer adapts any rule text or list from it, `THIRD_PARTY_NOTICES.md` gets an Apache-2.0 entry, as for SkillSpector (Spec 122). *Rejected: bundling LintLang or porting its full rule set.*
- **D3 — Admin-only, never shown to agents.** Reason: the advice is for the operator and the server author, who can fix the tool. An agent cannot fix it, and extra text in agent surfaces costs tokens. Admin-only also matches how skills started (Spec 125 PR-1). *Rejected: showing tips to scoped tokens (no use case yet; can be opened later).*
- **D4 — Computed on read, cached in memory, never stored.** Reason: the checks are cheap and pure functions of the captured definition, so storing them adds a bucket, a migration and a purge path for no gain. *Rejected: running at discovery (adds cost to every refresh even when nobody looks).*
- **D5 — The SARIF `none` scoring is a separate bug, filed as #2217 and fixed in PR #2218, not part of this spec.** Reason: it is wrong today with or without this feature, and the fix (level `none`, kinds `pass` / `notApplicable` / `informational`, and `review` / `open` without a stated level add 0 to the score) is small and landed alone. This spec does not depend on it, because quality findings never enter the SARIF path. *Rejected: folding it in here, which would tie a small bug fix to a feature release.*
- **D6 — Separate words for levels (`fix` / `consider`).** Reason: if a tip says "warning" or "medium", people read it as security. *Rejected: reusing the severity scale.*
- **D7 — No SSE event, no attention kind, no notification.** Reason: advice is something you look at when you want to, not something that calls for action.
- **D8 — Calibration from the reporter's review (#2208, 2026-12-09).** Taken: the naming tip only for undescribed properties; enum tips only for opaque, unexplained choices, with `oneOf`/`const` branch descriptions counting as documentation; the required-name check only for closed objects (`additionalProperties: false`); defaults outside the type or enum flagged as unusable defaults; a stronger separation test (FR-009). Not taken: deferring the schema-disagreement rule. Its four sub-checks are now each a real contradiction, so it stays in `q1`. *Rejected: a looser enum rule ("description names none of the values"), which flags self-explaining words like `ascending`.*

## Assumptions

Recorded because the maintainer's rule is not to stop for questions (speckit.clarify answered by informed defaults):

- **A1 — Config name** `enable_tool_quality_report`, following `enable_skills` and `enable_web_ui`. Top-level, not under `security`, because it is not security.
- **A2 — Input schema only for parameter rules.** The output schema is not checked in `q1`; agents build arguments from the input schema, which is where #2208's problem is. The tool-description rule covers the description.
- **A3 — `title` does not count as a description** for `param-description-missing`. Many clients do not show `title` to the model.
- **A4 — "Optional" detection is one fixed rule** (description starts with "optional", case-insensitive, after trimming spaces and an opening bracket). No other natural-language parsing in `q1`, to keep it deterministic and free of false alarms.
- **A5 — Server instructions** (Spec 146) are not checked. They are free text, not a tool contract.
- **A6 — Both editions** get the feature. Personal edition value: an operator sees why a server's tools are called wrong and has something concrete to send upstream.
- **A7 — Rule-set changes are a code change.** No config to turn single rules on or off in `q1`. If people ask, a later version can add it.

## Out of Scope

- Rewriting or auto-fixing tool descriptions or schemas (including sending a "better" description to agents).
- Scoring or ranking servers by quality, publicly or in a registry.
- Blocking, holding or quarantining anything because of quality.
- An external quality/advisory channel in the scanner plugin contract (possible later spec, see D1).
- Quality checks on server instructions, resources, prompts or skills.
- The SARIF `none` scoring fix (#2217) and the "unreadable external output is reported as clean" behaviour (fact 6 above), which are security-path bugs handled on their own.

## PR slicing plan

1. **PR-1 — Engine and guard (backend, no surface).** New leaf package with rule set `q1`, the five rules, caps, statuses, deterministic order; unit tests per rule including the three #2208 controls; import-guard test (FR-008). Config switch (FR-001) wired but nothing reads it yet.
2. **PR-2 — REST, CLI, separation test, docs.** `GET /api/v1/servers/{id}/tools/quality` (admin-only, off → `enabled:false`), in-memory cache, `mcpproxy upstream quality`, the separation test with the mutation recorded in the PR body (FR-009), OAS update, `docs/features/tool-quality-report.md`, optional telemetry flag.
3. **PR-3 — Web UI.** "Authoring tips" section on tool cards, neutral styling, field labels shared with #2203, Playwright sweep and vitest covering: off (nothing shown), tips, `not_checked`, and that the needs-attention list and security report are unchanged.

Each PR goes through the standard review. PR-1 and PR-2 can be reviewed together if small.
