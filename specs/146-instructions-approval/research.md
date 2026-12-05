# Research: Reviewed Upstream Server Instructions

## R1 — Why not fold instructions into the tool approval hash?

A tool hash change holds the tool. Instructions belong to the server, not to one tool; folding them into every tool hash would hold every tool on an instructions edit (rule 3 of the spec: instructions never hold a tool) and would change golden-pinned hashes. Rejected.

## R2 — Why a per-server record like skills, not a pseudo-tool record?

A pseudo-tool (`initialize_instructions` in `tool_approvals`) would leak into tool counts, search index, structural gate, review fingerprints and every tool surface that enumerates records. The skills gate already solved "reviewed text with its own lifecycle"; reusing its shape costs one bucket and one rule.

## R3 — Serve approved copy vs. serve nothing while held

Serving nothing on every change breaks agents whenever a server touches its text (worse for varying text). Serving the approved copy keeps reviewed guidance, and the copy is mcpproxy-held, so the upstream cannot alter it. Chosen. Exception: blocked, pending, absent.

## R4 — Normalization of varying text

Considered stripping dates/ids before hashing. Any normalization is a hole an attacker can hide steering in (Spec 122 allow-list lesson). Exact bytes chosen; flood handled by D8 and `upstream_instructions: off`.

## R5 — Serve-time re-scan

Today every serve re-scans (cached). After this spec, the decisive scan is at capture. Keeping a serve-time check only for automatic approvals preserves today's "a newer bundle withholds a now-flagged text" without overriding an operator's explicit decision.

## R6 — Token cost

Cap 8 KiB ≈ 2,000 tokens per server. `/mcp/s/<server>`: once per `initialize`. Default endpoints with PR #2154 as written: each `retrieve_tools` / `describe_tool` result carries the text of every distinct server in it — a scratch-core measurement took a 5-tool response from ~2.8 KB to ~10.6 KB, every call, compact mode included. Typical servers send 0–1 KiB; most send none. Proposed bound (D9): once per session per (server, approved hash) in `retrieve_tools`.
