# Research: Auto Routing Mode

## R1. Spec passages that are stale against `main` (2026-12-23)

| Spec says | `main` does | Reading used |
|---|---|---|
| `code_execution` disabled leaves a stub on the retrieve rung (Edge Cases) | the tool is absent everywhere when disabled (#1236) | measure what is listed |
| `tool_response_mode` changes and every reload republish the retrieve surface (FR-012) | publication is guarded by a content fingerprint | the first half of FR-012 is done; per-recipient delivery is not |
| the fixed retrieve endpoint carries no default instructions over HTTP (FR-019) | it does, per caller (`instructionsForCaller`) | FR-019's "named addition" is no longer one |
| `context.disable_management` guidance in instructions | instructions are already composed per caller | extend that hook in slice 2 |
| built-ins are `describe_tool`, `set_profile`, `call_tool_*`, `read_cache`, management | also `profiles`, `credentials`, `policy` and the three skill tools, each filtered per caller | measure after the production filters, never from a list of names |

New since the spec: `/mcp/s/<server>` and `/mcp/oauth` (fixed surfaces, never
auto-routed), aggregated upstream resources (not part of `tools/list`, so not
measured), and the remote ingress (a caller sees the remote allow-list; its
surface is chosen by `remoteMode`, so it is not auto-routed).

## R2. Measure through `tools/list` on internal instances

- **Decision**: one internal `MCPServer` per candidate, with the production filter list and the `maxResultSizeChars` hook, asked with `HandleMessage`.
- **Rationale**: SC-002 requires equality with the served bytes. Anything that rebuilds the listing by hand drifts when a filter is added.
- **Rejected**: reusing `p.directServer` (renders one serialization only) and `p.hooks` (activity, session and activation hooks would see phantom requests).

## R3. Cache counts by payload hash

- **Decision**: render and filter on each initialize, tokenize only unseen bytes.
- **Rationale**: the inputs of a listing are many (approvals, profiles, annotations, signature cache). Hashing the output covers them all. Tokenizing dominates: about 80 ms for 133k tokens; rendering 527 tools takes single-digit milliseconds.
- **Rejected**: an explicit revision composed of input versions. A missed input would reuse a wrong verdict silently.

## R4. A preview before serving

- **Decision**: slice 1 decides and records; `/mcp` keeps serving `retrieve_tools`.
- **Rationale**: serving needs session bindings, idle expiry for every HTTP session (a change in all modes) and per-recipient notifications. Recording first lets the maintainer compare verdicts with real fleets at no risk to a session.
- **Rejected**: accepting `auto` and serving a fixed rung without saying so. The payload has `applied: false` and startup logs a warning.

## R5. Settlement source

- **Decision**: a server is settled when discovery completed (`stateview.ToolsDiscovered`) and, if it lists tools, the direct catalog holds or withholds at least one of them; or when retries stopped; or 15 s after admission.
- **Rationale**: `ToolsDiscovered` alone precedes publication, so a session could measure a catalog that lacks the server.
