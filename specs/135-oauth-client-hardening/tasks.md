# Tasks: Harden the OAuth Client Role (Spec 135)

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md` in this directory.
**Tests**: required (constitution V, TDD). Every implementation task starts with a failing test named in `plan.md` "Test plan".
**Organisation**: phases follow the plan's three delivery PRs ("Delivery"); inside a PR, tasks carry the user story they serve. Tasks marked `[x]` landed in PR-1 (branch `claude/spec135-pr1-iss`).

Format: `- [ ] T### [P?] [US?] description (file)`. `[P]` = can run in parallel with the other `[P]` tasks of the same phase (different files, no dependency).

---

## Phase 1: Setup (PR-1)

- [x] T001 Bump `github.com/mark3labs/mcp-go` v1.0.0 → v1.6.0 and `go mod tidy` (`go.mod`, `go.sum`) — FR-019, R1
- [x] T002 Record every upstream behaviour change as adopted, neutralised or corrected (`specs/135-oauth-client-hardening/research.md` R1a)
- [x] T003 Neutralise the v1.3 refresh-provenance rule: `oauth.WithRefreshProvenance` and the store answer under it (`internal/oauth/refresh_provenance.go`, `internal/oauth/persistent_token_store.go`, `internal/upstream/core/oauth_refresh.go`); test `TestRefreshProvenance_*` (`internal/oauth/refresh_provenance_test.go`)
- [x] T004 [P] Extend the in-repo test authorization server with `AdvertiseIss`, `IssMode`, `WrongIssuer`, `RejectApplicationType`, `RegistrationRequests()`, `TokenRequestCount()` (`tests/oauthserver/`) — plan "Fake authorization server" (deviation: extends `tests/oauthserver` instead of a new `internal/oauth/oauthtest`)

## Phase 2: Foundational — strict callback parse (PR-1, FR-001, plan D1)

- [x] T005 Test `TestParseCallbackQuery_Strict` / `_KeepsIssPresence` (`internal/oauth/callback_parse_test.go`)
- [x] T006 `oauth.ParseCallbackQuery` + `ErrInvalidCallback` + `CallbackResult{Query url.Values}` (`internal/oauth/callback_parse.go`)
- [x] T007 Loopback callback: parse first, no waiter taken on rejection, waiter channel carries `CallbackResult`, `iss_present` logged (`internal/oauth/config.go`); test `TestLoopbackCallback_StrictParse_WaiterKept`
- [x] T008 [P] Remote callback hands its parsed query on instead of its inline check (`internal/oauth/remote_callback.go`); existing `TestRemoteCallback*`
- [x] T009 [P] Broker callback runs the parse; a rejection keeps the pending flow (`internal/serveredition/api/credential_handlers.go`); test `TestCredentialsCallback_StrictParse_RepeatedCodeRejectedFlowKept` (`-tags server`)
- [x] T010 One waiter per flow: `getAuthorizationURLQuick` returns the registered channel and `waitForOAuthCallbackAsync` consumes it (`internal/upstream/core/connection_oauth.go`); test `TestCallback_ArrivesBeforeAsyncConsumer` (`internal/upstream/core/oauth_callback_handle_test.go`)
- [x] T011 Flow test against the test server: `iss` reaches the flow intact for every `IssMode`, repeated `iss` refused before delivery (`internal/oauth/callback_iss_flow_test.go`)

## Phase 3: User Story 5 — DCR application type (PR-1, P2, FR-016, plan D5)

**Independent test**: registration bodies recorded by `tests/oauthserver` carry `native` for loopback `http` and `web` otherwise.

- [x] T012 [US5] Tests `TestDCR_ApplicationType`, `TestDCR_RejectApplicationType_NoRetry`, `TestApplicationTypeFor` (`internal/oauth/dcr_application_type_test.go`)
- [x] T013 [US5] Registration-body rewrite in the transport wrapper (mcp-go maps `127.0.0.2` to `web`) (`internal/oauth/dcr_application_type.go`, `internal/oauth/transport_wrapper.go`)
- [x] T014 [US5] Docs: "What the callback accepts", "Client registration type", malformed-response troubleshooting (`docs/features/oauth-authentication.md`)

**Checkpoint PR-1**: `go list -m github.com/mark3labs/mcp-go` ≥ v1.4.0; the existing `internal/oauth` and `internal/upstream/core` OAuth suites green.

---

> **PR-2 is delivered in slices** (decision recorded 2026-11-28). PR-2a ships the
> RFC 9207 `iss` decision (D2) together with the backend part of its opt-out,
> because the plan requires the first enforcement to ship with the escape hatch:
> T018–T021, T022 for `MCPX_OAUTH_ISSUER_MISMATCH` only, T031 config field (struct,
> merge, projections, OAS, docs; the PATCH route and the two editors stay with
> PR-3's editor work) and T032's callback branch. D2's expected issuer is taken
> from the handler's metadata at authorization-URL time, as the plan's "Where the
> snapshot comes from" allows, until the D0 resolver lands; `fallback` is not yet
> told apart from `discovered` (same accept/refuse outcome, the difference is only
> the not-persisted `protected` flag). Later PR-2 slices: D0 (T015–T017), D3
> (T023–T024, resolver skip branch), D4 (T025–T030), the other two codes.
>
> PR-2b ships D3 (T023–T024, the resolver's skip branch, and
> `MCPX_OAUTH_METADATA_ISSUER_MISMATCH`) ahead of D0. The checks live in
> `internal/oauth/discovery_issuer.go`; D0 folds them into its `Snapshot`.
> Decisions: (1) with no issuer in PRM, a document found at a path form of the
> MCP URL may name the MCP URL or its origin, because many servers answer
> every well-known path with their origin's document; (2) the RFC 8414 suffix
> form (`{path}/.well-known/oauth-authorization-server`) is kept for path
> issuers, since it is derived from the whole issuer; (3) a document without
> `authorization_endpoint` or `token_endpoint` is skipped, not refused; (4) the
> scope lookup at the MCP origin discards a refused document and reads the
> scopes from the checked document of the issuer PRM names, instead of ending
> the sign-in: that origin is not the authorization server there; (5) when the
> URL derived from endpoint overrides is unreachable at config build, the
> wrapper serves the synthetic document and may later serve the real one, as
> before; that one is issuer-checked too, and D0's `Snapshot` ends the switch. Still
> with D0: when no document is found at all, mcp-go runs its own discovery and
> origin fallback, as before.
>
> PR-2d ships the D0 resolver and `Snapshot` (T015, T016); the last-hop guard
> (T017) follows on its own. Decisions: (1) a config without a snapshot is still
> built when the metadata is unavailable, so a valid stored access token keeps
> working; the wrapper takes the snapshot at the first metadata request and
> never changes it after that; (2) `fallback` needs every well-known URL to
> answer "no such document": a transport error, 5xx, 408, 429, an incomplete
> document or an unclear PRM answer is an outage, not proof of absence; (3) the
> login validator keeps its own uncached fetch, because it reports the current
> state to the user, but runs the same candidate search and check, so a refusal
> ends it too; (4) the scope lookup reads the resolver's cached document after a
> refusal, as in PR-2b; (5) 401 and 403 on a well-known URL still count as "no
> such document", as in mcp-go: static hosts answer 403 for a missing file, and
> the default endpoints are on the issuer's own host; (6) a server that does not
> answer the POST probe with 401 is probed with a GET, where an SSE server sends
> its challenge, because mcp-go no longer reads it for discovery.
>
> PR-2e ships the last-hop guard (T017). Decisions: (1) the mark carries the
> endpoint and the credential values the caller took from this flow or the stored
> row; stored issuer bindings join the check with D4 (T025–T028); (2) the token
> endpoint of a code exchange is the one recorded when the sign-in started;
> (3) `oauth.extra_params` of class 1, 3 and 4 are left out of the authorization
> URL with a warning instead of failing the sign-in, as FR-010b asks; the rest of
> `ClassifyExtraParam` stays with D4; (4) a provider that serves both endpoints
> at one URL gets the extra parameters in the token form only; (5) token
> revocation (`internal/oauth/revoke.go`) keeps its own client and checks.
>
> PR-2f shipped the record fields and `storage.BindOAuthIssuer` (T025, part of
> T026). PR-2g ships the refresh path of T026 and T027 and
> `MCPX_OAUTH_ISSUER_CHANGED` (part of T022): `internal/oauth/issuer_binding.go`,
> `ensureIssuerBound` in `internal/upstream/core/oauth_refresh.go`. Decisions:
> (1) when the operator sets both the authorization and the token endpoint, the
> binding is the synthetic one even if a document was fetched, so a metadata
> outage is not a change; (2) a difference found while a metadata address was
> failing postpones the refresh instead of reporting a change, and sends nothing
> either way; (3) one trailing slash is ignored, as in D3; (4) a sign-in with a
> registration of another server registers a new client and stores it with the
> token, so an abandoned sign-in leaves the old row; the issuer-transition DCR
> write stays with T030; (5) the login stores its binding and `MixUpProtected`;
> (6) `CredentialsIssuer` is not set: the library compares the issuer only and
> knows neither the target nor the overrides, so the row is checked first and
> the library gets the issuer of the checked metadata.
>
> PR-2h ships the access-token part of T026/T027: `RefreshBinding.Check` runs in
> `PersistentTokenStore.GetToken` before a token is handed out, and again on the
> token a refresh found stored. Decisions: (1) the access token goes to the MCP
> server, not to the authorization server, so a connection without a snapshot,
> or with provisional metadata, keeps serving a valid one, and provisional
> metadata never binds an unbound row; (2) a failed binding write (disk full)
> does not stop a token that is still the stored one, while FR-011 stays strict
> for everything sent to an authorization server; (3) an incomplete or too large
> row is refused, and the sign-in prompt says why. Known gap, accepted under (1):
> a too large unbound row whose proactive refresh was refused under provisional
> metadata is still served until the reactive refresh window or the next full
> discovery. Still open in T026/T027: the
> in-memory store, freshness (FR-009b: a live connection keeps its snapshot, so
> a change is noticed at the next connect), and the binding precondition in the
> refresh save. A configured secret is still sent at a sign-in to the new server
> until T028.
>
> PR-2i ships the provenance part of T028 (FR-012): bucket
> `oauth_static_client_bindings` (`internal/storage/oauth_static_secret.go`),
> `oauth.EnsureSecretsBound`, checked before the browser opens, before the code
> exchange and before a refresh that carries the secret. Decisions: (1) the key
> is the server name plus the fingerprint; the incarnation is not in it, because
> writes need the current credential binding, a delete or replacement purges the
> entries in its own transaction, and a rename moves them; (2) an entry whose
> secret is no longer configured is removed when the next secret is recorded,
> not at the config commit, which does not know the resolved values; until then
> the old value stays refused, which is the safe side; (3) the value is not
> sealed: it names a server and holds no credential; (4) a row bound by PR-2g or
> PR-2h before the bucket existed supplies the binding while nothing is recorded
> for the server, and its first use records it. Known gap, accepted: a logout
> or OAuth edit between the upgrade and the first use loses it, as it does for
> a row that was never bound; (5) the way out when the same secret is right for the new
> server is to remove and re-add the server; (6) an entry also keeps the origin
> of the token endpoint, compared when `oauth.token_endpoint` is configured,
> because the issuer does not say where the secret goes then; (7) a configured
> metadata address is compared exactly, without D3's trailing slash. Still open in T028: refusing two
> spellings of one credential in `oauth.extra_params`, and full redaction of
> them in the debug logs. Token revocation at logout (`internal/oauth/revoke.go`)
> does not check any issuer binding yet. Without a database nothing is checked
> (the in-memory store follows).

## Phase 4: Enforcement core (PR-2, plan D0)

- [x] T015 Test `TestResolver_ScopeAndLoginValidatorPathsTerminal`, `TestResolver_LibraryNeverRunsOwnCandidateLoop` (`internal/oauth/issuer_resolver_test.go`)
- [x] T016 `oauth.ResolveASMetadata` + immutable `Snapshot` used by preflight, scope discovery, login validator, configured URL and wrapper (`internal/oauth/issuer_resolver.go`, `internal/oauth/config.go`, `internal/oauth/discovery.go`)
- [x] T017 `SendContext` + `GuardedTransport` on the wrapper, direct refresh and broker clients; `CheckAuthorizationURL` (`internal/oauth/guard.go`, `internal/upstream/core/client.go`, `internal/serveredition/broker/oauth_connector.go`); tests `TestGuard_*`, `TestAuthorizationURL_*`

## Phase 5: User Story 1 — wrong-AS sign-in refused (PR-2, P1, FR-002–FR-005, plan D2)

**Independent test**: a mix-up against the test server (honest H, hostile A) sends nothing to A's token endpoint.

- [x] T018 [US1] Test `TestDecideIssuer_Matrix` (`internal/oauth/issuer_test.go`)
- [x] T019 [US1] `IssuerSource`, `ExpectedIssuer`, `DecideAuthorizationResponseIssuer`, `IssuerMismatchError` (`internal/oauth/issuer.go`)
- [x] T020 [US1] Waiter carries `{exp, skip}`; decision in the callback handler before the page; `CallbackResult.Err` (`internal/oauth/config.go`, `internal/oauth/callback_parse.go`); test `TestCallback_DecisionBeforePage`
- [x] T021 [US1] `exchangeAuthorizationCode` repeats the decision and uses `ProcessAuthorizationCallback` for discovered/configured (`internal/upstream/core/connection_oauth.go`); tests `TestMixUp_HonestIssRefusedInHostileFlow`, `TestLogin_IssAbsentNotAdvertised_UnprotectedFlag`, `TestLogin_ErrorResponseWrongIss`, AST guard `TestOAuthIssuerChecks_AllExchangePaths`
- [ ] T022 [US1] Codes `OAuthIssuerMismatch` (done in PR-2a, with its `docs/errors` page), `OAuthIssuerChanged`, `OAuthMetadataIssuerMismatch` (done in PR-2b, with its page) + catalog (`internal/diagnostics/codes.go`)

## Phase 6: User Story 4 — discovery issuer equality (PR-2, P2, FR-006–FR-008, plan D3)

- [x] T023 [US4] Tests `TestDiscovery_Issuer_*`, `TestDiscovery_EscapedPathSiblingNotAccepted`, `TestMetadata_CrossOriginRedirectRefused`, `TestDiscovery_PolicyPartition_*` (`internal/oauth/discovery_issuer_test.go`)
- [x] T024 [US4] `metadataCandidates` with issuer, equality in `findWorkingMetadataDoc`, `metadataCheckRedirect`, policy-keyed preflight cache, wrapper serves only its snapshot (`internal/oauth/discovery.go`, `internal/oauth/discovery_cache.go`, `internal/oauth/transport_wrapper.go`)

## Phase 7: User Stories 2 and 3 — issuer-bound rows, upgrade without re-login (PR-2, P1, FR-009–FR-013, plan D4)

- [x] T025 [US2] Record fields `Issuer`, `DiscoveryTarget`, `IssuerSource`, `MixUpProtected` (`internal/storage/models.go`); test `TestRecordJSONUnchangedWithoutIssuer`
- [ ] T026 [US3] `storage.BindOAuthIssuer` CAS + `oauth.EnsureBound` (`internal/storage/oauth_binding.go`, `internal/oauth/persistent_token_store.go`); tests `TestUpgrade_LegacyRowsBindOnFirstUse_*`, `TestBindOAuthIssuer_RevisionRace`
- [ ] T027 [US2] Replace `WithRefreshProvenance` (T003) with the row's binding; `CredentialsIssuer` in strict mode; `SendSnapshot` (`internal/upstream/core/oauth_refresh.go`, `internal/oauth/config.go`); tests `TestSwap_NoCredentialReachesNewAS_*`
- [ ] T028 [US2] Static-client provenance bucket `oauth_static_client_bindings`, `EffectiveExtras`, `ClassifyExtraParam` (`internal/storage/`, `internal/oauth/`); tests `TestStaticProvenance_*`, `TestClassifyExtraParam_PrecedenceAndAliases`
- [x] T029 [US2] `CredentialCheckRedirect` on all credential clients + AST guard (`internal/oauth/`, `internal/upstream/core/client.go`); tests `TestCredentialCheckRedirect_PostNotFollowed`, `TestRefreshWithStoredCredentials_RedirectNotFollowed`, `TestOAuthConnector_Complete_TokenRedirectNotFollowed`, `TestOAuthHTTPClientsHaveCheckRedirect`. Shipped on its own ahead of D0 (it needs no snapshot), including the broker client
- [ ] T030 [US2] Issuer-transition DCR write and login CAS on the OAuth write counter (`internal/storage/oauth_binding.go`, `internal/upstream/core/oauth_stale_dcr_client.go`); tests `TestDCRWrite_IssuerTransitionDifferentID_Concurrent`, `TestLogin_DelayedAResultAfterBLogin_Discarded`

## Phase 8: User Story 6 — per-server opt-out (PR-2, P2, FR-014–FR-015, plan D6)

- [ ] T031 [US6] `oauth.skip_issuer_validation` at the five wiring points, excluded from `OAuthConfigChanged`, PATCH accepts it alone (`internal/config/config.go`, `internal/oauth/serverfields.go`, `oas/`, `frontend/src/`, `native/macos/MCPProxy/`); test `TestFR015_*`
- [ ] T032 [US6] Resolver and callback skip branches (`internal/oauth/issuer.go`, `internal/oauth/issuer_resolver.go`); tests `TestSkip_*`

---

## Phase 9: User Story 7 — broker `iss` (PR-3, P3, plan D6)

- [x] T033 [US7] `AuthBrokerConfig.Issuer` → `ConnectorConfig.Issuer`; decision before the error branch (`internal/config/`, `internal/serveredition/broker/oauth_connector.go`, `internal/serveredition/api/credential_handlers.go`); tests `TestBroker_Iss_{Set,Unset,ErrorWithWrongIss}` (`-tags server`)

## Phase 10: Surfaces and polish (PR-3, FR-017–FR-018, plan D7)

- [ ] T034 [P] Doctor `oauth_issuer_status` + `GET /api/v1/diagnostics` + golden (`internal/management/`, `contracts/doctor-issuer-binding.json`)
- [ ] T035 [P] Server projection fields (issuer origin, source, `mix_up_protected`) in REST, `auth status`, Web UI ServerDetail, macOS detail (`internal/contracts/`, `cmd/mcpproxy/`, `frontend/src/views/ServerDetail.vue`, `native/macos/MCPProxy/`)
- [ ] T036 [P] Error pages `docs/errors/MCPX_OAUTH_ISSUER_MISMATCH.md`, `…_ISSUER_CHANGED.md`, `…_METADATA_ISSUER_MISMATCH.md` + on-disk assertion (`internal/diagnostics/catalog_test.go`)
- [ ] T037 `scripts/test-oauth-client-hardening-e2e.sh` with the test server as a helper binary (`tests/oauthserver/cmd/`)
- [ ] T038 Real-provider check (`verification/providers.md`), SC-004
- [ ] T039 CLAUDE.md "Recent Changes" entry at merge

## Dependencies

- PR-1 (T001–T014) first; T003 is replaced by T027.
- PR-2: Phase 4 → Phases 5–8 (US1, US4, US2/US3 share the resolver and snapshot; US6 last because it wraps every check).
- PR-3 after PR-2 (surfaces read the stored binding and codes).

## Implementation strategy

PR-1 changes behaviour for FR-001, FR-016 and the upstream changes adopted in research.md R1a (metadata without `issuer` is refused). PR-2 is the first PR whose own checks can refuse a provider that works today, so it ships with the opt-out (US6). PR-3 adds the surfaces, broker and e2e.
