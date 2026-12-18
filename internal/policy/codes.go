package policy

// Issue codes. Errors make a document invalid; warnings never do.
const (
	// Format and parse errors.
	CodeInvalidSyntax  = "invalid_syntax"
	CodeInvalidType    = "invalid_type"
	CodeUnknownField   = "unknown_field"
	CodeDuplicateKey   = "duplicate_key"
	CodeTooLarge       = "too_large"
	CodeUnknownVersion = "unknown_version"

	// Feature gate (FR-004).
	CodeUnknownFeature     = "unknown_feature"
	CodeUnsupportedFeature = "unsupported_feature"
	CodeUnlistedFeature    = "unlisted_feature"

	// Value errors.
	CodeInvalidSlug   = "invalid_slug"
	CodeReservedSlug  = "reserved_slug"
	CodeInvalidEnum   = "invalid_enum"
	CodeInvalidGlob   = "invalid_glob"
	CodeInvalidValue  = "invalid_value"
	CodeTooLong       = "too_long"
	CodeSelfReference = "self_reference"
	// CodeAllServersMixed: "*" (all servers) is not the only servers entry.
	CodeAllServersMixed = "all_servers_mixed"

	// Rule errors.
	CodeDuplicateRuleID          = "duplicate_rule_id"
	CodeInvalidSelector          = "invalid_selector"
	CodeMatchNotAllowed          = "match_not_allowed"
	CodeRequireWithoutConditions = "require_without_conditions"
	CodeLimitNotAllowed          = "limit_not_allowed"
	CodeLimitMissing             = "limit_missing"
	CodeInvalidLimit             = "invalid_limit"
	CodeInvalidMatcher           = "invalid_matcher"
	CodeInvalidPath              = "invalid_path"
	CodePathNotAbsolute          = "path_not_absolute"
	CodeInvalidRegex             = "invalid_regex"
	CodeInvalidCEL               = "invalid_cel"

	// Binding errors.
	CodeDuplicateBinding = "duplicate_binding"
	CodeModeNotAllowed   = "mode_not_allowed"
	CodeInvalidSubject   = "invalid_subject"
	CodeMissingProfile   = "missing_profile"

	// Size limits (spec Edge Cases).
	CodeTooManyProfiles = "too_many_profiles"
	CodeTooManyRules    = "too_many_rules"
	CodeTooManyValues   = "too_many_values"

	// Warnings.
	CodeUnknownServer         = "unknown_server"
	CodeUnknownTool           = "unknown_tool"
	CodeUnknownToken          = "unknown_token"
	CodeUnknownClient         = "unknown_client"
	CodeUnknownProfile        = "unknown_profile"
	CodeNoServers             = "no_servers"
	CodeServerPattern         = "server_pattern"
	CodeServerOutsideProfile  = "server_outside_profile"
	CodeAllowRestrictsNothing = "allow_restricts_nothing"
	CodeDisjointRequires      = "disjoint_requires"

	// Migration warnings (FromConfig, BindingsFromRecords).
	CodeBindingConflict   = "binding_conflict"
	CodeOwnedTokenSkipped = "owned_token_skipped"
	CodeDuplicateProfile  = "duplicate_profile"
	// CodeAllServersNotMigrated: a pre-#2315 "*" entry dropped by the
	// migration (it matched no server then).
	CodeAllServersNotMigrated = "all_servers_not_migrated"
)

// Limits of the spec's Edge Cases (FR-006).
const (
	// MaxWarnings caps the warnings one Validate returns.
	MaxWarnings       = 1000
	MaxDocumentBytes  = 1 << 20
	MaxProfiles       = 200
	MaxRules          = 2000
	MaxListValues     = 64
	MaxCELLength      = 2048
	MaxRegexLength    = 512
	MaxPathSegments   = 8
	MaxRuleIDLength   = 64
	MaxTitleLength    = 80
	MaxDescriptionLen = 500
	MaxLimitPerWindow = 10000
)
