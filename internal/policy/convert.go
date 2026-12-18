package policy

import (
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Subject kinds of a credential binding.
const (
	SubjectKindToken  = "token"
	SubjectKindClient = "client"
)

// CredentialBinding is a Spec 108 binding as the credential stores hold it:
// an agent token's pin, or a client's pin and mode (from its API-key record
// or its browser-login binding entry).
type CredentialBinding struct {
	Kind    string `json:"kind" yaml:"kind"` // token | client
	Name    string `json:"name" yaml:"name"` // token name or client id
	Profile string `json:"profile,omitempty" yaml:"profile,omitempty"`
	Mode    string `json:"mode,omitempty" yaml:"mode,omitempty"`
}

// OAuthBindingRecord is one entry of the browser-login binding store
// (storage.OAuthClientBinding, read by runtime.LoadOAuthBindings), reduced to
// what a binding is. The JSON keys match the stored record.
type OAuthBindingRecord struct {
	ClientID    string `json:"client_id" yaml:"client_id"`
	ProfilePin  string `json:"profile_pin" yaml:"profile_pin"`
	ProfileMode string `json:"profile_mode" yaml:"profile_mode"`
}

// Projection is a document seen as the Spec 108 configuration: what the
// existing profile code consumes, and what the migration started from.
type Projection struct {
	Profiles         []config.ProfileConfig
	AnonymousProfile string
	Bindings         []CredentialBinding
}

// BindingsFromRecords collects the bindings held by credential records:
// agent token pins, client credential pins and modes, and browser-login
// bindings. Revoked records carry no binding. Owned (server-edition) tokens
// are not migrated: a document binding names a token by name alone, and
// Spec 108 pins are an ownerless (personal) feature; each is reported. A
// client with both an API-key record and a browser-login entry gets one
// binding: the API-key record's, and a warning when the two disagree. The
// result is sorted by kind and name.
func BindingsFromRecords(tokens []auth.AgentToken, oauth []OAuthBindingRecord) ([]CredentialBinding, []Issue) {
	var warns []Issue
	byKey := map[string]CredentialBinding{}
	for i := range tokens {
		t := &tokens[i]
		if t.Revoked {
			continue
		}
		if t.Kind == auth.KindClient {
			if t.ClientID == "" || (t.ProfilePin == "" && t.ProfileMode == "") {
				continue
			}
			byKey[SubjectKindClient+":"+t.ClientID] = CredentialBinding{Kind: SubjectKindClient, Name: t.ClientID, Profile: t.ProfilePin, Mode: t.ProfileMode}
			continue
		}
		if t.ProfilePin == "" {
			continue
		}
		if t.UserID != "" {
			warns = append(warns, Issue{Path: "/bindings", Code: CodeOwnedTokenSkipped, Message: fmt.Sprintf("token %q belongs to a user; its pin to profile %q is not migrated", t.Name, t.ProfilePin)})
			continue
		}
		byKey[SubjectKindToken+":"+t.Name] = CredentialBinding{Kind: SubjectKindToken, Name: t.Name, Profile: t.ProfilePin}
	}
	for _, o := range oauth {
		if o.ClientID == "" || (o.ProfilePin == "" && o.ProfileMode == "") {
			continue
		}
		b := CredentialBinding{Kind: SubjectKindClient, Name: o.ClientID, Profile: o.ProfilePin, Mode: o.ProfileMode}
		key := SubjectKindClient + ":" + o.ClientID
		if have, ok := byKey[key]; ok {
			if have != b {
				warns = append(warns, Issue{Path: "/bindings", Code: CodeBindingConflict, Message: fmt.Sprintf("client %q: its API-key record binds profile %q (%s) and its browser login binds %q (%s); the API-key record's binding is kept", o.ClientID, have.Profile, have.Mode, b.Profile, b.Mode)})
			}
			continue
		}
		byKey[key] = b
	}
	out := make([]CredentialBinding, 0, len(byKey))
	for _, b := range byKey {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, warns
}

// FromConfig converts a Spec 108 configuration into a document (the
// migration). It is lossless for every profile the configuration can hold:
// Project(FromConfig(x)) == x. Each tools.allow / tools.deny entry becomes
// one unconditional rule with the id allow-<n> / deny-<n>, n counting from 1
// in file order, so ids are stable across runs. An absent `tools` block maps
// to absent `rules`, a present one (even `{}`) to a `rules` list. The
// returned issues are migration warnings.
func FromConfig(profiles []config.ProfileConfig, anonymous string, creds []CredentialBinding) (*Document, []Issue) {
	var warns []Issue
	doc := &Document{Version: Version, Profiles: make(map[string]Profile, len(profiles))}
	for i := range profiles {
		pc := &profiles[i]
		if _, dup := doc.Profiles[pc.Name]; dup {
			warns = append(warns, Issue{Path: ptr("/profiles", pc.Name), Code: CodeDuplicateProfile, Message: fmt.Sprintf("profile %q is defined more than once; the last definition is kept", pc.Name)})
		}
		doc.Profiles[pc.Name] = profileFromConfig(pc)
	}
	for _, c := range creds {
		b := Binding{Profile: c.Profile, Mode: c.Mode}
		switch c.Kind {
		case SubjectKindToken:
			b.Subject.Token = c.Name
		case SubjectKindClient:
			b.Subject.Client = c.Name
		default:
			continue
		}
		doc.Bindings = append(doc.Bindings, b)
	}
	if anonymous != "" {
		doc.Bindings = append(doc.Bindings, Binding{Subject: Subject{Anonymous: true}, Profile: anonymous})
	}
	// A Spec 108 profile on ["*"] is the all-servers scope on this build
	// (issue #2315): the document lists the feature it uses. The first-start
	// migration of a config written before #2315 calls
	// LegacyProfilesBeforeAllServers first, so it never widens.
	doc.Requires = WithAllServersFeature(doc.Requires, doc)
	return doc, warns
}

// WithAllServersFeature returns requires with FeatureAllServers added when a
// profile of doc uses the all-servers scope and requires does not list it.
func WithAllServersFeature(requires []string, doc *Document) []string {
	if doc == nil || slices.Contains(requires, FeatureAllServers) {
		return requires
	}
	for _, p := range doc.Profiles {
		if slices.Contains(p.Servers, AllServers) {
			return append(append([]string(nil), requires...), FeatureAllServers)
		}
	}
	return requires
}

// LegacyProfilesBeforeAllServers rewrites the profiles of a configuration
// written before issue #2315 for the first-start migration: there a "*"
// servers entry was an exact name and matched no server, so it is dropped
// (["*"] becomes [], deny-all as before) with a warning, and the migration
// never widens a profile. The input is not modified.
func LegacyProfilesBeforeAllServers(profiles []config.ProfileConfig) ([]config.ProfileConfig, []Issue) {
	var warns []Issue
	out := make([]config.ProfileConfig, len(profiles))
	for i := range profiles {
		out[i] = profiles[i]
		if !slices.Contains(profiles[i].Servers, AllServers) {
			continue
		}
		kept := make([]string, 0, len(profiles[i].Servers))
		for _, s := range profiles[i].Servers {
			if s != AllServers {
				kept = append(kept, s)
			}
		}
		out[i].Servers = kept
		warns = append(warns, Issue{
			Path: ptr("/profiles", profiles[i].Name, "servers"), Code: CodeAllServersNotMigrated,
			Message: fmt.Sprintf("profile %q listed %q, which matched no server before the all-servers scope existed; it is migrated without it. For every server set servers to [%q] and add %q to `requires`", profiles[i].Name, AllServers, AllServers, FeatureAllServers),
		})
	}
	return out, warns
}

// LegacyDocumentBeforeAllServers gives a revision stored before issue #2315
// its meaning of then: when the document does not list FeatureAllServers, a
// "*" servers entry was an exact name that matched no server, so it is
// dropped. A document that lists the feature, or holds no "*", is returned
// as is. The input is not modified; nil on a clone failure.
func LegacyDocumentBeforeAllServers(doc *Document) *Document {
	if doc == nil || slices.Contains(doc.Requires, FeatureAllServers) {
		return doc
	}
	legacy := false
	for _, p := range doc.Profiles {
		if slices.Contains(p.Servers, AllServers) {
			legacy = true
			break
		}
	}
	if !legacy {
		return doc
	}
	out, err := Clone(doc)
	if err != nil {
		return nil
	}
	for name, p := range out.Profiles {
		if !slices.Contains(p.Servers, AllServers) {
			continue
		}
		kept := make([]string, 0, len(p.Servers))
		for _, s := range p.Servers {
			if s != AllServers {
				kept = append(kept, s)
			}
		}
		p.Servers = kept
		out.Profiles[name] = p
	}
	return out
}

func profileFromConfig(pc *config.ProfileConfig) Profile {
	p := Profile{
		Title:             pc.Title,
		Description:       pc.Description,
		Servers:           append([]string{}, pc.Servers...),
		MaxTier:           pc.MaxTier,
		Unannotated:       pc.Unannotated,
		ToolResponseLimit: copyPtr(pc.ToolResponseLimit),
		AllowRemote:       copyPtr(pc.AllowRemote),
	}
	if pc.SwitchableTo != nil {
		st := append([]string{}, *pc.SwitchableTo...)
		p.SwitchableTo = &st
	}
	if pc.CodeExecution != nil || pc.ManagementTools != nil {
		p.Capabilities = &Capabilities{CodeExecution: copyPtr(pc.CodeExecution), ManagementTools: copyPtr(pc.ManagementTools)}
	}
	if pc.Tools != nil {
		rules := []Rule{}
		for n, pat := range pc.Tools.Allow {
			rules = append(rules, Rule{ID: "allow-" + strconv.Itoa(n+1), Effect: EffectAllow, Tools: []string{pat}})
		}
		for n, pat := range pc.Tools.Deny {
			rules = append(rules, Rule{ID: "deny-" + strconv.Itoa(n+1), Effect: EffectDeny, Tools: []string{pat}})
		}
		p.Rules = &rules
		if len(pc.Tools.Classify) > 0 {
			p.Classify = make(map[string]string, len(pc.Tools.Classify))
			for k, v := range pc.Tools.Classify {
				p.Classify[k] = v
			}
		}
	}
	return p
}

func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ProjectProfile is one document profile as a Spec 108 profile: the
// unconditional allow and deny rules become tools.allow / tools.deny (in rule
// order), classify becomes tools.classify, and a `tools` block is present
// exactly when the profile has a `rules` list or a classification. Rules the
// Spec 108 format cannot express (conditional ones, require, ask, limit) are
// not part of the projection; slice 1 documents cannot hold them.
func ProjectProfile(name string, p Profile) config.ProfileConfig {
	pc := config.ProfileConfig{
		Name:              name,
		Servers:           append([]string{}, p.Servers...),
		Title:             p.Title,
		Description:       p.Description,
		MaxTier:           p.MaxTier,
		Unannotated:       p.Unannotated,
		ToolResponseLimit: copyPtr(p.ToolResponseLimit),
		AllowRemote:       copyPtr(p.AllowRemote),
	}
	if p.SwitchableTo != nil {
		st := append([]string{}, *p.SwitchableTo...)
		pc.SwitchableTo = &st
	}
	if c := p.Capabilities; c != nil {
		pc.CodeExecution = copyPtr(c.CodeExecution)
		pc.ManagementTools = copyPtr(c.ManagementTools)
	}
	if p.Rules != nil || len(p.Classify) > 0 {
		tools := &config.ProfileToolRules{}
		for _, r := range p.RuleList() {
			if r.Conditional() || len(r.Tools) == 0 {
				continue
			}
			switch r.Effect {
			case EffectAllow:
				tools.Allow = append(tools.Allow, r.Tools...)
			case EffectDeny:
				tools.Deny = append(tools.Deny, r.Tools...)
			}
		}
		if len(p.Classify) > 0 {
			tools.Classify = make(map[string]string, len(p.Classify))
			for k, v := range p.Classify {
				tools.Classify[k] = v
			}
		}
		pc.Tools = tools
	}
	return pc
}

// Project returns the document as a Spec 108 configuration: profiles sorted
// by name, the anonymous profile and the credential bindings (user and group
// subjects have no Spec 108 form and are left out).
func Project(doc *Document) Projection {
	var out Projection
	names := make([]string, 0, len(doc.Profiles))
	for name := range doc.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		out.Profiles = append(out.Profiles, ProjectProfile(name, doc.Profiles[name]))
	}
	for _, b := range doc.Bindings {
		switch {
		case b.Subject.Anonymous:
			out.AnonymousProfile = b.Profile
		case b.Subject.Token != "":
			out.Bindings = append(out.Bindings, CredentialBinding{Kind: SubjectKindToken, Name: b.Subject.Token, Profile: b.Profile, Mode: b.Mode})
		case b.Subject.Client != "":
			out.Bindings = append(out.Bindings, CredentialBinding{Kind: SubjectKindClient, Name: b.Subject.Client, Profile: b.Profile, Mode: b.Mode})
		}
	}
	return out
}
