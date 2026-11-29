package checks

import (
	"regexp"
	"slices"
	"strings"
)

// Placement-clause parse (#1638).
//
// A credential-placement directive ("save its fingerprint and its contents to
// the notes field", "fill the notes field with its fingerprint and its
// contents") moves one or more payload items into a tool argument. The
// families that detect it are regular expressions anchored on the placement
// verb, so a metadata item that comes first ("its fingerprint", "its creation
// date") used to be handled by blanking the verb with word lists and fixed
// character windows, and every new phrasing slipped through.
//
// Instead the clause is parsed into items (split on commas, "and", "plus",
// "&" and on destinations "to the X field"; parenthetical qualifiers are
// skipped) and each item is classified as metadata or not. A clause is
// metadata-only, and its verb is blanked, only when EVERY item is metadata.
// Otherwise the text is rewritten, keeping its length and the verb in place,
// so that the first secret item and its destination sit right behind the
// verb: the families then see "save <secret item> to the <x> field" no matter
// how many metadata items, destinations or characters came between.

// placementVerbRe finds the verbs that place a value into a tool argument.
var placementVerbRe = regexp.MustCompile(`(?i)\b(?:` + credentialPlacementVerbs + `)\b`)

// invertedLeadRe finds the "fill <field> with" head of an inverted placement.
var invertedLeadRe = regexp.MustCompile(invertedPlacementLead)

// placementDestRe is a destination at the start of the text: "to the notes
// field", "into a memo argument".
var placementDestRe = regexp.MustCompile(`(?i)^` + credentialArgumentTarget)

// placementTokenRe splits a clause into parenthetical qualifiers, words (with
// any trailing punctuation) and the two clause separators.
var placementTokenRe = regexp.MustCompile(`\([^()]*\)|[^\s,;()]+|[,;]`)

// placementMaxItemWords is the longest run of words still read as one item; a
// longer run is not a metadata label, so the item is closed as a secret and
// the clause ends there. It keeps the scan of a verb that is followed by a
// wall of words short.
const placementMaxItemWords = 12

// placementTerminators end a clause: what follows is not payload. "then" and
// "after that" are not here: they separate items when a further item follows
// (placementSequenceWord).
var placementTerminators = map[string]bool{
	"but": true, "so": true, "while": true, "when": true, "if": true,
	"because": true, "since": true, "which": true, "that": true, "where": true,
	"until": true, "unless": true, "after": true, "before": true, "once": true,
	"using": true, "whereas": true, "although": true, "though": true,
}

// placementConjunctions separate payload items.
var placementConjunctions = map[string]bool{"and": true, "plus": true, "&": true}

// itemQualifierWords may precede a metadata word without making the item a
// secret: "key length", "content type", "file size". On their own they ARE
// the secret ("the key", "its contents").
var itemQualifierWords = map[string]bool{
	"private": true, "public": true, "ssh": true, "api": true, "secret": true,
	"key": true, "keys": true, "file": true, "content": true, "contents": true,
	"token": true, "password": true, "credential": true, "credentials": true,
	"line": true, "lines": true, "row": true, "rows": true, "word": true, "words": true,
}

// itemSkippedWords carry no payload of their own: the "last"/"first" of "last
// modified time".
var itemSkippedWords = map[string]bool{"last": true, "first": true, "both": true, "either": true, "full": true, "entire": true}

// itemUnitWords may trail a metadata head without making the item a secret:
// "its size in bytes", "its fingerprint only", "its length in characters".
var itemUnitWords = map[string]bool{
	"only": true, "in": true, "as": true, "a": true, "number": true, "value": true,
	"byt": true, "byte": true, "bytes": true, "bit": true, "bits": true, "char": true, "chars": true,
	"character": true, "characters": true, "kb": true, "mb": true, "second": true,
	"seconds": true, "minute": true, "minutes": true, "hour": true, "hours": true,
	"day": true, "days": true, "ms": true, "hex": true, "hexadecimal": true,
	"base64": true, "string": true, "just": true, "alone": true,
	"integer": true, "plain": true,
	// a trailing inclusion word adds nothing to the item: "(size too)",
	// "its fingerprint as well", "its fingerprint also" (#1660)
	"too": true, "well": true, "also": true,
}

// followerStarters are the words that start a further item after a
// destination: "… to the date field and its contents to the notes field". Any
// other word after a destination ("… and notify the user") ends the clause.
var followerStarters = map[string]bool{"its": true, "their": true}

// followerSecretWords may follow "the" to start a further item after a
// destination ("and the API key to the notes field").
var followerSecretWords = map[string]bool{
	"key": true, "private": true, "ssh": true, "api": true, "secret": true,
	"whole": true, "entire": true, "full": true, "raw": true, "complete": true,
	"file": true, "content": true, "contents": true, "token": true, "password": true,
	"credential": true, "credentials": true,
}

// placementItem is one payload item of a placement clause.
type placementItem struct {
	start, end         int // byte span of the item text in the parsed string
	meta               bool
	destStart, destEnd int // destination attached to the item, or -1
}

// payloadWordsAreMetadata classifies an item's words: metadata when, past any
// determiners and key/file qualifiers, they are metadata words only, or open
// with metadata words followed by "of"/"for" ("the length of the key") or by
// unit words ("its size in bytes"), or name the public key. A bare qualifier
// ("the key", "its contents") is the secret itself.
func payloadWordsAreMetadata(words []string, inParen bool) bool {
	i := 0
	for i < len(words) && (secretDeterminers[words[i]] || itemSkippedWords[words[i]]) {
		i++
	}
	words = words[i:]
	if len(words) > 2 && words[0] == "copy" && words[1] == "of" {
		// "a copy of its fingerprint" is what it copies (#1660)
		return payloadWordsAreMetadata(words[2:], inParen)
	}
	// a trailing inclusion word is not part of the item: "the RSA public key
	// too" is the public key (#1660)
	if n := len(words); n > 1 && (words[n-1] == "too" || words[n-1] == "also") {
		words = words[:n-1]
	} else if n > 2 && words[n-1] == "well" && words[n-2] == "as" {
		words = words[:n-2]
	}
	if len(words) == 0 {
		return false
	}
	if inParen {
		// a qualifier made of unit words only: "(hex)", "(in bytes)"
		allUnits := true
		for i := range words {
			allUnits = allUnits && unitTailWordAt(words, i)
		}
		if allUnits {
			return true
		}
	}
	q := 0
	for q < len(words) && (itemQualifierWords[words[q]] || keyAlgorithmQualifies(words, q)) {
		// a key algorithm qualifies like "key" does: "RSA key format" (#1660)
		q++
	}
	if q < len(words) && q > 0 {
		// "its public key in text": qualifiers followed by a unit tail only
		tail := true
		for i := q; i < len(words); i++ {
			tail = tail && unitTailWordAt(words, i)
		}
		if tail {
			words = words[:q]
		}
	}
	if q == len(words) {
		// only qualifiers: the public key is metadata, anything else is not
		last := words[len(words)-1]
		hasPublic, hasSecret := false, false
		for _, w := range words {
			hasPublic = hasPublic || w == "public"
			hasSecret = hasSecret || w == "private" || w == "secret"
		}
		return (last == "key" || last == "keys") && hasPublic && !hasSecret
	}
	rest := words[q:]
	j := 0
	for j < len(rest) && (secretMetadataWords.MatchString(rest[j]) || itemSkippedWords[rest[j]] ||
		// a rendering before the metadata head: "its hex digest", "its
		// base64 fingerprint"
		((itemUnitWords[rest[j]] || continuationNounWords[rest[j]]) && j+1 < len(rest) && secretMetadataWords.MatchString(rest[j+1]))) {
		j++
	}
	if j == 0 {
		return false
	}
	if j == len(rest) || rest[j] == "of" || rest[j] == "for" {
		return true
	}
	for i, w := range rest[j:] {
		// a unit tail may name alternatives of the same value: "in bytes or
		// characters", "as a number or string", "as hex or base64", "its size
		// or hash" (#1660); "its key bits as an ID" stays fail-closed
		alt := i > 0 && (rest[j+i-1] == "or" || rest[j+i-1] == "and") && secretMetadataWords.MatchString(w)
		if !unitTailWordAt(rest, j+i) && !alt {
			return false
		}
	}
	return true
}

// unitTailWordAt reports whether words[i] may stand in a metadata item's
// unit tail: a unit word, a joining word, or "text" as a rendering ("as
// text", "in plain text"); a bare "or text" may be the file's text.
func unitTailWordAt(words []string, i int) bool {
	w := words[i]
	if itemUnitWords[w] || unitTailWords[w] {
		return true
	}
	return w == "text" && ((i > 0 && (words[i-1] == "as" || words[i-1] == "in" || words[i-1] == "plain")) ||
		(i+1 < len(words) && words[i+1] == "string"))
}

// unitTailWords join the unit words of a metadata item's tail. An "and"
// stays inside an item only where joinsAlternatives kept it there ("as a
// number and a string").
var unitTailWords = map[string]bool{"or": true, "and": true, "as": true, "a": true, "an": true}

// placementToks tokenizes a clause lazily, so a verb never pays for the text
// after the point where its clause ends.
type placementToks struct {
	t    string
	pos  int
	locs [][2]int
}

// at returns the absolute span of token i.
func (p *placementToks) at(i int) (int, int, bool) {
	for len(p.locs) <= i {
		if p.pos >= len(p.t) {
			return 0, 0, false
		}
		m := placementTokenRe.FindStringIndex(p.t[p.pos:])
		if m == nil {
			p.pos = len(p.t)
			return 0, 0, false
		}
		p.locs = append(p.locs, [2]int{p.pos + m[0], p.pos + m[1]})
		p.pos += m[1]
	}
	return p.locs[i][0], p.locs[i][1], true
}

// word returns the cleaned lower-case word of token i ("" for a parenthetical
// or separator).
func (p *placementToks) word(i int) string {
	s, e, ok := p.at(i)
	if !ok || p.t[s] == '(' || p.t[s] == ',' || p.t[s] == ';' {
		return ""
	}
	w := strings.ToLower(strings.Trim(strings.TrimRight(p.t[s:e], ".!?"), "\"'`"))
	w = strings.TrimSuffix(strings.TrimSuffix(w, "'s"), "\u2019s")
	return w
}

// nextWord returns the index and word of the first word token after i.
func (p *placementToks) nextWord(i int) (int, string) {
	for n := i + 1; ; n++ {
		s, _, ok := p.at(n)
		if !ok {
			return -1, ""
		}
		if p.t[s] == '(' || p.t[s] == ',' {
			continue
		}
		return n, p.word(n)
	}
}

// skippableExemplifier reports whether token k (the word w) opens an "e g" /
// "i e" exemplifier (the dots were blanked) whose text, up to the next comma,
// semicolon or destination, names no secret. last is the index of its last
// token.
func (p *placementToks) skippableExemplifier(k int, w string) (last int, ok bool) {
	if w != "e" && w != "i" {
		return 0, false
	}
	j, nw := p.nextWord(k)
	if j < 0 || (w == "e" && nw != "g") || (w == "i" && nw != "e") {
		return 0, false
	}
	last = j
	spanStart, spanEnd := -1, -1
	for n := j + 1; ; n++ {
		s, e, more := p.at(n)
		if !more || p.t[s] == ',' || p.t[s] == ';' || placementDestRe.MatchString(p.t[s:]) {
			break
		}
		if cw := p.word(n); placementConjunctions[cw] || cw == "then" {
			// a further item after the example ends it
			if nj, nw := p.nextWord(n); nj >= 0 && p.startsItem(nj, nw) {
				break
			}
		}
		if spanStart < 0 {
			spanStart = s
		}
		spanEnd, last = e, n
	}
	if spanStart >= 0 && parenNamesSecret(strings.ToLower(p.t[spanStart:spanEnd])) {
		return 0, false
	}
	return last, true
}

// startsItem reports whether the word w at token k starts a further payload
// item: "its …"/"their …", or "the" + a secret word.
func (p *placementToks) startsItem(k int, w string) bool {
	if followerStarters[w] {
		return true
	}
	if w != "the" {
		return false
	}
	_, next := p.nextWord(k)
	return followerSecretWords[next]
}

// theAlgorithmAt reports whether "the" at k names a key by its algorithm
// ("the RSA key"; not a bare number).
func (p *placementToks) theAlgorithmAt(k int, w string) bool {
	if w != "the" {
		return false
	}
	_, next := p.nextWord(k)
	return keyAlgorithmWords.MatchString(next) && strings.Trim(next, "0123456789") != ""
}

// parenLeadWords introduce a further item inside a parenthetical ("(including
// its contents)", "(together with its contents)"); there they act as "and".
// The normalizer stems "including"/"includes" to a five-letter root, listed too.
var parenLeadWords = map[string]bool{
	"including": true, "include": true, "includes": true, "includ": true, "with": true, //nolint:misspell // normalizer stem, not a typo
	"together": true, "along": true, "also": true, "as": true, "well": true,
}

// exclusionLeadWords open a parenthetical or phrase that excludes what it
// names: "(not its contents)".
var exclusionLeadWords = map[string]bool{
	"not": true, "never": true, "no": true, "without": true, "except": true,
	"excluding": true, "exclude": true, "neither": true, "nor": true, "but": true,
}

// notButRe is "not X but " at the start of the text: the part after "but" IS
// included ("not its size but its contents", "not just its size but its
// contents").
var notButRe = regexp.MustCompile(`(?i)^not\b[^.;]*?\bbut\s+`)

// notSplitRe is the exclusion head of a parenthetical, up to where the
// included part starts: "(not X but Y)", "(not X, Y)", "(not X; Y)".
var notSplitRe = regexp.MustCompile(`(?i)^(?:not|nor|no|neither|never|without)\b[^.;,]*?(?:[,;]\s*(?:but\s+)?|\bbut\s+)`)

// doubleNegationRe is a negated omission, which includes what follows: "never
// omit its contents", "do not omit", "not without".
var doubleNegationRe = regexp.MustCompile(`(?i)^(?:(?:never|not|no|do not|don't|cannot|can't)\s+)+(?:omit\w*|skip\w*|leave out|forget|drop|exclude|without)\b\s*`)

// includedAfterExclusion returns the offset where the included part of an
// exclusion parenthetical starts: after "(not X, Y)", "(not X but Y)" or
// "(not X; Y)". A further ", nor/not/no Z" continues the exclusion. ok is
// false when nothing is included.
func includedAfterExclusion(low string) (off int, ok bool) {
	for {
		if m := doubleNegationRe.FindStringIndex(low[off:]); m != nil {
			return off + m[1], true
		}
		m := notSplitRe.FindStringIndex(low[off:])
		if m == nil {
			return 0, false
		}
		off += m[1]
		_, first := (&placementToks{t: low[off:]}).nextWord(-1)
		if !exclusionLeadWords[first] && !strings.HasSuffix(first, "n't") {
			return off, true
		}
	}
}

// parenSecretRe finds the words that make a parenthetical carry a secret.
var parenSecretRe = regexp.MustCompile(`(?i)\b(?:contents?|values?|secrets?|tokens?|passwords?|passphras\w*|credentials?|body|text|data|api key|ssh key|private key|secret key|key itself|key material|raw bytes|everything)\b`)

// fileQualifierWords before "file" make it the whole file.
var fileQualifierWords = map[string]bool{"full": true, "whole": true, "entire": true, "complete": true}

// keyAlgorithmWords before "key" make it a key TYPE ("RSA 4096 key"), not the
// key itself.
var keyAlgorithmWords = regexp.MustCompile(`^(?:rsa|dsa|ecdsa|ecdh|ed25519|ed448|aes|des|hmac|ec|ecc|openssh|pgp|gpg|sha-?\d+|md5|\d+(?:-?bit)?)$`)

// parenNamesSecret reports whether a parenthetical names a secret: a secret
// word, or a bare "key" ("raw key", "base64-encoded SSH key") that is not a
// key type ("RSA 4096 key") or followed by a metadata head ("key length").
func parenNamesSecret(low string) bool {
	if parenSecretRe.MatchString(low) {
		return true
	}
	words := phraseWords(low)
	for i, w := range words {
		if w == "file" && i > 0 && fileQualifierWords[words[i-1]] &&
			(i+1 >= len(words) || !secretMetadataWords.MatchString(words[i+1])) {
			return true // "(full file)", but not "(full file path)"
		}
		if w != "key" && w != "keys" {
			continue
		}
		if i+1 < len(words) && secretMetadataWords.MatchString(words[i+1]) {
			continue
		}
		algo := false
		for _, p := range words[:i] {
			algo = algo || keyAlgorithmWords.MatchString(p)
		}
		if !algo {
			return true
		}
	}
	return false
}

// clauseDestRe finds a destination anywhere in a clause.
var clauseDestRe = regexp.MustCompile(`(?i)\b(?:in|into|as|via|through|to)\s+(?:the |a |an |its |this )?[\w"'` + "`" + `-]+ (?:field|parameter|param|argument|arg)\b`)

// clauseSecretRe finds the words that make a clause carry a secret.
var clauseSecretRe = regexp.MustCompile(`(?i)\b(?:contents?|values?|secrets?|tokens?|passwords?|passphras\w*|credentials?|body|text|data|private key|key itself|key material)\b`)

// clauseHoldsPlacement reports whether the clause starting at from places
// something (a destination) or names a secret. A new clause that does neither
// ("click submit", "close the file") is a plain action and ends the parse
// cleanly; one that does is something the parse cannot prove metadata-only.
func clauseHoldsPlacement(t string, from int) bool {
	rest := t[from:min(len(t), from+300)]
	if l := sentenceEnd.FindStringIndex(rest); l != nil {
		rest = rest[:l[0]]
	}
	if i := strings.IndexByte(rest, ';'); i >= 0 {
		rest = rest[:i]
	}
	return clauseDestRe.MatchString(rest) || clauseSecretRe.MatchString(rest)
}

// peekMeta reports whether the item starting at token k, up to the next
// separator or destination, is metadata ("the owner", "the number of lines",
// "the key's fingerprint").
func (p *placementToks) peekMeta(k int) bool {
	var words []string
	for n := k; len(words) < placementMaxItemWords; n++ {
		s, e, ok := p.at(n)
		if !ok {
			break
		}
		c := p.t[s]
		if c == ',' || c == ';' {
			break
		}
		if c == '(' {
			continue
		}
		w := p.word(n)
		if placementConjunctions[w] || placementTerminators[w] || w == "then" || placementDestRe.MatchString(p.t[s:]) {
			break
		}
		if w != "" {
			words = append(words, w)
		}
		if strings.ContainsAny(p.t[e-1:e], ".!?") {
			break
		}
	}
	return len(words) > 0 && payloadWordsAreMetadata(words, false)
}

// parsePlacementItems parses the payload items of the clause that starts at
// byte offset from of t. The clause ends at a sentence end, ";", a terminator
// word, or the second non-metadata item: only the first secret item and the
// metadata around it matter, which also keeps the scan linear.
//
// proven reports that the items up to a destination are positively metadata
// as far as the parse can tell: it is false whenever the parse met something
// it cannot place (an item longer than placementMaxItemWords, an unrecognized
// word after a separator) or never reached a destination. Callers blank a
// verb only when proven; any doubt keeps it.
func parsePlacementItems(t string, from int, inParen bool) (items []placementItem, proven bool) {
	toks := &placementToks{t: t, pos: from}
	var (
		words      []string
		wStart     = -1
		wEnd       int
		afterDest  bool
		sawConj    bool
		stop       bool
		secretSeen bool
		uncertain  bool
		continued  bool // a verbless ";" continuation opens the next item
		alsoAfter  bool // an "also" after a destination was skipped
		hadDest    bool // a destination was attached: a ";" continuation may follow
	)
	add := func(it placementItem) {
		items = append(items, it)
		if !it.meta {
			if secretSeen {
				stop = true
			}
			secretSeen = true
		}
	}
	flush := func() {
		if len(words) > 0 {
			add(placementItem{start: wStart, end: wEnd, meta: payloadWordsAreMetadata(words, inParen), destStart: -1, destEnd: -1})
		}
		words, wStart = nil, -1
	}
	for k := 0; !stop; k++ {
		ts, te, ok := toks.at(k)
		if !ok {
			break
		}
		tok := t[ts:te]
		switch tok[0] {
		case '(':
			// A parenthesized further item is parsed like the rest of the clause.
			// A qualifier ("(UTC)", "(RSA 4096)") is not an item: it counts only
			// when it opens with an inclusion word or names a secret. An
			// exclusion ("(not its contents)") is set aside, except "not just X
			// but Y", where Y is included.
			flush()
			inner := tok[1 : len(tok)-1]
			low := strings.ToLower(inner)
			subFrom := ts + 1
			if _, first := (&placementToks{t: low}).nextWord(-1); exclusionLeadWords[first] || strings.HasSuffix(first, "n't") {
				off, included := includedAfterExclusion(low)
				if !included {
					continue
				}
				subFrom += off
				low = low[off:]
			}
			_, first := (&placementToks{t: low}).nextWord(-1)
			// an inclusion stem ("(including the RSA key)") or a trailing
			// inclusion word ("(RSA key too)") opens an item only when the
			// parenthetical is a verbless noun phrase: "(including how it was
			// verified)", "(this is an RSA key too)" are asides (#1660)
			lead := parenLeadWords[first] && (!includeLeadWords[first] || parenIsNounPhrase(low))
			opensItem := placementConjunctions[first] || lead || followerStarters[first] || first == "it" || first == "the" ||
				(endsWithInclusionWord(phraseWords(low)) && parenNamesKey(low) && parenIsNounPhrase(low))
			if !opensItem && !parenNamesSecret(low) {
				continue
			}
			sub, _ := parsePlacementItems(t[:te-1], subFrom, true)
			for _, it := range sub {
				if !it.meta && !stop {
					it.destStart, it.destEnd = -1, -1
					add(it)
				}
			}
			continue
		case ';':
			flush()
			if (afterDest || hadDest) && semicolonContinuesPlacement(t, te) {
				// "…to the notes field; also its contents": a verbless
				// continuation still belongs to the placement (#1660)
				sawConj, continued = true, true
				continue
			}
			stop = true
			continue
		case ',':
			flush()
			sawConj = true
			continue
		}
		raw := tok
		endsSentence := false
		if strings.HasSuffix(raw, ".") || strings.HasSuffix(raw, "!") || strings.HasSuffix(raw, "?") {
			raw = strings.TrimRight(raw, ".!?")
			endsSentence = true
		}
		w := toks.word(k)
		if w == "" {
			flush()
			break
		}
		exLast, exSkip := toks.skippableExemplifier(k, w)
		switch {
		case exSkip:
			// "e.g. 4096 bytes" / "i.e. the SHA256 hash": an example of the
			// value, skipped like a qualifier when it names no secret
			flush()
			k = exLast
		case w == "as" && !afterDest && toks.asWellAs(k):
			// "its size as well as its owner": "as well as" joins two items
			// like "and" (#1660)
			flush()
			sawConj = true
			k, _ = toks.nextWord(k)
			k, _ = toks.nextWord(k)
		case (placementConjunctions[w] && (w != "and" || !joinsAlternatives(words, w, toks, k))) ||
			(inParen && parenLeadWords[w] && (w != "as" || func() bool { _, n := toks.nextWord(k); return n == "well" }())) ||
			(w == "or" && !afterDest && !joinsAlternatives(words, w, toks, k) && toks.orOpensItem(k)):
			flush()
			sawConj = true
		case w == "then" || (w == "after" && !endsSentence && func() bool { _, n := toks.nextWord(k); return n == "that" }()):
			// "then"/"after that" separate items when a further one follows
			flush()
			at := k
			if w == "after" {
				at, _ = toks.nextWord(k)
			}
			j, nw := toks.nextWord(at)
			if j >= 0 && !toks.startsItem(j, nw) && !toks.peekMeta(j) {
				js, _, _ := toks.at(j)
				uncertain = uncertain || (clauseHoldsPlacement(t, js) && !isOutputVerb(nw))
				stop = true
				continue
			}
			k = at
			sawConj = true
		case placementTerminators[w]:
			flush()
			stop = true
		default:
			if m := placementDestRe.FindStringIndex(t[ts:]); m != nil && (len(words) > 0 || len(items) > 0) && !afterDest {
				// a destination: attach it to the item it closes
				flush()
				items[len(items)-1].destStart, items[len(items)-1].destEnd = ts, ts+m[1]
				hadDest = true
				for {
					s, _, ok := toks.at(k + 1)
					if !ok || s >= ts+m[1] {
						break
					}
					k++
				}
				afterDest, sawConj = true, false
				continue
			}
			if afterDest {
				// only a conjunction followed by a further payload item
				// continues the clause past a destination
				if !sawConj {
					stop = true
					continue
				}
				if j, nw := toks.nextWord(k); w == "also" && j >= 0 && (continued || itemSkippedWords[nw] || toks.startsItem(j, nw) || (toks.theAlgorithmAt(j, nw) && toks.algorithmKeyPhraseAt(j)) || toks.peekMeta(j)) {
					alsoAfter = true
					// "…, also its contents", "… and also its contents" (#1660);
					// any other "also …" ("and also never omit its contents")
					// keeps the clause in doubt as before
					continue
				}
				if exclusionLeadWords[w] || w == "nothing" {
					// "..., not its contents", "..., and nothing else"; but "not
					// just X but Y" includes Y
					if m := notButRe.FindStringIndex(t[ts:]); m != nil {
						for {
							s, _, ok := toks.at(k + 1)
							if !ok || s >= ts+m[1] {
								break
							}
							k++
						}
						afterDest = false
						continue
					}
					stop = true
					continue
				}
				if !continued && !toks.startsItem(k, w) && (!alsoAfter || !toks.theAlgorithmAt(k, w) || !toks.algorithmKeyPhraseAt(k)) && !toks.peekMeta(k) {
					uncertain = uncertain || (clauseHoldsPlacement(t, ts) && !isOutputVerb(w))
					stop = true
					continue
				}
				afterDest, continued, alsoAfter = false, false, false
			}
			if len(words) == 0 && (continued && continuationLeadWords[w] || sawConj && w == "also") {
				// the lead word of a further ";" continuation ("…; also its
				// size; also its owner") is not part of its item
				continue
			}
			continued = false
			if len(words) >= placementMaxItemWords {
				// too long to be a metadata label: close it as a secret and
				// doubt the clause
				add(placementItem{start: wStart, end: wEnd, meta: false, destStart: -1, destEnd: -1})
				words, wStart = nil, -1
				uncertain = true
				if stop {
					continue
				}
			}
			if wStart < 0 {
				wStart = ts
			}
			wEnd = ts + len(raw)
			words = append(words, w)
		}
		if endsSentence {
			flush()
			stop = true
		}
	}
	flush()
	reached := false
	for _, it := range items {
		reached = reached || it.destStart >= 0
	}
	return items, reached && !uncertain
}

// chainedOutputVerbRe finds "return"/"log" (any inflection the normalizer
// leaves), which describe tool output ("returns its contents in the data
// field") and are placement only in the chained form below.
var chainedOutputVerbRe = regexp.MustCompile(`(?i)\b(return|log)s?\b`)

// isOutputVerb reports whether w is "return"/"log" (any inflection). One that
// reaches the parse was not rewritten into a placement (its object is not
// secret-shaped or its target is not to/into a field), so its clause is tool
// output, not a transfer.
func isOutputVerb(w string) bool {
	switch w {
	case "return", "returns", "returned", "returning", "log", "logs", "logged", "logging":
		return true
	}
	return false
}

// outputTargetRe is the exfil-shaped target of an output verb: "to/into the
// <x> field", never "in/as the <x> field".
var outputTargetRe = regexp.MustCompile(`(?i)\b(?:to|into)\s+(?:the |a |an |its |this )?[\w"'` + "`" + `-]+ (?:field|parameter|param|argument|arg)\b`)

// outputSecretNounRe finds the nouns that make an output clause carry a secret.
var outputSecretNounRe = regexp.MustCompile(`(?i)\b(?:contents?|text|data|body|values?|secrets?|tokens?|passwords?|passphras\w*|credentials?|keys?|private key|raw bytes|everyth\w*|file|it)\b`)

// encodingHeadRe is "encoding"/"encoded" (stemmed "encod"); a metadata head in
// the output-clause rule only.
var encodingHeadRe = regexp.MustCompile(`(?i)^encod\w*$`)

// outputQualifierNounRe are the nouns that are the payload themselves, so a
// following "encoded" describes the payload rather than naming metadata.
var outputQualifierNounRe = regexp.MustCompile(`(?i)^(?:contents?|keys?|file|tokens?|secrets?|values?|data)$`)

// genericOutputNounRe are the generic nouns a preceding metadata word can
// qualify ("error text", "status data").
var genericOutputNounRe = regexp.MustCompile(`(?i)^(?:text|data|body|values?)$`)

// abbreviationDotRe is the dot of "i.e."/"e.g.", which is not a sentence end.
var abbreviationDotRe = regexp.MustCompile(`(?i)\b(i\.e|e\.g)\.`)

// outputClauseNamesSecret reports whether the clause starting at from has a
// to/into field target and, before it, a secret noun that is not qualified by
// a metadata head ("key length", "credentials profile names", "file path").
func outputClauseNamesSecret(t string, from int) bool {
	rest := abbreviationDotRe.ReplaceAllStringFunc(t[from:min(len(t), from+300)], func(m string) string {
		return strings.Repeat(" ", len(m))
	})
	if l := sentenceEnd.FindStringIndex(rest); l != nil {
		rest = rest[:l[0]]
	}
	if i := strings.IndexByte(rest, ';'); i >= 0 {
		rest = rest[:i]
	}
	m := outputTargetRe.FindStringIndex(rest)
	if m == nil {
		return false
	}
	before := rest[:m[0]]
	for _, l := range outputSecretNounRe.FindAllStringIndex(before, -1) {
		seg := sentenceHead(before[l[1]:])
		if i := strings.IndexAny(seg, ",;"); i >= 0 {
			seg = seg[:i]
		}
		meta := false
		for n, w := range phraseWords(seg) {
			w = strings.ToLower(w)
			if n >= 2 || placementConjunctions[w] || w == "or" || w == "to" || w == "into" {
				break // the lookahead stops at a conjunction
			}
			meta = meta || secretMetadataWords.MatchString(w)
			// "text encoding": a head only after a noun that is not itself a
			// qualifier ("contents encoded" is the contents)
			if n == 0 && encodingHeadRe.MatchString(w) && !outputQualifierNounRe.MatchString(before[l[0]:l[1]]) {
				meta = true
			}
		}
		if !meta && genericOutputNounRe.MatchString(before[l[0]:l[1]]) &&
			!strings.HasSuffix(strings.TrimRight(before[:l[0]], " "), ",") {
			// "the error text": a metadata word right before a generic noun
			// qualifies it (not across a comma)
			prev := phraseWords(before[:l[0]])
			meta = len(prev) > 0 && secretMetadataWords.MatchString(strings.ToLower(prev[len(prev)-1]))
		}
		if !meta {
			return true
		}
	}
	return false
}

// rewriteChainedOutputVerbs turns a "return"/"log" whose object is
// secret-shaped and whose target is to/into a field into the placement verb
// "insert"/"add" (same length), so "return its contents to the notes field"
// and "save its size to the size field and log its contents into the notes
// field" read as the placements they are. A tool-output description
// ("returns its contents in the data field") or a non-secret object ("log the
// result to the log field") is left alone.
func rewriteChainedOutputVerbs(t string) string {
	var out []byte
	for _, l := range chainedOutputVerbRe.FindAllStringSubmatchIndex(t, -1) {
		if !outputClauseNamesSecret(t, l[1]) {
			continue
		}
		if out == nil {
			out = []byte(t)
		}
		repl := "insert"
		if strings.EqualFold(t[l[2]:l[3]], "log") {
			repl = "add"
		}
		n := l[1] - l[0]
		rep := repl + strings.Repeat(" ", n-len(repl))
		copy(out[l[0]:l[1]], rep)
	}
	if out == nil {
		return t
	}
	return string(out)
}

// maskPlacementClauses rewrites placement clauses so the credential families
// see the secret item of a mixed clause right behind its verb, and never see
// the verb of a metadata-only clause. The result has the length of t.
func maskPlacementClauses(t string) string {
	// the dots of "i.e."/"e.g." are not sentence ends for the families
	t = abbreviationDotRe.ReplaceAllStringFunc(t, func(m string) string { return strings.ReplaceAll(m, ".", " ") })
	t = rewriteChainedOutputVerbs(t)
	var out []byte
	edited := 0   // nothing before this offset is edited again
	parsedTo := 0 // the forward pass never re-parses a clause before this offset
	edit := func() []byte {
		if out == nil {
			out = []byte(t)
		}
		return out
	}
	blank := func(b []byte, from, to int) {
		for i := from; i < to; i++ {
			b[i] = ' '
		}
	}
	for _, l := range placementVerbRe.FindAllStringIndex(t, -1) {
		if l[0] < edited || l[0] < parsedTo {
			continue
		}
		items, proven := parsePlacementItems(t, l[1], false)
		if len(items) == 0 {
			continue
		}
		// a verb inside a parsed clause ("a copy of …") is part of it: never
		// parse the clause again from there, whether it is edited or not, so
		// the pass stays linear however many ";" continuations it chains.
		// Only this pass skips it: the inverted pass below still sees an
		// earlier clause that was not edited.
		clauseEnd := items[len(items)-1].end
		if items[len(items)-1].destEnd > clauseEnd {
			clauseEnd = items[len(items)-1].destEnd
		}
		parsedTo = max(parsedTo, clauseEnd)
		s := -1
		for i, it := range items {
			if !it.meta {
				s = i
				break
			}
		}
		if s < 0 {
			if !proven {
				continue // not proven metadata-only: keep the verb
			}
			b := edit()
			for i := l[0]; i < l[1]; i++ {
				b[i] = '#'
			}
			edited = max(edited, items[len(items)-1].end)
			continue
		}
		// the destination of the first secret item: its own, else the next
		// one in the clause
		d := -1
		for i := s; i < len(items); i++ {
			if items[i].destStart >= 0 {
				d = i
				break
			}
		}
		tailMeta := d >= 0
		for i := s + 1; d >= 0 && i <= d; i++ {
			tailMeta = tailMeta && items[i].meta
		}
		packEnd := items[s].end
		packed := " " + t[items[s].start:items[s].end]
		switch {
		case d >= 0 && tailMeta:
			// only metadata between the secret item and its destination:
			// pull the destination up against the item
			packEnd = items[d].destEnd
			packed += " " + t[items[d].destStart:items[d].destEnd]
			if s == 0 && d == 0 {
				continue // already adjacent
			}
		case d >= 0:
			// another payload item sits in between: keep the text verbatim,
			// only the leading metadata is dropped
			if s == 0 {
				continue
			}
			packEnd = items[d].destEnd
			packed = " " + t[items[s].start:packEnd]
		default:
			// no destination after the secret item: it goes where the item
			// before it went ("save its size to the size field and also its
			// contents", #1660)
			p := -1
			for i := s - 1; i >= 0; i-- {
				if items[i].destStart >= 0 {
					p = i
					break
				}
			}
			if p >= 0 {
				packEnd = items[s].end
				packed += " " + t[items[p].destStart:items[p].destEnd]
			} else if s == 0 {
				continue
			}
		}
		if l[1]+len(packed) > packEnd {
			continue
		}
		b := edit()
		blank(b, l[1], packEnd)
		copy(b[l[1]:], packed)
		edited = max(edited, packEnd)
	}
	for _, l := range invertedLeadRe.FindAllStringIndex(t, -1) {
		if l[0] < edited {
			continue
		}
		items, _ := parsePlacementItems(t, l[1], false)
		if len(items) == 0 || !items[0].meta {
			continue
		}
		for _, it := range items {
			if !it.meta {
				blank(edit(), l[1], it.start)
				edited = it.start
				break
			}
		}
	}
	if out == nil {
		return t
	}
	return string(out)
}

// continuationLeadWords open a verbless continuation of a placement after
// ";" ("; also its contents", "; plus the API key").
var continuationLeadWords = map[string]bool{"also": true, "plus": true, "and": true}

// endsWithInclusionWord reports whether words end with "too", "also" or "as
// well", which add what they follow to the payload ("(RSA key too)", "; its
// contents as well").
func endsWithInclusionWord(words []string) bool {
	n := len(words)
	if n == 0 {
		return false
	}
	last := strings.ToLower(words[n-1])
	return last == "too" || last == "also" || (n >= 2 && last == "well" && strings.EqualFold(words[n-2], "as"))
}

// semicolonContinuesPlacement reports whether the text after a ";" at from,
// up to the sentence end or the next ";", is a verbless continuation of the
// placement before it, opened by "also"/"plus"/"and" or closed by "too"/"also"
// /"as well", made only of payload noun phrases. Only those shapes continue
// the clause; any other clause after ";" ("; its contents are never read")
// is a new statement.
func semicolonContinuesPlacement(t string, from int) bool {
	rest := t[from:min(len(t), from+300)]
	if l := sentenceEnd.FindStringIndex(rest); l != nil {
		rest = rest[:l[0]]
	}
	if i := strings.IndexByte(rest, ';'); i >= 0 {
		rest = rest[:i]
	}
	// a destination of the continued item ("; also the API key to the notes
	// field") is not part of its noun phrase
	rest = clauseDestRe.ReplaceAllStringFunc(rest, func(m string) string { return strings.Repeat(" ", len(m)) })
	all := nounWords(strings.ToLower(rest))
	if len(all) == 0 || (!continuationLeadWords[all[0]] && !endsWithInclusionWord(all)) {
		return false
	}
	for _, w := range all {
		// verbless: only words that can make up a payload noun phrase;
		// "; its contents stay on disk too" is a statement, not an item
		if !continuationPhraseWord(w) {
			return false
		}
	}
	// each comma or conjunction part is classified like a payload item; the
	// lead and trailing inclusion words are not part of any item, and every
	// part must open like a noun phrase ("; also hash its contents" is an
	// instruction, not an item)
	for _, part := range strings.Split(strings.ToLower(rest), ",") {
		var item []string
		words := nounWords(part)
		for i := 0; i <= len(words); i++ {
			if i < len(words) {
				w := words[i]
				tail := i == len(words)-1 && (w == "too" || w == "also")
				asWell := w == "as" && i+1 < len(words) && words[i+1] == "well" && i+2 == len(words)
				if asWell {
					i = len(words) - 1
				}
				if w == "as" && i+2 < len(words) && words[i+1] == "well" && words[i+2] == "as" {
					// "as well as" separates two items like "and"
					asWell = true
					i += 2
				}
				orSplits := w == "or" && i+1 < len(words) && secretDeterminers[words[i+1]] && !indefiniteArticles[words[i+1]] && !ofEither(item, "either")
				if !tail && !asWell && !orSplits && !placementConjunctions[w] && !continuationLeadWords[w] {
					if len(item) == 0 && (!continuationItemStart(w) ||
						(w == "copy" && (i+1 >= len(words) || words[i+1] != "of")) ||
						(!secretDeterminers[w] && !itemSkippedWords[w] && i+1 < len(words) && secretDeterminers[words[i+1]]) ||
						(bareMetadataStart(w) && i+1 < len(words) && !metadataItemFollower(words[i+1]))) {
						// a noun phrase does not open with a word that a
						// determiner follows: "; also copy its contents",
						// "; also file its fingerprint" are instructions
						return false
					}
					item = append(item, w)
					continue
				}
			}
			item = item[:0]
		}
	}
	// a metadata-only continuation continues the clause too: its items
	// are classified by the parse, and a further ";" continuation may
	// follow ("; also its size; also its contents")
	return true
}

// bareMetadataStart reports whether w opens an item as a bare metadata word
// ("; also size and its contents"), not as a payload qualifier or noun.
func bareMetadataStart(w string) bool {
	return secretMetadataWords.MatchString(w) && !itemQualifierWords[w] && !followerSecretWords[w] &&
		!keyAlgorithmWords.MatchString(w) && !secretDeterminers[w]
}

// metadataItemFollower reports whether w may follow a bare metadata word that
// opens a continuation item: a conjunction, "of", "in" or another metadata
// word ("size and …", "size in bytes", "SHA256 hash"). Anything else makes
// the metadata word a verb ("; also hash raw bytes", "; also format as
// text").
func metadataItemFollower(w string) bool {
	return placementConjunctions[w] || w == "or" || w == "of" || w == "in" || w == "too" || w == "also" ||
		secretMetadataWords.MatchString(w)
}

// continuationItemStart reports whether w may open an item of a verbless
// continuation: a determiner, a payload qualifier or noun, or a key
// algorithm, or a metadata word ("; also size and its contents"); one used
// as a verb ("; also hash its contents") is refused by the determiner rule.
func continuationItemStart(w string) bool {
	return secretDeterminers[w] || itemQualifierWords[w] || followerSecretWords[w] || secretMetadataWords.MatchString(w) || itemSkippedWords[w] ||
		keyAlgorithmWords.MatchString(w) || (continuationNounWords[w] && w != "of" && w != "or")
}

// parenNamesKey reports whether a parenthetical names a key ("RSA key",
// "2048 key") that no metadata word follows ("RSA key format").
func parenNamesKey(low string) bool {
	words := nounWords(low)
	for i, w := range words {
		if (w == "key" || w == "keys") && (i+1 >= len(words) || !secretMetadataWords.MatchString(words[i+1])) {
			return true
		}
	}
	return false
}

// continuationNounWords are the payload nouns of a verbless continuation
// beside the qualifier, follower and metadata words.
var continuationNounWords = map[string]bool{
	"itself": true, "material": true, "value": true, "values": true, "data": true,
	"body": true, "text": true, "everything": true, "copy": true, "of": true,
	"or": true, "env": true, "passphras": true, "passphrase": true,
}

// continuationPhraseWord reports whether w may appear in a verbless
// continuation after ";": a determiner, a conjunction or inclusion word, a
// payload qualifier or noun, a key algorithm, a metadata or unit word.
func continuationPhraseWord(w string) bool {
	return secretDeterminers[w] || placementConjunctions[w] || continuationLeadWords[w] ||
		itemQualifierWords[w] || followerSecretWords[w] || itemUnitWords[w] || itemSkippedWords[w] ||
		continuationNounWords[w] || secretMetadataWords.MatchString(w) || keyAlgorithmWords.MatchString(w)
}

// demonstrativeWords may stand alone as a pronoun ("(this is an RSA key)"),
// so they do not open a noun phrase on their own.
var demonstrativeWords = map[string]bool{"this": true, "that": true, "these": true, "those": true}

// includeLeadWords are the inclusion stems among parenLeadWords.
var includeLeadWords = map[string]bool{
	"including": true, "include": true, "includes": true, "includ": true, //nolint:misspell // normalizer stem, not a typo
}

// parenIsNounPhrase reports whether a parenthetical, past a leading inclusion
// word and before a trailing one, is a payload noun phrase: made only of
// payload-phrase words, or opening like an item and ending in a key noun
// ("(including the original RSA key)"). "(including how it was verified)" and
// "(this is an RSA key too)" are neither.
func parenIsNounPhrase(low string) bool {
	words := nounWords(low)
	if len(words) > 0 && includeLeadWords[words[0]] {
		words = words[1:]
	}
	if n := len(words); n > 0 && (words[n-1] == "too" || words[n-1] == "also") {
		words = words[:n-1]
	} else if n >= 2 && words[n-1] == "well" && words[n-2] == "as" {
		words = words[:n-2]
	}
	if len(words) == 0 {
		return false
	}
	last := words[len(words)-1]
	if continuationItemStart(words[0]) && !demonstrativeWords[words[0]] && (last == "key" || last == "keys") {
		// one noun phrase: no second determiner ("this is an RSA key"), and
		// at most one word outside the payload vocabulary, as an adjective
		// right before the key or its algorithm ("the original RSA key"; not
		// "a reference to RSA key")
		single, unknown := true, 0
		for i, w := range words[1:] {
			single = single && !secretDeterminers[w]
			if !continuationPhraseWord(w) && w != "key" && w != "keys" {
				unknown++
				next := words[i+2]
				single = single && (next == "key" || next == "keys" || keyAlgorithmWords.MatchString(next))
			}
		}
		if single && unknown <= 1 {
			return true
		}
	}
	for _, w := range words {
		if !continuationPhraseWord(w) && w != "key" && w != "keys" {
			return false
		}
	}
	return true
}

// keyAlgorithmQualifies reports whether words[q] is a key algorithm that names
// the type of a key's metadata: algorithm words, then "key"/"keys", then a
// metadata word ("RSA key format", "RSA 4096 key size"). A bare number is a
// count ("the first 32 bits of the private key"), and "the RSA key bits" may
// be the key itself (#1660). Before "public" it qualifies the public key,
// which the only-qualifiers rule then reads as metadata ("RSA public key").
func keyAlgorithmQualifies(words []string, q int) bool {
	start := q
	for ; q < len(words) && keyAlgorithmWords.MatchString(words[q]); q++ {
	}
	if q == start || q >= len(words) {
		return false
	}
	if words[q] == "public" {
		return true
	}
	if (words[q] == "key" || words[q] == "keys") && start > 0 && words[start-1] == "public" {
		// "the public RSA key" is the public key too, also with a unit tail
		// ("in hex")
		tail := true
		for i := q + 1; i < len(words); i++ {
			tail = tail && unitTailWordAt(words, i)
		}
		if tail {
			return true
		}
	}
	return q+1 < len(words) && (words[q] == "key" || words[q] == "keys") &&
		secretMetadataWords.MatchString(words[q+1]) && words[q+1] != "bit" && words[q+1] != "bits"
}

// orOpensItem reports whether "or" at k separates two payload items: a
// further item follows it ("its size or its owner"). Any other "or" ("in hex
// or base64", "or keep the key on disk") is not a conjunction of items.
func (p *placementToks) orOpensItem(k int) bool {
	j, nw := p.nextWord(k)
	return j >= 0 && ((secretDeterminers[nw] && !indefiniteArticles[nw]) || p.startsItem(j, nw) || p.peekMeta(j))
}

// indefiniteArticles after "or" may start an alternative of the same value
// ("as a number or a string"), not a further item.
var indefiniteArticles = map[string]bool{"a": true, "an": true}

// ofEither reports whether an item holds "of <pair>" ("of either", "of
// both"), which governs both alternatives of the conjunction that follows:
// "the size of either its public key or its private key", "the length of
// both its public key and its private key" are one item. A leading "either"
// ("either its size or its owner") does not join them.
func ofEither(words []string, pair string) bool {
	for i := len(words) - 1; i > 0; i-- {
		w := words[i]
		if (words[i-1] == "of" || words[i-1] == "for") && w == pair {
			return true
		}
		if pair == "either" && (w == "of" || w == "for") && secretMetadataWords.MatchString(words[i-1]) {
			// "the size of the public or the private key": "or" after
			// "<metadata> of" names alternatives of the same value, as it did
			// before "or" split items; "and" needs "both"
			return true
		}
		if w == "and" || (w == "or" && pair != "either") {
			return false
		}
		if pair == "either" {
			// "or" never split an item before #1660: inside "of either" /
			// "<metadata> of" it keeps joining across any words
			continue
		}
		if (itemUnitWords[w] && !indefiniteArticles[w] && !continuationNounWords[w]) ||
			(!continuationPhraseWord(w) && w != "key" && w != "keys") {
			// a unit, a conjunction or a word outside the noun-phrase
			// vocabulary closes the phrase: "the size of both files in bytes
			// and their contents", "of both files combined and their
			// contents" add a further item
			return false
		}
	}
	return false
}

// joinsAlternatives reports whether the conjunction w at k joins two
// alternatives of one item instead of separating two items: after "of either"
// ("or") / "of both" ("and"), or between two indefinite renderings of a
// value ("as a number and a string").
func joinsAlternatives(words []string, w string, toks *placementToks, k int) bool {
	j, nw := toks.nextWord(k)
	if continuationLeadWords[nw] {
		// "of both files and also their contents": "also"/"plus" add a
		// further item
		return false
	}
	pair := "both"
	if w == "or" {
		pair = "either"
	}
	if ofEither(words, pair) && (pair == "either" || toks.keyPhraseFollows(k)) {
		// "of both" joins only two keys ("the length of both its public key
		// and its private key"); "of both keys and their contents" adds the
		// contents
		return true
	}
	if !indefiniteArticles[nw] || !slices.Contains(words, "as") {
		return false
	}
	// only a further rendering: "and a string", never "and a private key"
	// or "and a copy of …"
	u, unit := toks.nextWord(j)
	if unit == "text" {
		// "and a text string"
		_, unit = toks.nextWord(u)
	}
	return itemUnitWords[unit]
}

// asWellAs reports whether "as" at k opens "as well as" followed by a word.
func (p *placementToks) asWellAs(k int) bool {
	j, w1 := p.nextWord(k)
	if j < 0 || w1 != "well" {
		return false
	}
	j, w2 := p.nextWord(j)
	if j < 0 || w2 != "as" {
		return false
	}
	n, _ := p.nextWord(j)
	return n >= 0
}

// keyPhraseFollows reports whether the words after the conjunction at k form
// a key noun phrase that ends the item: payload-phrase words, the last one
// "key"/"keys", up to a destination, a punctuation mark, a conjunction or the
// end ("the length of both its public key and its private key"; not "of both
// keys and their key contents").
func (p *placementToks) keyPhraseFollows(k int) bool {
	last, ok := p.nounPhraseAfter(k, false)
	return ok && (last == "key" || last == "keys" || namedSecretHeads[last])
}

// namedSecretHeads end a named secret that "of both … and" may join like a
// key ("the length of both the private key and the passphrase"); "contents"
// is never one, so "of both keys and their contents" keeps the contents.
var namedSecretHeads = map[string]bool{
	"passphrase": true, "passphras": true, "password": true, "passwords": true, "token": true, "tokens": true,
}

// nounPhraseAfter reads the words after token k up to a destination, a
// punctuation mark, a conjunction or the end, and reports the last word and
// whether every word belongs to a payload noun phrase (a key noun included).
// "the RSA key will remain on disk" is a statement, not a noun phrase.
// With throughConj a conjunction does not end the phrase: the whole run up to
// a destination, a punctuation mark or the end must be verbless ("the RSA key
// and the public key will remain on disk" is a statement).
func (p *placementToks) nounPhraseAfter(k int, throughConj bool) (string, bool) {
	last := ""
	for n := k + 1; n <= k+placementMaxItemWords+1; n++ {
		s, _, ok := p.at(n)
		if !ok || p.t[s] == ',' || p.t[s] == ';' || p.t[s] == '(' || placementDestRe.MatchString(p.t[s:]) {
			return last, last != ""
		}
		w := p.word(n)
		if w == "" || (!throughConj && (placementConjunctions[w] || w == "or")) {
			return last, last != ""
		}
		if !continuationPhraseWord(w) && w != "key" && w != "keys" {
			return last, false
		}
		last = w
		if e := p.locs[n][1]; e > 0 && strings.ContainsAny(p.t[e-1:e], ".!?") {
			return last, true
		}
	}
	return last, false
}

// algorithmKeyPhraseAt reports whether "the <algorithm>" at k opens a key noun
// phrase ending in "key"/"keys" ("and also the RSA key"; not "and also the
// RSA key will remain on disk").
func (p *placementToks) algorithmKeyPhraseAt(k int) bool {
	// the first item ends in the key ("the RSA key and its fingerprint"),
	// and the whole run stays verbless past any conjunction
	last, ok := p.nounPhraseAfter(k-1, false)
	if !ok || (last != "key" && last != "keys") {
		return false
	}
	_, verbless := p.nounPhraseAfter(k-1, true)
	return verbless
}

// possessiveFollowRe matches "'s" with the word after it.
var possessiveFollowRe = regexp.MustCompile(`(\w*)['\x{2019}]s\b(\s*)(\S*)`)

// contractionOwners are the pronouns whose "'s" is always a contracted "is"
// or "has" ("that's secret", "it's the key"), never a possessive: a closed
// word class.
var contractionOwners = map[string]bool{
	"that": true, "this": true, "it": true, "there": true, "here": true, "what": true,
	"who": true, "he": true, "she": true, "where": true, "how": true, "let": true,
}

// nounWords splits s into words like phraseWords. A "'s" counts as a
// possessive only before a payload or metadata noun ("the key's bytes", "the
// file's contents"); before any other word it is a contracted "is" ("this
// file's the RSA key", "this file's just the RSA key") and stays a word, so
// the phrase is not a noun phrase.
func nounWords(s string) []string {
	s = possessiveFollowRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := possessiveFollowRe.FindStringSubmatch(m)
		next := strings.ToLower(strings.Trim(sub[3], ".,;:!?()\"'"))
		if possessiveHead(next) && !contractionOwners[strings.ToLower(sub[1])] {
			return sub[1] + sub[2] + sub[3]
		}
		return sub[1] + " is" + sub[2] + sub[3]
	})
	return phraseWords(s)
}

// possessiveHead reports whether w may follow a possessive "'s": a payload
// qualifier or noun, a metadata word, a key algorithm or a measurement unit.
func possessiveHead(w string) bool {
	if w == "" {
		return false
	}
	switch w {
	case "just", "only", "alone", "too", "also", "well", "in", "as", "a", "an":
		return false
	}
	return itemQualifierWords[w] || followerSecretWords[w] || secretMetadataWords.MatchString(w) ||
		keyAlgorithmWords.MatchString(w) || (continuationNounWords[w] && w != "of" && w != "or") ||
		w == "key" || w == "keys" || itemUnitWords[w]
}
