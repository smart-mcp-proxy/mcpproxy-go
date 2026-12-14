# Specification Quality Checklist: Web UI base path and opt-in framing

**Purpose**: Validate specification completeness and quality before proceeding to planning
**Created**: 2026-12-14
**Feature**: [spec.md](../spec.md)

## Content Quality

- [x] No implementation details (languages, frameworks, APIs) — security headers, config names and existing file anchors are named on purpose: they are the contract
- [x] Focused on user value and business needs
- [x] Written for non-technical stakeholders (as far as a security-header feature allows)
- [x] All mandatory sections completed

## Requirement Completeness

- [x] No [NEEDS CLARIFICATION] markers remain — the three undecided points are listed as OQ-1..OQ-3 for the maintainer
- [x] Requirements are testable and unambiguous
- [x] Success criteria are measurable
- [x] Success criteria are technology-agnostic (no implementation details)
- [x] All acceptance scenarios are defined
- [x] Edge cases are identified
- [x] Scope is clearly bounded
- [x] Dependencies and assumptions identified

## Feature Readiness

- [x] All functional requirements have clear acceptance criteria
- [x] User scenarios cover primary flows
- [x] Feature meets measurable outcomes defined in Success Criteria
- [x] No implementation details leak into specification

## Notes

- OQ-1 (personal-edition key storage under a base path) blocks the slice that implements FR-016's replacement, not the rest.
- 2026-12-14 revision: the header prefix moved to a separate opt-in ingress listener (FR-030..FR-039, maintainer decision on research option O3); OQ-2 resolved (`X-Ingress-Path` not read); OQ-4 added (same-origin frame exemption). This revision was self-checked only; the PR's review budget was already spent.
