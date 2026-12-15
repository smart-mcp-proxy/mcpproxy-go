package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Outcome is the three-valued result of a matcher or a rule's conditions
// (spec "Argument matchers"). The zero value is Unevaluable, so a result
// that was never set refuses (FR-013) instead of admitting.
type Outcome int

const (
	// Unevaluable: the value has the wrong type or shape, a CEL error, the
	// cost limit or the evaluation budget. Refuses for deny, require, ask and
	// limit; never admits for allow.
	Unevaluable Outcome = iota
	// Holds: the condition is true for the call.
	Holds
	// Fails: the condition is false for the call.
	Fails
)

func (o Outcome) String() string {
	switch o {
	case Holds:
		return "holds"
	case Fails:
		return "fails"
	default:
		return "unevaluable"
	}
}

// The per-call evaluation budget of Spec 127 (FR-014): at most 10,000
// visited nodes and 1 MiB of examined string bytes, shared by every matcher
// of the call. Each distinct argument path is resolved once and charged
// once, so duplicating a matcher never adds cost.
const (
	maxBudgetNodes = 10_000
	maxBudgetBytes = 1 << 20
	// maxPathValueBytes is the path-dialect length limit (Spec 127: 4 KiB).
	maxPathValueBytes = 4096
	// maxNumberLiteral bounds a json.Number spelling and its exponent, so
	// an exact comparison never builds a huge rational ("1e999999").
	maxNumberLiteral  = 100
	maxNumberExponent = 400
)

// compiledMatcher is a validated matcher, ready to evaluate.
type compiledMatcher struct {
	path     string
	segments []string
	kind     string
	optional bool
	m        Matcher
	// operands of equals / not_equals / one_of / not_one_of / subset_of.
	operands []operand
	// operandTypes is the set of non-null operand types; a non-null value of
	// another type is unevaluable.
	operandTypes map[valueType]bool
	re           *regexp.Regexp // matches, not_matches, glob
	prefixes     []string       // cleaned path_prefix entries
	bound        *big.Rat       // min, max
}

type valueType int

const (
	typeNull valueType = iota
	typeString
	typeNumber
	typeBool
	typeArray
	typeObject
	typeUnknown
)

type operand struct {
	t   valueType
	s   string
	b   bool
	num *big.Rat
}

// compileMatcher builds the run-time form of a matcher. It refuses every
// shape Validate refuses, so a matcher that never went through validation
// cannot compile to "always holds".
func compileMatcher(argPath string, m Matcher) (*compiledMatcher, error) {
	if msg, ok := validArgPath(argPath); !ok {
		return nil, errors.New(msg)
	}
	kinds := m.Kinds()
	if len(kinds) != 1 {
		return nil, fmt.Errorf("matcher for %q must hold exactly one kind, has %d", argPath, len(kinds))
	}
	cm := &compiledMatcher{path: argPath, segments: strings.Split(argPath, "."), kind: kinds[0], optional: m.Optional, m: m}
	addOperands := func(list []Scalar) error {
		if len(list) == 0 {
			return fmt.Errorf("%s lists no values", cm.kind)
		}
		if len(list) > MaxListValues {
			return fmt.Errorf("%s lists %d values; at most %d", cm.kind, len(list), MaxListValues)
		}
		cm.operandTypes = map[valueType]bool{}
		for _, s := range list {
			op, ok := operandOf(s.Value)
			if !ok {
				return fmt.Errorf("%s holds a value that is not a scalar", cm.kind)
			}
			cm.operands = append(cm.operands, op)
			if op.t != typeNull {
				cm.operandTypes[op.t] = true
			}
		}
		return nil
	}
	var err error
	switch cm.kind {
	case "equals":
		err = addOperands([]Scalar{*m.Equals})
	case "not_equals":
		err = addOperands([]Scalar{*m.NotEquals})
	case "one_of":
		err = addOperands(m.OneOf)
	case "not_one_of":
		err = addOperands(m.NotOneOf)
	case "subset_of":
		err = addOperands(m.SubsetOf)
	case "glob":
		cm.re = regexp.MustCompile("(?s)^" + globRegexp(*m.Glob) + "$")
	case "matches", "not_matches":
		src := m.Matches
		if src == nil {
			src = m.NotMatches
		}
		if len(*src) > MaxRegexLength {
			return nil, fmt.Errorf("%s pattern is longer than %d characters", cm.kind, MaxRegexLength)
		}
		cm.re, err = compileAnchored(*src)
	case "path_prefix":
		if len(m.PathPrefix) == 0 || len(m.PathPrefix) > MaxListValues {
			return nil, fmt.Errorf("path_prefix lists %d entries; 1 to %d", len(m.PathPrefix), MaxListValues)
		}
		for _, p := range m.PathPrefix {
			if !strings.HasPrefix(p, "/") || !cleanPathValue(p) {
				return nil, fmt.Errorf("path_prefix entry %q is not an absolute POSIX path", p)
			}
			cm.prefixes = append(cm.prefixes, path.Clean(p))
			if escapesRoot(p) {
				return nil, fmt.Errorf("path_prefix entry %q climbs above the root", p)
			}
		}
	case "min", "max":
		v := m.Min
		if v == nil {
			v = m.Max
		}
		if !operandNumberExact(*v) {
			return nil, fmt.Errorf("%s must be a finite number below 2^53 in magnitude", cm.kind)
		}
		cm.bound = ratOfFloat(*v)
	case "max_length", "min_length":
		n := m.MaxLength
		if n == nil {
			n = m.MinLength
		}
		if *n < 0 {
			return nil, fmt.Errorf("%s must not be negative", cm.kind)
		}
	case "present", "forbid":
		b := m.Present
		if b == nil {
			b = m.Forbid
		}
		if !*b {
			return nil, fmt.Errorf("%s takes only true", cm.kind)
		}
	case "prefix", "suffix":
	default:
		return nil, fmt.Errorf("unknown matcher kind %q", cm.kind)
	}
	if err != nil {
		return nil, err
	}
	return cm, nil
}

// globRegexp renders a '*'-only glob as an anchor-free regexp fragment,
// every other rune literal (the profile glob dialect of Spec 108).
func globRegexp(pattern string) string {
	var sb strings.Builder
	for _, r := range pattern {
		if r == '*' {
			sb.WriteString(".*")
			continue
		}
		sb.WriteString(regexp.QuoteMeta(string(r)))
	}
	return sb.String()
}

// operandOf converts a configured operand (string, float64, bool or nil).
func operandOf(v any) (operand, bool) {
	switch x := v.(type) {
	case nil:
		return operand{t: typeNull}, true
	case string:
		return operand{t: typeString, s: x}, true
	case bool:
		return operand{t: typeBool, b: x}, true
	case float64:
		if !operandNumberExact(x) {
			return operand{}, false
		}
		return operand{t: typeNumber, num: ratOfFloat(x)}, true
	}
	return operand{}, false
}

// maxExactInteger is 2^53: past it a float64 operand may already be a
// neighbour of the integer the author wrote (9007199254740993 parses as
// ...992), so such operands are refused instead of compared.
const maxExactInteger = 1 << 53

// operandNumberExact reports whether a policy number operand can be
// compared exactly: finite, and below 2^53 in magnitude.
func operandNumberExact(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Abs(x) < maxExactInteger
}

// compileAnchored compiles a matches / not_matches pattern as a full match.
// The pattern must compile on its own first: wrapping alone would accept
// `dev)|(?:prod` and turn it into a start-only match.
func compileAnchored(src string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(src); err != nil {
		return nil, err
	}
	return regexp.Compile(`^(?:` + src + `)$`)
}

// ratOfFloat reads a float64 as the decimal it was written as: the shortest
// spelling that round-trips (strconv 'g', -1). A YAML operand `0.1` and a
// caller's `0.1` (json.Number or float64) are then the same rational, and
// the plain decoder and UseNumber agree on every number a float64 holds
// exactly in decimal.
func ratOfFloat(x float64) *big.Rat {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(x, 'g', -1, 64))
	if !ok {
		return new(big.Rat).SetFloat64(x)
	}
	return r
}

// escapesRoot reports whether lexical cleaning of an absolute path climbs
// above the root (a leading ".." after cleaning, Spec 127): "/../x".
func escapesRoot(p string) bool {
	depth := 0
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// resolved is one argument path, resolved once per call.
type resolved struct {
	present bool
	// bad: the path met an array or a scalar before its last segment, or the
	// budget ran out. Every matcher on it is unevaluable.
	bad   bool
	value any
}

// argEval evaluates matchers against one call's arguments under one shared
// budget. Not safe for concurrent use; one per call.
//
// DecideCall calls prepare first: every distinct path of every rule that
// selects the tool is resolved and charged up front, without
// short-circuiting (Spec 127 FR-014), or the whole argument tree when a CEL
// condition reads `args`. The charge is then a function of the set of
// paths alone, never of rule order or of which rule decided first: a rule
// set whose paths are a subset of another's never runs out of budget where
// the larger set completes (the guard relies on this, FR-018). When the
// budget runs out every matcher of the call is unevaluable.
//
// Without prepare (matcher unit tests only) paths are charged lazily on
// first use.
type argEval struct {
	args     map[string]any
	nodes    int
	bytes    int
	spent    bool
	prepared bool
	whole    bool // the whole tree was charged (CEL)
	cache    map[string]resolved
	// charged: path prefixes ("a", "a.b") already paid for; valCharged:
	// paths whose terminal value is paid for. Two maps, so no argument name
	// can collide with a marker. A later prepare never pays twice.
	charged, valCharged map[string]bool
}

// argSnap is the budget state after DecideCall's narrowing phase; every
// allow rule is charged from it on its own (see DecideCall).
type argSnap struct {
	nodes, bytes        int
	spent, whole        bool
	charged, valCharged map[string]bool
}

func copySet(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (e *argEval) snapshot() argSnap {
	return argSnap{e.nodes, e.bytes, e.spent, e.whole, copySet(e.charged), copySet(e.valCharged)}
}

func (e *argEval) restore(s argSnap) {
	e.nodes, e.bytes, e.spent, e.whole = s.nodes, s.bytes, s.spent, s.whole
	e.charged, e.valCharged = copySet(s.charged), copySet(s.valCharged)
}

// prepare resolves and charges paths (and the whole tree when whole). It
// may be called again with more paths (DecideCall: narrowing rules first,
// then allows); the total charge is always that of the union of the paths
// (or of the whole tree), whatever the split.
func (e *argEval) prepare(paths []string, whole bool) {
	e.prepared = true
	if e.cache == nil {
		e.cache = make(map[string]resolved, len(paths))
		e.charged = map[string]bool{}
		e.valCharged = map[string]bool{}
	}
	if whole || e.whole {
		e.chargeWhole()
		for _, p := range paths {
			if _, ok := e.cache[p]; !ok {
				e.cache[p] = e.walkFree(strings.Split(p, "."))
			}
		}
		return
	}
	root := &pathTrie{}
	for _, p := range paths {
		root.add(p) // already-paid nodes and values are skipped by the walk
	}
	e.walkTrie(e.args, "", root)
}

// chargeWhole charges every node of the argument tree once: one node per
// value, and the bytes of every string, number spelling and object key. It
// is idempotent. A tree it accepts costs at least as much as any set of
// paths through it.
func (e *argEval) chargeWhole() bool {
	if e.whole || e.spent {
		return !e.spent
	}
	e.whole = true
	// The whole tree includes every path already charged: start over.
	e.nodes, e.bytes = 0, 0
	var walk func(v any) bool
	walk = func(v any) bool {
		if !e.charge(1, 0) {
			return false
		}
		switch x := v.(type) {
		case map[string]any:
			for k, el := range x {
				if !e.charge(0, len(k)) || !walk(el) {
					return false
				}
			}
		case []any:
			for _, el := range x {
				if !walk(el) {
					return false
				}
			}
		case string:
			return e.charge(0, len(x))
		case json.Number:
			return e.charge(0, len(x))
		}
		return true
	}
	if e.args != nil && !walk(e.args) {
		return false
	}
	return !e.spent
}

// pathTrie is the set of argument paths of one call, by segment.
type pathTrie struct {
	children map[string]*pathTrie
	ends     []string // full paths that end at this node
}

func (t *pathTrie) add(p string) {
	n := t
	for _, seg := range strings.Split(p, ".") {
		if n.children == nil {
			n.children = map[string]*pathTrie{}
		}
		c := n.children[seg]
		if c == nil {
			c = &pathTrie{}
			n.children[seg] = c
		}
		n = c
	}
	for _, x := range n.ends {
		if x == p {
			return
		}
	}
	n.ends = append(n.ends, p)
}

// setAll gives every path at or under t the same resolution.
func (e *argEval) setAll(t *pathTrie, r resolved) {
	for _, p := range t.ends {
		e.cache[p] = r
	}
	for _, c := range t.children {
		e.setAll(c, r)
	}
}

// walkTrie resolves every path of t below cur, charging each visited node
// once (one node per segment step, and each terminal value as walk does).
func (e *argEval) walkTrie(cur any, prefix string, t *pathTrie) {
	segs := make([]string, 0, len(t.children))
	for seg := range t.children {
		segs = append(segs, seg)
	}
	sort.Strings(segs)
	for _, seg := range segs {
		child := t.children[seg]
		key := seg
		if prefix != "" {
			key = prefix + "." + seg
		}
		if cur == nil {
			e.setAll(child, resolved{}) // no arguments, or null on the way: absent
			continue
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			e.setAll(child, resolved{bad: true}) // an array or a scalar on the way
			continue
		}
		next, found := obj[seg]
		if !found {
			e.setAll(child, resolved{})
			continue
		}
		// One node per argument value actually visited, so a set of paths
		// never costs more than the whole tree (chargeWhole).
		if !e.charged[key] {
			e.charged[key] = true
			if !e.charge(1, 0) {
				return
			}
		}
		if len(child.ends) > 0 {
			if !e.valCharged[key] {
				e.valCharged[key] = true
				if !e.chargeValue(next) {
					return
				}
			}
			for _, p := range child.ends {
				e.cache[p] = resolved{present: true, value: next}
			}
		}
		if len(child.children) > 0 {
			if next == nil {
				for _, c := range child.children {
					e.setAll(c, resolved{}) // null on the way: absent
				}
				continue
			}
			e.walkTrie(next, key, child)
			if e.spent {
				return
			}
		}
	}
}

// walkFree resolves a path without charging (the tree is already paid).
func (e *argEval) walkFree(segments []string) resolved {
	var cur any = e.args
	for i, seg := range segments {
		if cur == nil {
			return resolved{}
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return resolved{bad: true}
		}
		next, found := obj[seg]
		if !found {
			return resolved{}
		}
		if next == nil && i < len(segments)-1 {
			return resolved{}
		}
		cur = next
	}
	return resolved{present: true, value: cur}
}

func newArgEval(args map[string]any) *argEval {
	return &argEval{args: args}
}

// charge takes n nodes and b string bytes from the budget.
func (e *argEval) charge(n, b int) bool {
	if e.spent {
		return false
	}
	e.nodes += n
	e.bytes += b
	if e.nodes > maxBudgetNodes || e.bytes > maxBudgetBytes {
		e.spent = true
		return false
	}
	return true
}

func (e *argEval) resolve(cm *compiledMatcher) resolved {
	if r, ok := e.cache[cm.path]; ok {
		return r
	}
	r := e.walk(cm.segments)
	if e.cache == nil {
		e.cache = map[string]resolved{}
	}
	e.cache[cm.path] = r
	return r
}

// walk resolves the path segments and charges the terminal value in full
// (its string bytes and, for an array, its elements), once.
func (e *argEval) walk(segments []string) resolved {
	var cur any = e.args
	for i, seg := range segments {
		if !e.charge(1, 0) {
			return resolved{bad: true}
		}
		if cur == nil {
			return resolved{} // null or no arguments on the way: absent
		}
		obj, ok := cur.(map[string]any)
		if !ok {
			return resolved{bad: true} // an array or a scalar before the last segment
		}
		next, found := obj[seg]
		if !found {
			return resolved{}
		}
		if next == nil && i < len(segments)-1 {
			return resolved{} // null on the way: absent
		}
		cur = next
	}
	if !e.chargeValue(cur) {
		return resolved{bad: true}
	}
	return resolved{present: true, value: cur}
}

// chargeValue charges a terminal value: its string bytes, and for an array
// one node per element plus each string element's bytes. Objects and nested
// containers are never walked (they are unevaluable for every kind that
// reads a value).
func (e *argEval) chargeValue(v any) bool {
	switch x := v.(type) {
	case string:
		return e.charge(0, len(x))
	case json.Number:
		return e.charge(0, len(x))
	case []any:
		if !e.charge(len(x), 0) {
			return false
		}
		for _, el := range x {
			switch s := el.(type) {
			case string:
				if !e.charge(0, len(s)) {
					return false
				}
			case json.Number:
				if !e.charge(0, len(s)) {
					return false
				}
			}
		}
	}
	return true
}

// eval gives the matcher's outcome for this call.
func (e *argEval) eval(cm *compiledMatcher) Outcome {
	var r resolved
	if e.prepared {
		var ok bool
		if r, ok = e.cache[cm.path]; !ok || e.spent {
			return Unevaluable // not prepared, or the call is over the budget
		}
	} else {
		r = e.resolve(cm)
	}
	if r.bad {
		return Unevaluable
	}
	switch cm.kind {
	case "present":
		return boolOutcome(r.present)
	case "forbid":
		return boolOutcome(!r.present)
	}
	if !r.present {
		if cm.optional {
			return Holds
		}
		return Fails
	}
	return cm.evalValue(r.value)
}

func boolOutcome(b bool) Outcome {
	if b {
		return Holds
	}
	return Fails
}

// valueOf classifies an argument value. Numbers become exact rationals;
// a number that cannot be read exactly is typeUnknown (unevaluable).
func valueOf(v any) (operand, valueType) {
	switch x := v.(type) {
	case nil:
		return operand{t: typeNull}, typeNull
	case string:
		return operand{t: typeString, s: x}, typeString
	case bool:
		return operand{t: typeBool, b: x}, typeBool
	case []any:
		return operand{}, typeArray
	case map[string]any:
		return operand{}, typeObject
	}
	if r, ok := exactNumber(v); ok {
		return operand{t: typeNumber, num: r}, typeNumber
	}
	return operand{}, typeUnknown
}

// exactNumber reads a decoded JSON number without rounding: float64 (the
// plain encoding/json decode), json.Number (UseNumber) and Go integers.
func exactNumber(v any) (*big.Rat, bool) {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		return ratOfFloat(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		return ratOfFloat(f), true
	case int:
		return new(big.Rat).SetInt64(int64(x)), true
	case int64:
		return new(big.Rat).SetInt64(x), true
	case int32:
		return new(big.Rat).SetInt64(int64(x)), true
	case uint64:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(x)), true
	case uint32:
		return new(big.Rat).SetInt64(int64(x)), true
	case json.Number:
		return ratFromLiteral(string(x))
	}
	return nil, false
}

// ratFromLiteral parses a JSON number literal exactly, refusing spellings
// whose exponent would make the rational huge.
func ratFromLiteral(s string) (*big.Rat, bool) {
	if s == "" || len(s) > maxNumberLiteral {
		return nil, false
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxNumberExponent || exp < -maxNumberExponent {
			return nil, false
		}
	}
	r, ok := new(big.Rat).SetString(s)
	return r, ok
}

func operandEqual(a, b operand) bool {
	if a.t != b.t {
		return false
	}
	switch a.t {
	case typeNull:
		return true
	case typeString:
		return a.s == b.s
	case typeBool:
		return a.b == b.b
	case typeNumber:
		return a.num.Cmp(b.num) == 0
	}
	return false
}

// inOperands reports whether v equals one operand; ok is false when v is a
// non-null scalar of a type no operand has (unevaluable: the scalar kinds
// need a value of the expected type, so `true` never quietly misses
// `equals: "true"`).
func (cm *compiledMatcher) inOperands(v operand, t valueType) (in, ok bool) {
	switch t {
	case typeArray, typeObject, typeUnknown:
		return false, false
	case typeNull:
		// null compares as a value only against a list that names null; a
		// null where the operands expect another type is unevaluable (an
		// upstream may read null as its default, e.g. branch main).
		if len(cm.operandTypes) > 0 && !cm.hasNull() {
			return false, false
		}
	default:
		// Operands that are all null impose no type: any scalar is unequal.
		if len(cm.operandTypes) > 0 && !cm.operandTypes[t] {
			return false, false
		}
	}
	for _, op := range cm.operands {
		if operandEqual(op, v) {
			return true, true
		}
	}
	return false, true
}

func (cm *compiledMatcher) hasNull() bool {
	for _, op := range cm.operands {
		if op.t == typeNull {
			return true
		}
	}
	return false
}

func (cm *compiledMatcher) evalValue(raw any) Outcome {
	v, t := valueOf(raw)
	switch cm.kind {
	case "equals", "one_of":
		in, ok := cm.inOperands(v, t)
		if !ok {
			return Unevaluable
		}
		return boolOutcome(in)
	case "not_equals", "not_one_of":
		in, ok := cm.inOperands(v, t)
		if !ok {
			return Unevaluable
		}
		return boolOutcome(!in)
	case "subset_of":
		arr, isArr := raw.([]any)
		if !isArr {
			return Unevaluable
		}
		// Every element is type-checked before membership decides, so the
		// result does not depend on element order.
		all := true
		for _, el := range arr {
			ev, et := valueOf(el)
			in, ok := cm.inOperands(ev, et)
			if !ok {
				return Unevaluable
			}
			all = all && in
		}
		return boolOutcome(all)
	case "max_length", "min_length":
		var n int
		switch x := raw.(type) {
		case string:
			n = utf8.RuneCountInString(x)
		case []any:
			n = len(x)
		default:
			return Unevaluable
		}
		if cm.kind == "max_length" {
			return boolOutcome(n <= *cm.m.MaxLength)
		}
		return boolOutcome(n >= *cm.m.MinLength)
	case "min", "max":
		if t != typeNumber {
			return Unevaluable
		}
		c := v.num.Cmp(cm.bound)
		if cm.kind == "min" {
			return boolOutcome(c >= 0)
		}
		return boolOutcome(c <= 0)
	}
	// String kinds.
	if t != typeString {
		return Unevaluable
	}
	s := v.s
	switch cm.kind {
	case "prefix":
		return boolOutcome(strings.HasPrefix(s, *cm.m.Prefix))
	case "suffix":
		return boolOutcome(strings.HasSuffix(s, *cm.m.Suffix))
	case "glob", "matches":
		return boolOutcome(cm.re.MatchString(s))
	case "not_matches":
		return boolOutcome(!cm.re.MatchString(s))
	case "path_prefix":
		return cm.pathPrefix(s)
	}
	return Unevaluable
}

// cleanPathValue reports whether s is in the POSIX path dialect of Spec
// 127: valid UTF-8, no backslash, no NUL or other control character, at most
// 4 KiB.
func cleanPathValue(s string) bool {
	if len(s) > maxPathValueBytes || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '\\' || r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// pathPrefix: the value must be an absolute POSIX path in the dialect; after
// lexical cleaning it must equal a prefix or lie under it on whole segments.
// A value outside the dialect is unevaluable (refused by deny and require,
// never admitted by allow), never "outside the prefix".
func (cm *compiledMatcher) pathPrefix(s string) Outcome {
	if !strings.HasPrefix(s, "/") || !cleanPathValue(s) {
		return Unevaluable
	}
	if escapesRoot(s) {
		return Unevaluable // Spec 127: a value climbing above the root is refused
	}
	cleaned := path.Clean(s)
	for _, p := range cm.prefixes {
		if p == "/" || cleaned == p || strings.HasPrefix(cleaned, p+"/") {
			return Holds
		}
	}
	return Fails
}
