package secret

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/zalando/go-keyring"
)

// NewResolver returns a safe proxy-scoped resolver with file reads disabled.
// Production code must use config.BuildSecretResolver or another explicit policy;
// tests that need legacy wildcard upstream behaviour use NewTestWildcardResolver.
func NewResolver() *Resolver {
	return NewResolverWithOptions(ResolverOptions{
		Scope:      ScopeProxy,
		FilePolicy: NewDisabledFilePolicy(ScopeProxy),
	})
}

// NewTestWildcardResolver is the pre-#1721 upstream wildcard resolver for tests only.
func NewTestWildcardResolver() *Resolver {
	return NewResolverWithOptions(ResolverOptions{
		Scope:      ScopeUpstream,
		FilePolicy: NewWildcardFilePolicy(ScopeUpstream),
	})
}

// NewResolverWithOptions builds a resolver for production use.
func NewResolverWithOptions(opts ResolverOptions) *Resolver {
	policy := opts.FilePolicy
	if policy == nil {
		policy = NewWildcardFilePolicy(opts.Scope)
	}
	policy.Scope = opts.Scope

	r := &Resolver{
		providers:  make(map[string]Provider),
		scope:      opts.Scope,
		filePolicy: policy,
	}

	guard := opts.Scope == ScopeUpstream
	r.RegisterProvider(SecretTypeEnv, NewEnvProvider(guard))
	r.RegisterProvider(SecretTypeFile, NewFileProvider(policy))
	r.RegisterProvider("keyring", NewKeyringProvider())

	return r
}

// Scope returns the resolver's scope.
func (r *Resolver) Scope() ResolveScope {
	if r == nil {
		return ScopeUpstream
	}
	return r.scope
}

// FilePolicy returns a copy of the file policy, if any.
func (r *Resolver) FilePolicy() *FilePolicy {
	if r == nil || r.filePolicy == nil {
		return nil
	}
	cp := *r.filePolicy
	cp.AllowedRoots = append([]string(nil), r.filePolicy.AllowedRoots...)
	cp.Deny.AdminKeyPaths = append([]string(nil), r.filePolicy.Deny.AdminKeyPaths...)
	return &cp
}

// RegisterProvider registers a new secret provider
func (r *Resolver) RegisterProvider(secretType string, provider Provider) {
	r.providers[secretType] = provider
}

// ForKeyringRecovery returns a read-only view for both the dependency check
// and construction of its replacement. Ordinary reads (including stdio env)
// keep the provider's session discovery and D-Bus activation behavior.
func (r *Resolver) ForKeyringRecovery() *Resolver {
	if r == nil || r.backgroundKeyring {
		return r
	}
	background := *r
	background.backgroundKeyring = true
	return &background
}

// Resolve resolves a single secret reference
func (r *Resolver) Resolve(ctx context.Context, ref Ref) (string, error) {
	provider, exists := r.providers[ref.Type]
	if !exists {
		return "", fmt.Errorf("no provider for secret type: %s", ref.Type)
	}

	if !provider.CanResolve(ref.Type) {
		return "", fmt.Errorf("provider cannot resolve secret type: %s", ref.Type)
	}

	if r.backgroundKeyring {
		if keyring, ok := provider.(*KeyringProvider); ok {
			if value, err, handled := readUpstreamKeyring(ctx, keyring, ref); handled {
				return value, err
			}
		}
	}
	if !provider.IsAvailable() {
		return "", fmt.Errorf("provider for %s is not available on this system", ref.Type)
	}

	value, err := provider.Resolve(ctx, ref)
	if err == nil && ref.Type == SecretTypeKeyring && (r.scope == ScopeUpstream || r.backgroundKeyring) && strings.TrimSpace(value) == "" {
		return "", ErrKeyringReadMissing
	}
	return value, err
}

// Store stores a secret using the appropriate provider
func (r *Resolver) Store(ctx context.Context, ref Ref, value string) error {
	provider, exists := r.providers[ref.Type]
	if !exists {
		return fmt.Errorf("no provider for secret type: %s", ref.Type)
	}

	if !provider.IsAvailable() {
		return fmt.Errorf("provider for %s is not available on this system", ref.Type)
	}

	return provider.Store(ctx, ref, value)
}

// Delete deletes a secret using the appropriate provider
func (r *Resolver) Delete(ctx context.Context, ref Ref) error {
	provider, exists := r.providers[ref.Type]
	if !exists {
		return fmt.Errorf("no provider for secret type: %s", ref.Type)
	}

	if !provider.IsAvailable() {
		return fmt.Errorf("provider for %s is not available on this system", ref.Type)
	}

	return provider.Delete(ctx, ref)
}

// KeyringNameTaken reports whether the keyring already has an entry with this
// name. It asks for the entry itself: the name list behind ListAll can miss one,
// and is empty when the keyring did not answer.
func (r *Resolver) KeyringNameTaken(ctx context.Context, name string) (bool, error) {
	_, err := r.Resolve(ctx, Ref{Type: SecretTypeKeyring, Name: name})
	switch {
	case err == nil, errors.Is(err, ErrKeyringReadMissing): // the latter: there, but blank
		return true, nil
	case errors.Is(err, keyring.ErrNotFound):
		return false, nil
	default:
		return false, err
	}
}

// ListAll lists all secret references from all providers
func (r *Resolver) ListAll(ctx context.Context) ([]Ref, error) {
	var allRefs []Ref

	for _, provider := range r.providers {
		if !provider.IsAvailable() {
			continue
		}

		refs, err := provider.List(ctx)
		if err != nil {
			// Log error but continue with other providers
			continue
		}

		allRefs = append(allRefs, refs...)
	}

	return allRefs, nil
}

// KeyringAvailability reports whether the registered "keyring" provider is
// usable and, when it isn't, a short user-facing reason (FR-065). This is the
// interactive/write preflight used by the CLI: it keeps the legacy probe so
// an explicit `secrets set` can activate the service or raise an unlock prompt
// as the user expects. The REST status endpoint uses
// KeyringAvailabilityContext instead, which never prompts.
func (r *Resolver) KeyringAvailability() (bool, string) {
	provider, exists := r.providers["keyring"]
	if !exists {
		return false, "no keyring provider registered"
	}
	if withReason, ok := provider.(interface{ IsAvailableWithReason() (bool, string) }); ok {
		return withReason.IsAvailableWithReason()
	}
	if provider.IsAvailable() {
		return true, ""
	}
	return false, "keyring unavailable"
}

// KeyringAvailabilityContext is the deadline-aware READ variant for the REST
// status path. The real keyring provider uses a non-interactive probe on
// Linux so merely opening /secrets/config cannot raise an unlock prompt. It
// does not apply write-only gates such as the macOS keychain opt-in.
func (r *Resolver) KeyringAvailabilityContext(ctx context.Context) (bool, string) {
	provider, exists := r.providers["keyring"]
	if !exists {
		return false, "no keyring provider registered"
	}
	if reasoned, ok := provider.(interface {
		IsAvailableWithReasonContext(context.Context) (bool, string)
	}); ok {
		return reasoned.IsAvailableWithReasonContext(ctx)
	}
	if provider.IsAvailable() {
		return true, ""
	}
	return false, "keyring unavailable"
}

// KeyringWriteGate reports deterministic write refusals without running the
// prompt-capable availability probe. The REST Add controls use this so a
// desktop Secret Service that merely has not been activated yet remains an
// explicit write option.
func (r *Resolver) KeyringWriteGate() (bool, string) {
	provider, exists := r.providers["keyring"]
	if !exists {
		return false, "no keyring provider registered"
	}
	if gate, ok := provider.(interface{ WriteGate() (bool, string) }); ok {
		return gate.WriteGate()
	}
	// Test doubles and alternate providers can decide via Store itself; do not
	// block the UI on an unknown deterministic gate.
	return true, ""
}

// KeyringWriteGateContext is the REST variant. Real providers can inspect the
// non-interactive platform availability (for example, whether a Linux Secret
// Service is absent versus merely idle) without activating it or prompting.
func (r *Resolver) KeyringWriteGateContext(ctx context.Context) (bool, string) {
	provider, exists := r.providers["keyring"]
	if !exists {
		return false, "no keyring provider registered"
	}
	if gate, ok := provider.(interface {
		WriteGateContext(context.Context) (bool, string)
	}); ok {
		return gate.WriteGateContext(ctx)
	}
	return r.KeyringWriteGate()
}

// nonInteractiveKeyringReader is implemented by the real KeyringProvider and
// routes status/background reads through the prompt-free Secret Service
// path. handled=false means the platform has no such reader and callers must
// use the ordinary provider read.
type nonInteractiveKeyringReader interface {
	readUpstreamSecret(context.Context, Ref) (string, error, bool)
}

// keyringRefState reports a keyring reference's state without triggering an
// interactive unlock prompt. A nil result means "cannot tell" (locked,
// unavailable or ambiguous); a non-nil false means the entry is definitely
// absent and true means it resolves.
func keyringRefState(ctx context.Context, provider Provider, ref Ref) *bool {
	if reader, ok := provider.(nonInteractiveKeyringReader); ok {
		if _, err, handled := reader.readUpstreamSecret(ctx, ref); handled {
			switch {
			case err == nil:
				return boolPtr(true)
			case errors.Is(err, ErrKeyringReadMissing):
				return boolPtr(false)
			default:
				// Locked, unavailable or ambiguous: do not claim the entry is
				// missing or offer to overwrite it.
				return nil
			}
		}
	}
	if !provider.IsAvailable() {
		return nil
	}
	_, err := provider.Resolve(ctx, ref)
	switch {
	case err == nil:
		return boolPtr(true)
	case errors.Is(err, keyring.ErrNotFound), errors.Is(err, ErrKeyringReadMissing):
		return boolPtr(false)
	default:
		// A locked/racing/backend error is not proof that the entry is absent.
		return nil
	}
}

func boolPtr(v bool) *bool {
	return &v
}

// KeyringWriteOptInRequired reports whether the registered "keyring" provider
// would refuse a Store only because the macOS write opt-in is absent (GH
// #1924), so a caller can tell the user how to opt in instead of reporting an
// unavailable keyring. False for a provider with no such gate.
func (r *Resolver) KeyringWriteOptInRequired() bool {
	provider, exists := r.providers["keyring"]
	if !exists {
		return false
	}
	gated, ok := provider.(interface{ WriteOptInRequired() bool })
	return ok && gated.WriteOptInRequired()
}

// GetAvailableProviders returns a list of available providers
func (r *Resolver) GetAvailableProviders() []string {
	var available []string
	for secretType, provider := range r.providers {
		if provider.IsAvailable() {
			available = append(available, secretType)
		}
	}
	return available
}

// ExpandStructSecrets recursively expands secret references in a struct
func (r *Resolver) ExpandStructSecrets(ctx context.Context, v interface{}) error {
	return r.expandValue(ctx, reflect.ValueOf(v))
}

// expandValue recursively processes a reflect.Value
func (r *Resolver) expandValue(ctx context.Context, v reflect.Value) error {
	if !v.IsValid() {
		return nil
	}

	// Handle pointers
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return nil
		}
		return r.expandValue(ctx, v.Elem())
	}

	switch v.Kind() {
	case reflect.String:
		if v.CanSet() {
			original := v.String()
			if IsSecretRef(original) {
				expanded, err := r.ExpandSecretRefs(ctx, original)
				if err != nil {
					return err
				}
				v.SetString(expanded)
			}
		}

	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if field.CanInterface() {
				if err := r.expandValue(ctx, field); err != nil {
					return err
				}
			}
		}

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := r.expandValue(ctx, v.Index(i)); err != nil {
				return err
			}
		}

	case reflect.Map:
		for _, key := range v.MapKeys() {
			mapValue := v.MapIndex(key)
			if mapValue.Kind() == reflect.String && IsSecretRef(mapValue.String()) {
				expanded, err := r.ExpandSecretRefs(ctx, mapValue.String())
				if err != nil {
					return err
				}
				newValue := reflect.ValueOf(expanded)
				v.SetMapIndex(key, newValue)
			} else if mapValue.Kind() == reflect.Interface {
				// Handle interface{} values
				actualValue := mapValue.Elem()
				if actualValue.Kind() == reflect.String && IsSecretRef(actualValue.String()) {
					expanded, err := r.ExpandSecretRefs(ctx, actualValue.String())
					if err != nil {
						return err
					}
					v.SetMapIndex(key, reflect.ValueOf(expanded))
				}
			}
		}
	}

	return nil
}

// SecretExpansionError records a failure to resolve a single secret reference during struct expansion.
type SecretExpansionError struct {
	FieldPath string // e.g. "WorkingDir", "Isolation.WorkingDir", "Args[0]", "Env[MY_VAR]"
	Reference string // the original unresolved reference pattern, e.g. "${env:HOME}"
	Err       error
}

// ExpandStructSecretsCollectErrors expands secret references in all string fields of v.
// Unlike ExpandStructSecrets, it does not fail fast: it collects all expansion errors and
// continues processing remaining fields. On error, the field retains its original value.
// v must be a non-nil pointer to a struct.
func (r *Resolver) ExpandStructSecretsCollectErrors(ctx context.Context, v interface{}) []SecretExpansionError {
	var errs []SecretExpansionError
	r.expandValueCollectErrors(ctx, reflect.ValueOf(v), "", &errs)
	return errs
}

// expandValueCollectErrors mirrors expandValue but tracks field paths and collects errors
// instead of returning on the first failure. On resolution error the field is left unchanged.
func (r *Resolver) expandValueCollectErrors(ctx context.Context, v reflect.Value, path string, errs *[]SecretExpansionError) {
	if !v.IsValid() {
		return
	}

	// Handle pointers
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		r.expandValueCollectErrors(ctx, v.Elem(), path, errs)
		return
	}

	switch v.Kind() {
	case reflect.String:
		if v.CanSet() {
			original := v.String()
			if IsSecretRef(original) {
				expanded, err := r.ExpandSecretRefs(ctx, original)
				if err != nil {
					*errs = append(*errs, SecretExpansionError{
						FieldPath: path,
						Reference: original,
						Err:       err,
					})
					// retain original value on failure — do not call SetString
				} else {
					v.SetString(expanded)
				}
			}
		}

	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if !field.CanInterface() {
				continue
			}
			fieldType := t.Field(i)
			if !fieldType.IsExported() {
				continue
			}
			fieldName := fieldType.Name
			newPath := fieldName
			if path != "" {
				newPath = path + "." + fieldName
			}
			r.expandValueCollectErrors(ctx, field, newPath, errs)
		}

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			newPath := fmt.Sprintf("%s[%d]", path, i)
			r.expandValueCollectErrors(ctx, v.Index(i), newPath, errs)
		}

	case reflect.Map:
		for _, key := range v.MapKeys() {
			keyStr := fmt.Sprintf("%v", key.Interface())
			newPath := fmt.Sprintf("%s[%s]", path, keyStr)
			mapValue := v.MapIndex(key)
			if mapValue.Kind() == reflect.String && IsSecretRef(mapValue.String()) {
				original := mapValue.String()
				expanded, err := r.ExpandSecretRefs(ctx, original)
				if err != nil {
					*errs = append(*errs, SecretExpansionError{
						FieldPath: newPath,
						Reference: original,
						Err:       err,
					})
				} else {
					v.SetMapIndex(key, reflect.ValueOf(expanded))
				}
			} else if mapValue.Kind() == reflect.Interface {
				actualValue := mapValue.Elem()
				if actualValue.Kind() == reflect.String && IsSecretRef(actualValue.String()) {
					original := actualValue.String()
					expanded, err := r.ExpandSecretRefs(ctx, original)
					if err != nil {
						*errs = append(*errs, SecretExpansionError{
							FieldPath: newPath,
							Reference: original,
							Err:       err,
						})
					} else {
						v.SetMapIndex(key, reflect.ValueOf(expanded))
					}
				}
			}
		}
	}
}

// ExtractConfigSecrets extracts all secret and environment references from a config structure
func (r *Resolver) ExtractConfigSecrets(ctx context.Context, v interface{}) (*ConfigSecretsResponse, error) {
	allRefs := []Ref{}
	r.extractSecretRefs(reflect.ValueOf(v), "", &allRefs)

	// Probe read availability once for the whole snapshot. When the read
	// probe cannot safely resolve entries, report them as unknown rather than
	// missing. This is independent of the write gate; macOS read access works
	// even when writes require an explicit opt-in.
	readAvailable, readReason := r.KeyringAvailabilityContext(ctx)

	// Separate secrets by type
	var keyringStatus []KeyringSecretStatus
	var envRefs []Ref
	var envStatus []EnvVarStatus

	for _, ref := range allRefs {
		switch ref.Type {
		case "keyring":
			// The status path must never trigger an unlock prompt, so prefer
			// the non-interactive reader; see keyringRefState. A nil state
			// means locked/unknown rather than definitely missing.
			var state *bool
			if readAvailable {
				if provider, exists := r.providers["keyring"]; exists {
					state = keyringRefState(ctx, provider, ref)
				}
			}

			status := KeyringSecretStatus{Ref: ref}
			switch {
			case state == nil:
				// Keep is_set=false for old clients and use the optional state
				// field to distinguish unknown from a definite missing entry.
				status.IsSet = false
				status.State = KeyringSecretStateUnknown
			case *state:
				status.IsSet = true
				status.State = KeyringSecretStateSet
			default:
				status.IsSet = false
				status.State = KeyringSecretStateMissing
			}
			keyringStatus = append(keyringStatus, status)
		case "env":
			envRefs = append(envRefs, ref)

			// Check if environment variable exists
			provider, exists := r.providers["env"]
			isSet := false
			if exists && provider.IsAvailable() {
				_, err := provider.Resolve(ctx, ref)
				isSet = err == nil
			}

			envStatus = append(envStatus, EnvVarStatus{
				Ref:   ref,
				IsSet: isSet,
			})
		}
	}

	return &ConfigSecretsResponse{
		Secrets:              keyringStatus,
		EnvironmentVars:      envStatus,
		TotalSecrets:         len(keyringStatus),
		TotalEnvVars:         len(envRefs),
		KeyringReadAvailable: readAvailable,
		KeyringReadReason:    readReason,
	}, nil
}

// extractSecretRefs recursively extracts secret references from a struct
func (r *Resolver) extractSecretRefs(v reflect.Value, path string, refs *[]Ref) {
	if !v.IsValid() {
		return
	}

	// Handle pointers
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		r.extractSecretRefs(v.Elem(), path, refs)
		return
	}

	switch v.Kind() {
	case reflect.String:
		value := v.String()
		if value != "" && IsSecretRef(value) {
			if secretRef, err := ParseSecretRef(value); err == nil {
				*refs = append(*refs, *secretRef)
			}
		}

	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if !field.CanInterface() {
				continue
			}

			fieldType := t.Field(i)
			fieldName := fieldType.Name

			// Skip unexported fields
			if !fieldType.IsExported() {
				continue
			}

			newPath := fieldName
			if path != "" {
				newPath = path + "." + fieldName
			}

			r.extractSecretRefs(field, newPath, refs)
		}

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			newPath := fmt.Sprintf("%s[%d]", path, i)
			r.extractSecretRefs(v.Index(i), newPath, refs)
		}

	case reflect.Map:
		for _, key := range v.MapKeys() {
			keyStr := fmt.Sprintf("%v", key.Interface())
			newPath := fmt.Sprintf("%s[%s]", path, keyStr)
			r.extractSecretRefs(v.MapIndex(key), newPath, refs)
		}
	}
}

// AnalyzeForMigration analyzes a struct for potential secrets that could be migrated
func (r *Resolver) AnalyzeForMigration(v interface{}) *MigrationAnalysis {
	candidates := []MigrationCandidate{}
	r.analyzeValue(reflect.ValueOf(v), "", &candidates)

	return &MigrationAnalysis{
		Candidates: candidates,
		TotalFound: len(candidates),
	}
}

// analyzeValue recursively analyzes a reflect.Value for potential secrets
func (r *Resolver) analyzeValue(v reflect.Value, path string, candidates *[]MigrationCandidate) {
	if !v.IsValid() {
		return
	}

	// Handle pointers
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return
		}
		r.analyzeValue(v.Elem(), path, candidates)
		return
	}

	switch v.Kind() {
	case reflect.String:
		value := v.String()
		if value != "" && !IsSecretRef(value) {
			isSecret, confidence := DetectPotentialSecret(value, path)
			if isSecret {
				// Suggest keyring for most secrets
				suggestedRef := fmt.Sprintf("${keyring:%s}", r.generateSecretName(path))

				*candidates = append(*candidates, MigrationCandidate{
					Field:      path,
					Value:      MaskSecretValue(value),
					Suggested:  suggestedRef,
					Confidence: confidence,
				})
			}
		}

	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			fieldType := t.Field(i)

			if field.CanInterface() {
				fieldPath := path
				if fieldPath != "" {
					fieldPath += "."
				}
				fieldPath += fieldType.Name

				r.analyzeValue(field, fieldPath, candidates)
			}
		}

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			indexPath := fmt.Sprintf("%s[%d]", path, i)
			r.analyzeValue(v.Index(i), indexPath, candidates)
		}

	case reflect.Map:
		for _, key := range v.MapKeys() {
			keyStr := fmt.Sprintf("%v", key.Interface())
			mapPath := path
			if mapPath != "" {
				mapPath += "."
			}
			mapPath += keyStr

			r.analyzeValue(v.MapIndex(key), mapPath, candidates)
		}
	}
}

// generateSecretName generates a keyring secret name from a field path
func (r *Resolver) generateSecretName(fieldPath string) string {
	// Convert field path to a reasonable secret name
	name := strings.ToLower(fieldPath)
	name = strings.ReplaceAll(name, ".", "_")
	name = strings.ReplaceAll(name, "[", "_")
	name = strings.ReplaceAll(name, "]", "")

	// Remove common prefixes to make names shorter
	prefixes := []string{"serverconfig_", "config_", "oauth_"}
	for _, prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			name = strings.TrimPrefix(name, prefix)
			break
		}
	}

	return name
}
