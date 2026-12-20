package policy

// Version is the only document version this build implements (FR-001).
const Version = "mcpproxy.policy/v1"

// Features a document may list in `requires` (data-model §1).
const (
	FeatureArgs  = "args"
	FeatureCEL   = "cel"
	FeatureAsk   = "ask"
	FeatureLimit = "limit"
	FeatureUsers = "users"
	// FeatureAllServers: a profile's `servers` is ["*"], every server
	// present and future (issue #2315).
	FeatureAllServers = "all_servers"
)

// AllServers is the one `servers` entry meaning every server
// (config.ProfileAllServers). It must be the only entry.
const AllServers = "*"

// knownFeatures is every feature name of the v1 format, implemented or not.
var knownFeatures = map[string]struct{}{
	FeatureArgs: {}, FeatureCEL: {}, FeatureAsk: {}, FeatureLimit: {}, FeatureUsers: {}, FeatureAllServers: {},
}

// implementedFeatures is the set this build enforces on EVERY dispatching
// door (FR-004); Validate rejects any other `requires` entry. Slice 4b
// made every dispatching door decide with DecideCall (the server's
// decideCallPolicy, pinned by its door-inventory test), so argument
// matchers and CEL conditions are enforced everywhere. Slice 6b gave every
// door the core's one budget store and released the unit of every admitted
// call that is not dispatched, so `limit` is enforced too.
// Slice 7b gave every door step 7 (askBeforeDispatch: an elicitation on a
// supported client's session, approval_unavailable everywhere else), so
// `ask` is enforced too. The all-servers scope (issue #2315) is read by every
// reader of a profile's servers through config.ProfileConfig.AllServers /
// EffectiveServers and profile.CompiledPolicy.HasServer.
var implementedFeatures = map[string]struct{}{FeatureArgs: {}, FeatureCEL: {}, FeatureLimit: {}, FeatureAsk: {}, FeatureAllServers: {}}

// decidableFeatures is the set DecideCall can decide: argument matchers and
// CEL conditions (slice 4a) and limit rules (slice 6a, with a Budgets
// store). Compile accepts them, so the decision library can be built and
// tested; Validate, the gate for every document that can be put in force,
// accepts only those in implementedFeatures. `users` is in neither.
var decidableFeatures = map[string]struct{}{FeatureArgs: {}, FeatureCEL: {}, FeatureLimit: {}, FeatureAsk: {}, FeatureAllServers: {}}

// DecidableFeatures returns the features DecideCall implements, sorted.
func DecidableFeatures() []string { return sortedKeys(decidableFeatures) }

// Rule effects (FR-002).
const (
	EffectAllow   = "allow"
	EffectDeny    = "deny"
	EffectRequire = "require"
	EffectAsk     = "ask"
	EffectLimit   = "limit"
)

// Binding modes (Spec 108).
const (
	ModeLocked     = "locked"
	ModeSwitchable = "switchable"
)

// Capabilities.Policy values (R5).
const PolicyCapabilityPropose = "propose"

// Document is the whole policy (data-model §1). Every field carries a json
// and a yaml tag with the same key (schema_test.go enforces it).
type Document struct {
	Version  string             `json:"version" yaml:"version"`
	Requires []string           `json:"requires,omitempty" yaml:"requires,omitempty"`
	Profiles map[string]Profile `json:"profiles" yaml:"profiles"`
	Bindings []Binding          `json:"bindings,omitempty" yaml:"bindings,omitempty"`
}

// Profile is one named profile. It carries every Spec 108 FR-001 field with
// unchanged meaning and defaults, the delivery settings and the rules. It must
// never gain a user, team or owner field (FR-065; document_test.go).
type Profile struct {
	Title       string            `json:"title,omitempty" yaml:"title,omitempty"`
	Description string            `json:"description,omitempty" yaml:"description,omitempty"`
	Servers     []string          `json:"servers" yaml:"servers"`
	MaxTier     string            `json:"max_tier,omitempty" yaml:"max_tier,omitempty"`
	Unannotated string            `json:"unannotated,omitempty" yaml:"unannotated,omitempty"`
	Classify    map[string]string `json:"classify,omitempty" yaml:"classify,omitempty"`
	// Capabilities: nil when none of its fields is set.
	Capabilities *Capabilities `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	// SwitchableTo: nil = legacy (unset), non-nil empty = none. Both encoders
	// keep a non-nil pointer to an empty list as `[]`.
	SwitchableTo      *[]string `json:"switchable_to,omitempty" yaml:"switchable_to,omitempty"`
	ToolResponseLimit *int      `json:"tool_response_limit,omitempty" yaml:"tool_response_limit,omitempty"`
	AllowRemote       *bool     `json:"allow_remote,omitempty" yaml:"allow_remote,omitempty"`
	// Rules: nil = absent (the legacy profile with no `tools` block), non-nil
	// empty = `rules: []` (the Spec 108 `tools: {}`), which makes a profile
	// non-legacy. A pointer so that difference survives both encoders.
	Rules *[]Rule `json:"rules,omitempty" yaml:"rules,omitempty"`
}

// CoversAllServers reports whether the profile's servers is the all-servers
// scope, exactly [AllServers] (issue #2315).
func (p Profile) CoversAllServers() bool {
	return len(p.Servers) == 1 && p.Servers[0] == AllServers
}

// RuleList returns the profile's rules (nil when absent).
func (p Profile) RuleList() []Rule {
	if p.Rules == nil {
		return nil
	}
	return *p.Rules
}

// Capabilities are the profile's capability switches.
type Capabilities struct {
	CodeExecution   *bool  `json:"code_execution,omitempty" yaml:"code_execution,omitempty"`
	ManagementTools *bool  `json:"management_tools,omitempty" yaml:"management_tools,omitempty"`
	Policy          string `json:"policy,omitempty" yaml:"policy,omitempty"` // "" | "propose"
}

// Rule is one rule of a profile (FR-002).
type Rule struct {
	ID          string             `json:"id" yaml:"id"`
	Effect      string             `json:"effect" yaml:"effect"`
	Description string             `json:"description,omitempty" yaml:"description,omitempty"`
	Tools       []string           `json:"tools,omitempty" yaml:"tools,omitempty"`
	Match       *Match             `json:"match,omitempty" yaml:"match,omitempty"`
	Args        map[string]Matcher `json:"args,omitempty" yaml:"args,omitempty"`
	When        string             `json:"when,omitempty" yaml:"when,omitempty"`
	Limit       *Limit             `json:"limit,omitempty" yaml:"limit,omitempty"`
}

// Conditional reports whether the rule has argument matchers or a CEL
// condition.
func (r Rule) Conditional() bool { return len(r.Args) > 0 || r.When != "" }

// Match selects tools by their profile tier.
type Match struct {
	Tier string `json:"tier" yaml:"tier"`
}

// Limit is the budget of a limit rule: exactly one window, each <= 10,000.
type Limit struct {
	PerMinute int `json:"per_minute,omitempty" yaml:"per_minute,omitempty"`
	PerHour   int `json:"per_hour,omitempty" yaml:"per_hour,omitempty"`
}

// Binding binds a subject to a profile.
type Binding struct {
	Subject Subject `json:"subject" yaml:"subject"`
	Profile string  `json:"profile,omitempty" yaml:"profile,omitempty"`
	Mode    string  `json:"mode,omitempty" yaml:"mode,omitempty"`
}

// Subject names exactly one caller kind.
type Subject struct {
	Token     string `json:"token,omitempty" yaml:"token,omitempty"`
	Client    string `json:"client,omitempty" yaml:"client,omitempty"`
	User      string `json:"user,omitempty" yaml:"user,omitempty"`
	Group     string `json:"group,omitempty" yaml:"group,omitempty"`
	Anonymous bool   `json:"anonymous,omitempty" yaml:"anonymous,omitempty"`
}

// SubjectKey is the lookup key of a subject: "token:<name>",
// "client:<id>", "user:<name>", "group:<name>" or "anonymous". It is ""
// for a subject that does not name exactly one kind.
type SubjectKey string

// Key returns the subject's lookup key.
func (s Subject) Key() SubjectKey {
	var keys []SubjectKey
	if s.Token != "" {
		keys = append(keys, SubjectKey("token:"+s.Token))
	}
	if s.Client != "" {
		keys = append(keys, SubjectKey("client:"+s.Client))
	}
	if s.User != "" {
		keys = append(keys, SubjectKey("user:"+s.User))
	}
	if s.Group != "" {
		keys = append(keys, SubjectKey("group:"+s.Group))
	}
	if s.Anonymous {
		keys = append(keys, "anonymous")
	}
	if len(keys) != 1 {
		return ""
	}
	return keys[0]
}

// Issue is one validation error or warning. Path is a JSON pointer into the
// document ("" for the document as a whole).
type Issue struct {
	Path    string `json:"path" yaml:"path"`
	Code    string `json:"code" yaml:"code"`
	Message string `json:"message" yaml:"message"`
}
