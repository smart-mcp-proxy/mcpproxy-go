import Foundation

// MARK: - Catalog (Spec 109 FR-060/061)
//
// macOS-tray mirror of `GET /api/v1/catalog/search` — a source-agnostic,
// ranked view over every enabled registry ("catalog source"), fanned out in
// parallel server-side (`registries.SearchAll`). This is a distinct DTO from
// `RepositoryServer` (RegistryModels.swift): the existing
// `GET /api/v1/registries/{id}/servers` and MCP `search_servers` keep
// serving that shape unchanged (contracts/rest-api.md#catalog).

/// A source's own popularity signal — stars for a GitHub-hosted server,
/// install/download counts otherwise. Either field may be absent.
struct CatalogPopularity: Codable, Equatable {
    let stars: Int?
    let installs: Int?
}

/// The install target: either a remote URL or a local command + args, never
/// both.
struct CatalogInstall: Codable, Equatable {
    let url: String?
    let command: String?
    let args: [String]?
}

/// One required input (FR-061/065). `secretLike` already folds in the D13
/// name heuristic server-side, so the toggle default needs no client-side
/// re-derivation.
struct CatalogInput: Codable, Equatable {
    let name: String
    let description: String?
    let secretLike: Bool

    enum CodingKeys: String, CodingKey {
        case name, description
        case secretLike = "secret_like"
    }
}

/// One `GET /api/v1/catalog/search` result. Mirrors `registries.CatalogResult`.
///
/// `Identifiable.id` is deliberately an unambiguous composite of `source` and
/// `catalogID`, NOT the
/// bare catalog id: the backend de-dupes only by (source, id), so two enabled
/// sources can list the same catalog id and SwiftUI's `ForEach` would get
/// duplicate identities (dropped or misrendered cards). The wire field `id`
/// is exposed as `catalogID`.
struct CatalogResult: Codable, Identifiable, Equatable {
    let source: String
    /// The source's own entry id (JSON `id`); unique only within `source`.
    let catalogID: String
    let title: String
    let publisher: String?
    let verified: Bool
    let official: Bool
    let popularity: CatalogPopularity?
    let description: String
    let transport: String
    let install: CatalogInstall
    let requiredInputs: [CatalogInput]?
    let sourceCodeURL: String?
    let added: Bool
    /// The server-authoritative unique visible match for an Added card. This
    /// avoids comparing the catalog install target with redacted server URLs
    /// or command arguments after a prior session.
    let addedServerName: String?
    /// Wire `from_cache` (omitted when false): this hit came from the source's
    /// cached listing because its live search failed (Spec 109 D35).
    let fromCacheWire: Bool?

    /// True for a hit served from the source's cached listing. Shown as the
    /// "From cached list" badge; the source is also in `unavailable`.
    var fromCache: Bool { fromCacheWire ?? false }

    /// Globally unique list identity (and the key for per-card local state).
    /// Length prefixes keep the composition unambiguous when either value
    /// contains a hyphen or other delimiter-like text.
    var id: String { "\(source.utf8.count):\(source)\(catalogID.utf8.count):\(catalogID)" }

    enum CodingKeys: String, CodingKey {
        case source, title, publisher, verified, official, popularity, description, transport, install, added
        case catalogID = "id"
        case requiredInputs = "required_inputs"
        case sourceCodeURL = "source_code_url"
        case addedServerName = "added_server_name"
        case fromCacheWire = "from_cache"
    }
}

/// A catalog source that failed or timed out. Mirrors `registries.SourceError`.
struct CatalogSourceError: Codable, Equatable {
    let source: String
    let reason: String
    /// `cached_listing` when the hits for this source came from its cached
    /// listing instead of a live fetch (Spec 109 D35); nil otherwise.
    let fallback: String?
    /// RFC 3339: when that cached listing was last refreshed.
    let cachedAt: String?

    enum CodingKeys: String, CodingKey {
        case source, reason, fallback
        case cachedAt = "cached_at"
    }

    /// The one-line notice the Catalog view shows for this source. A source that
    /// answered from its cached listing says so; the others keep the original
    /// wording. Identical text on the Web UI (CatalogSearch.vue).
    var noticeLine: String {
        if fallback == "cached_listing" {
            return "\(source): live search unavailable (\(reason)); showing matches from its cached list"
        }
        return "\(source) (\(reason)) unavailable"
    }
}

/// The empty-query landing sections (FR-060), each capped at 12 server-side.
struct CatalogSections: Codable, Equatable {
    let official: [CatalogResult]
    let popular: [CatalogResult]
}

/// Response of `GET /api/v1/catalog/search`. Mirrors the REST DTO
/// (contracts/rest-api.md#catalog): `sections` is `null` for a non-empty
/// query.
struct CatalogSearchResponse: Codable {
    let query: String
    let results: [CatalogResult]
    let sections: CatalogSections?
    let unavailable: [CatalogSourceError]?
}

// MARK: - Secret refs (Spec 109 FR-065)
//
// `GET /api/v1/secrets/refs` — every keyring/env secret reference currently
// configured, values always masked. Used by the Add Server sheet's secret
// toggle (Catalog + Paste tabs) as the "taken names" set so two fields that
// would compute the same `SecretRefName` collide into `-2`, `-3`, … instead
// of silently overwriting one another (D28), mirroring the Web UI's
// `resolveSecretFields` (frontend/src/composables/useSecretFields.ts).

/// One entry of `GET /api/v1/secrets/refs`. Mirrors the masked shape written
/// by `handleGetSecretRefs` (internal/httpapi/server.go): `type`, `name`,
/// `original` — never the actual value.
struct SecretRefEntry: Codable, Equatable {
    let type: String
    let name: String
    let original: String?
}

/// Response wrapper for `GET /api/v1/secrets/refs`.
struct SecretRefsResponse: Codable {
    let refs: [SecretRefEntry]
    let count: Int?
}

/// The only keyring fields the Catalog form needs from `/secrets/config`.
/// Values and configured references deliberately stay outside this DTO.
struct KeyringAvailability: Codable, Equatable {
    let keyringAvailable: Bool
    let keyringReason: String?

    enum CodingKeys: String, CodingKey {
        case keyringAvailable = "keyring_available"
        case keyringReason = "keyring_reason"
    }
}

// MARK: - Import preview (Spec 109 FR-064), content-based
//
// `POST /api/v1/servers/import/json?preview=true` — the Paste tab's "detect
// before add" step. Distinct from `ImportResponse` (API/Models.swift), which
// models the simpler path-based `POST /api/v1/servers/import/path` summary
// the Import tab uses; this mirrors `httpapi.ImportedServerResponse`'s FR-064
// preview enrichment (`summary`, `tags`, `env`, `headers`) that the path-based
// response never carries.

/// One env-var or header field the import preview detected. Mirrors
/// `httpapi.EnvFieldPreview` / `HeaderFieldPreview`: `secret_like` already
/// folds in the D13 name heuristic, so the toggle default needs no
/// client-side re-derivation.
struct ImportPreviewField: Codable, Equatable {
    let name: String
    /// The pasted text has a value for this field. The preview never says
    /// what it is.
    let valuePresent: Bool
    let secretLike: Bool
    let emptyOrPlaceholder: Bool

    enum CodingKeys: String, CodingKey {
        case name
        case valuePresent = "value_present"
        case secretLike = "secret_like"
        case emptyOrPlaceholder = "empty_or_placeholder"
    }
}

/// One detected server in an import preview. Mirrors
/// `httpapi.ImportedServerResponse` (only the fields the Paste tab needs).
struct ImportPreviewServer: Codable, Equatable {
    let name: String
    let `protocol`: String
    let url: String?
    let command: String?
    let args: [String]?
    let summary: String?
    let tags: [String]?
    let env: [ImportPreviewField]?
    let headers: [ImportPreviewField]?
}

/// Response of `POST /api/v1/servers/import/json` (preview or real). Mirrors
/// `httpapi.ImportResponse`; only `format` and `imported` are decoded here —
/// the Paste tab only ever previews (`imported.first`), never calls this
/// endpoint to perform the real add (it posts the resolved config to
/// `POST /api/v1/servers` instead, same as the Manual tab).
struct ImportPreviewResponse: Codable {
    let format: String?
    let imported: [ImportPreviewServer]
}
