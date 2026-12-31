# Research: Server outcomes

Checked against `main` at 60a9f7a62 (2026-12-31).

## R1. Where the status comes from
**Decision**: extract the calculator input from `Runtime.GetAllServers`; read it for in-reach servers only.
**Rationale**: FR-003 asks for the same computation. A second copy would drift.
**Alternatives**: call `GetAllServers` per search (computes the whole fleet, counts tools, logs an Info line
per signed-in server); cache its result for 2 s like the reachable-server set (cheaper, but the outcome can
contradict the search in the same response right after a sign-in).

## R2. Discovery readiness
**Decision**: the existing stamp plus a mark for the first profile-index rebuild (plan D3).
**Rationale**: `applyInventoryGuarded` writes the shared index, then publishes the stamp in `complete()`,
then rebuilds profile indexes outside the approval lock. The stamp alone is early for profile searches.
**Alternatives**: publish the stamp after the rebuild (changes when dispatch starts to accept calls);
infer from the tool count (the spec forbids it).

## R3. Key order and truncation
**Decision**: outcome keys first, fit checked on the delivered text (plan D5).
**Rationale**: both truncation paths keep a prefix. `json.Marshal` of a map sorts keys, so
`unavailable_servers` would be last and cut first. The banner path also cuts back to a JSON break point, so
computing the retained size would copy truncator internals.
**Alternatives**: valid JSON with whole tools dropped (a new shape for every cut response); outcomes after
the banner (the text would then not begin with one JSON object, and the limit math changes).

## R4. Tool policy before the outcome in `describe_tool`
**Decision**: use the existing policy gate as it is.
**Rationale**: `EffectiveAnnotations` reads the state snapshot, not the index, so the FR-009 comparison
with and without an index document holds. A name the snapshot does not know counts as destructive, so under
a tier cap it is policy-denied and answers `not_found`, while a listed read tool gets the outcome. That
tells the caller only about tools its own profile admits.

## R5. Result `_meta`
**Decision**: after-list hook on the shared hooks.
**Rationale**: `ListToolsResult` carries a result `_meta`; two hooks of this kind exist already. No
instance sets a pagination limit today, so every list is a first page; the cursor check keeps the rule if
that changes.

## R6. Open questions of the spec
- **Wording**: [data-model.md](data-model.md). Two sentences are fixed by the spec.
- **`connecting` hint**: yes, "Try again in a few seconds." It is the one status that usually ends without
  the user.
- **Activity count**: not added. The `retrieve_tools` row stores the full response already.
