package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/hujson"
)

// ConfigSchemaURL is the JSON Schema a new config file names in "$schema", so
// editors offer completion and validation for it. The schema is generated from
// the Config type (see schema/mcp_config.schema.json and TestConfigSchemaUpToDate).
const ConfigSchemaURL = "https://raw.githubusercontent.com/smart-mcp-proxy/mcpproxy-go/main/schema/mcp_config.schema.json"

// errConfigNotPatchable means the file on disk cannot be edited in place (it
// does not parse, or it is not one JSON object); the caller writes it whole.
var errConfigNotPatchable = errors.New("config file cannot be patched in place")

// renderConfigFile returns the bytes a save writes when the config file holds
// current (empty: no file yet) and the config being saved marshals to next.
//
// Like VS Code's settings.json, the file holds what the user chose, not every
// setting: a setting the file does not hold is written only when its value
// differs from the default, and a setting the file holds stays in it, even at
// its default value. The file is edited in place: only settings whose value
// changed are touched, so comments, key order and layout survive the save. A
// new file starts with "$schema".
func renderConfigFile(current, next []byte, serverRenames map[string]string) ([]byte, error) {
	nextDoc, err := hujson.Parse(next)
	if err != nil {
		return nil, fmt.Errorf("failed to parse marshaled config: %w", err)
	}
	nextDoc.Minimize() // values are compared byte for byte
	defaults, err := marshalDoc(DefaultConfig())
	if err != nil {
		return nil, err
	}

	var raw, base hujson.Value
	if len(bytes.TrimSpace(current)) == 0 {
		raw, _ = hujson.Parse([]byte(`{` + "\n" + `  "$schema": ` + strconv.Quote(ConfigSchemaURL) + "\n}\n"))
		base, _ = hujson.Parse([]byte(`{}`))
	} else {
		raw, err = hujson.Parse(current)
		if err != nil || raw.Value.Kind() != '{' {
			return nil, errConfigNotPatchable
		}
		onDisk := DefaultConfig()
		if err := loadConfigBytes(current, onDisk); err != nil {
			return nil, errConfigNotPatchable
		}
		if base, err = marshalDoc(onDisk); err != nil {
			return nil, err
		}
	}
	spellings := canonicalizeSpellings(&raw, serverRenames)

	// The loader fills an unset (or empty) data_dir with ~/.mcpproxy; writing that back
	// would pin a machine-specific path into a file that never named one.
	if d := raw.Find("/data_dir"); d == nil || d.Value.Kind() == '"' && d.Value.(hujson.Literal).String() == "" {
		if v := nextDoc.Find("/data_dir"); v != nil && v.Value.Kind() == '"' &&
			v.Value.(hujson.Literal).String() == defaultDataDirPath() {
			v.Value = hujson.String("")
		}
	}

	pruneDefaults(&nextDoc, &defaults, &raw)
	pruneDefaults(&base, &defaults, &raw)
	// Likewise the loader stamps a server the file gives no "created" with
	// the time of the load; that stamp is not the user's either.
	onFile := namedServerObjects(&raw)
	for _, name := range serversWithoutCreated(&raw) {
		dropCreated(&base, name)
		// A new name the file already uses is another server's entry; the
		// editor ignores such a rename too (syncByName).
		if renamed := serverRenames[name]; renamed != "" && onFile[renamed] == nil {
			name = renamed
		}
		dropCreated(&nextDoc, name)
	}

	e := &docEditor{doc: &raw, unit: indentUnit(&raw), serverRenames: serverRenames}
	if err := e.sync("", 0, &base, &nextDoc); err != nil {
		return nil, err
	}
	restoreSpellings(&raw, spellings)
	return matchLineEndings(current, raw.Pack()), nil
}

// canonicalizeSpellings renames every key of the file that the decoder
// matches to a field under another spelling (it ignores case: "TOOLS_LIMIT"
// fills tools_limit) to that field's JSON name, including in named server
// entries, so the file's keys line up with the marshaled config's and a
// save edits the member the file has instead of appending a second one. A key
// is left alone when another key of its object maps to the same field. It
// returns the original key of each renamed member, as the file writes it
// (escapes included), by canonical path, for restoreSpellings. A server the
// save renames (serverRenames, old name to new) has its keys recorded under
// its new name, where restoreSpellings finds it.
func canonicalizeSpellings(doc *hujson.Value, serverRenames map[string]string) map[string]hujson.Literal {
	spellings := map[string]hujson.Literal{}
	var walk func(obj *hujson.Object, prefix string, t reflect.Type)
	walk = func(obj *hujson.Object, prefix string, t reflect.Type) {
		count := map[string]int{}
		for i := range obj.Members {
			name, _ := canonicalMember(t, memberName(obj.Members[i]), prefix == "")
			count[name]++
		}
		for i := range obj.Members {
			m := &obj.Members[i]
			written := memberName(*m)
			name, ft := canonicalMember(t, written, prefix == "")
			if count[name] > 1 {
				continue // a repeated key: left for the rewrite fallback
			}
			p := prefix + name
			if name != written && !keepsSpelling(t, name) {
				spellings[p] = m.Name.Value.(hujson.Literal)
				m.Name.Value = hujson.String(name)
			}
			// Only a struct's members are field names: a map's keys (and an
			// unknown object's) are the user's, never renamed, so the walk
			// stops there instead of copying the path at every depth.
			if child := asObject(&m.Value); child != nil && ft != nil {
				walk(child, p+"\x00", ft)
			}
		}
	}
	if obj := asObject(doc); obj != nil {
		walk(obj, "", reflect.TypeOf(Config{}))
		servers := namedServerObjects(doc)
		for name, server := range servers {
			if to := serverRenames[name]; to != "" && servers[to] == nil {
				name = to
			}
			walk(server, serverSpellingPrefix(name), reflect.TypeOf(ServerConfig{}))
		}
	}
	return spellings
}

// restoreSpellings gives the keys canonicalizeSpellings renamed their
// original spelling back, so a save changes only values.
func restoreSpellings(doc *hujson.Value, spellings map[string]hujson.Literal) {
	if len(spellings) == 0 {
		return
	}
	var walk func(obj *hujson.Object, prefix string)
	walk = func(obj *hujson.Object, prefix string) {
		for i := range obj.Members {
			m := &obj.Members[i]
			p := prefix + memberName(*m)
			if written, ok := spellings[p]; ok {
				m.Name.Value = written
			}
			if child := asObject(&m.Value); child != nil {
				walk(child, p+"\x00")
			}
		}
	}
	if obj := asObject(doc); obj != nil {
		for name, server := range namedServerObjects(doc) {
			walk(server, serverSpellingPrefix(name))
		}
		walk(obj, "")
	}
}

// keepsSpelling reports whether a field's key is left as the file spells it.
// A server's "quarantined" is: the loader takes only that exact spelling as
// the operator's statement (ServerConfig.UnmarshalJSON), so a save that
// changes it writes a "quarantined" key next to the other spelling rather than
// renaming it, which would make the patched file read back differently.
func keepsSpelling(t reflect.Type, name string) bool {
	return t == reflect.TypeOf(ServerConfig{}) && name == "quarantined"
}

func serverSpellingPrefix(name string) string {
	return "mcpServers\x00" + strconv.Quote(name) + "\x00"
}

func namedServerObjects(doc *hujson.Value) map[string]*hujson.Object {
	servers := asArray(doc.Find("/mcpServers"))
	if servers == nil {
		return nil
	}
	out := make(map[string]*hujson.Object, len(servers.Elements))
	for i := range servers.Elements {
		obj := asObject(&servers.Elements[i])
		if obj == nil {
			continue
		}
		for _, member := range obj.Members {
			key := memberName(member)
			if !strings.EqualFold(key, "name") {
				continue
			}
			if name, ok := stringMember(obj, key); ok {
				if _, duplicate := out[name]; duplicate {
					out[name] = nil
				} else {
					out[name] = obj
				}
			}
			break
		}
	}
	for name, obj := range out {
		if obj == nil {
			delete(out, name)
		}
	}
	return out
}

// serversWithoutCreated names the servers the file lists without a "created"
// stamp: none, or the zero time, which the loader replaces just the same.
func serversWithoutCreated(raw *hujson.Value) []string {
	var names []string
	if arr := asArray(raw.Find("/mcpServers")); arr != nil {
		for i := range arr.Elements {
			obj := asObject(&arr.Elements[i])
			if name, ok := stringMember(obj, "name"); ok && !holdsCreatedStamp(obj) {
				names = append(names, name)
			}
		}
	}
	return names
}

// holdsCreatedStamp reports whether a server entry holds a "created" the
// loader keeps: a non-zero time.
func holdsCreatedStamp(obj *hujson.Object) bool {
	v := findMember(obj, "created")
	if v == nil {
		return false
	}
	var created time.Time
	return json.Unmarshal(packTrimmed(v), &created) != nil || !created.IsZero()
}

// dropCreated removes "created" from the server named name in doc.
func dropCreated(doc *hujson.Value, name string) {
	arr := asArray(doc.Find("/mcpServers"))
	if arr == nil {
		return
	}
	for i := range arr.Elements {
		obj := asObject(&arr.Elements[i])
		if n, ok := stringMember(obj, "name"); !ok || n != name {
			continue
		}
		kept := obj.Members[:0]
		for _, m := range obj.Members {
			if memberName(m) != "created" {
				kept = append(kept, m)
			}
		}
		obj.Members = kept
	}
}

func stringMember(obj *hujson.Object, name string) (string, bool) {
	v := findMember(obj, name)
	if v == nil {
		return "", false
	}
	lit, ok := v.Value.(hujson.Literal)
	if !ok || lit.Kind() != '"' {
		return "", false
	}
	return lit.String(), true
}

// matchLineEndings gives out the CRLF line endings of a file that uses them
// throughout, so lines a save inserts match the rest.
func matchLineEndings(current, out []byte) []byte {
	crlf := bytes.Count(current, []byte{'\r', '\n'})
	if crlf == 0 || crlf != bytes.Count(current, []byte{'\n'}) {
		return out
	}
	out = bytes.ReplaceAll(out, []byte{'\r', '\n'}, []byte{'\n'})
	return bytes.ReplaceAll(out, []byte{'\n'}, []byte{'\r', '\n'})
}

func canonicalConfig(data []byte) ([]byte, error) {
	cfg := DefaultConfig()
	if err := loadConfigBytes(data, cfg); err != nil {
		return nil, err
	}
	for _, s := range cfg.Servers {
		if s != nil {
			s.Created = time.Time{}
		}
	}
	if cfg.DataDir == defaultDataDirPath() {
		cfg.DataDir = "" // what the loader fills an unset data_dir with
	}
	return json.Marshal(cfg)
}

// FileHoldsConfig reports whether the file bytes disk load to the config that
// marshals to cfgJSON (server created stamps aside: the loader fills a missing
// one with the time of the load). Saves use it to check a patched file, and
// the config watcher to recognise its own saves.
func FileHoldsConfig(disk, cfgJSON []byte) bool {
	ca, errA := canonicalConfig(disk)
	cb, errB := canonicalConfig(cfgJSON)
	return errA == nil && errB == nil && bytes.Equal(ca, cb)
}

func defaultDataDirPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, DefaultDataDir)
}

func marshalDoc(v any) (hujson.Value, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return hujson.Value{}, fmt.Errorf("failed to marshal config: %w", err)
	}
	return hujson.Parse(b)
}

// pruneDefaults drops from v every object member that equals the member of
// the same name in def and that raw (the file, may be nil) does not hold,
// recursing into objects so a block keeps only its non-default settings.
func pruneDefaults(v, def, raw *hujson.Value) {
	obj, dobj := asObject(v), asObject(def)
	if obj == nil || dobj == nil {
		return
	}
	robj := asObject(raw)
	kept := obj.Members[:0]
	for _, m := range obj.Members {
		name := memberName(m)
		if dv := findMember(dobj, name); dv != nil {
			rv := findMember(robj, name)
			if rv == nil && equalValues(&m.Value, dv) {
				continue
			}
			pruneDefaults(&m.Value, dv, rv)
		}
		kept = append(kept, m)
	}
	obj.Members = kept
}

// docEditor applies the difference between two marshaled configs to the
// file's syntax tree with RFC 6902 patches (hujson moves the comments of an
// inserted or removed member with it), then lays out what it inserted to
// match the file.
type docEditor struct {
	doc           *hujson.Value
	unit          string // one indentation level of the file
	serverRenames map[string]string
}

// sync makes the value at ptr in the file go from base to next, touching only
// what differs. depth is the nesting level of ptr.
func (e *docEditor) sync(ptr string, depth int, base, next *hujson.Value) error {
	if equalValues(base, next) {
		return nil
	}
	raw := e.doc.Find(ptr)
	if raw == nil {
		return fmt.Errorf("config file has no value at %q", ptr)
	}

	if bo, no, ro := asObject(base), asObject(next), asObject(raw); bo != nil && no != nil && ro != nil {
		for _, m := range bo.Members {
			name := memberName(m)
			if findMember(no, name) == nil && findMember(ro, name) != nil {
				if err := e.patch("remove", ptr+"/"+escapePointer(name), nil); err != nil {
					return err
				}
			}
		}
		for i := range no.Members {
			m := &no.Members[i]
			name := memberName(*m)
			child := ptr + "/" + escapePointer(name)
			bv := findMember(bo, name)
			if bv != nil && equalValues(bv, &m.Value) {
				continue
			}
			switch {
			case findMember(ro, name) == nil:
				if err := e.insert(child, depth+1, &m.Value); err != nil {
					return err
				}
			case bv == nil:
				if err := e.replace(child, depth+1, &m.Value); err != nil {
					return err
				}
			default:
				if err := e.sync(child, depth+1, bv, &m.Value); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if ba, na, ra := asArray(base), asArray(next), asArray(raw); ba != nil && na != nil && ra != nil && len(ra.Elements) == len(ba.Elements) {
		b, n := ba.Elements, na.Elements
		if bn, nn := elementNames(b), elementNames(n); bn != nil && nn != nil {
			return e.syncByName(ptr, depth, b, bn, n, nn)
		}
		// Equal leading and trailing elements stay as they are; the middle is
		// edited element by element, then shortened or extended at its end.
		p := 0
		for p < len(b) && p < len(n) && equalValues(&b[p], &n[p]) {
			p++
		}
		s := 0
		for s < len(b)-p && s < len(n)-p && equalValues(&b[len(b)-1-s], &n[len(n)-1-s]) {
			s++
		}
		bm, nm := b[p:len(b)-s], n[p:len(n)-s]
		common := min(len(bm), len(nm))
		for i := 0; i < common; i++ {
			if err := e.sync(ptr+"/"+strconv.Itoa(p+i), depth+1, &bm[i], &nm[i]); err != nil {
				return err
			}
		}
		for i := len(bm) - 1; i >= common; i-- {
			if err := e.patch("remove", ptr+"/"+strconv.Itoa(p+i), nil); err != nil {
				return err
			}
		}
		for i := common; i < len(nm); i++ {
			if err := e.insert(ptr+"/"+strconv.Itoa(p+i), depth+1, &nm[i]); err != nil {
				return err
			}
		}
		return nil
	}

	return e.replace(ptr, depth, next)
}

// syncByName edits an array of named objects (servers, profiles) matching
// elements by name, so each element keeps its own comments when others are
// added, removed or reordered.
func (e *docEditor) syncByName(ptr string, depth int, b []hujson.Value, bn []string, n []hujson.Value, nn []string) error {
	cur := slices.Clone(bn)
	vals := make([]*hujson.Value, len(b))
	for i := range b {
		vals[i] = &b[i]
	}
	if ptr == "/mcpServers" {
		for i, old := range bn {
			if name := e.serverRenames[old]; name != "" && slices.Contains(nn, name) && !slices.Contains(bn, name) {
				cur[i] = name
			}
		}
	}
	for i := len(cur) - 1; i >= 0; i-- {
		if !slices.Contains(nn, cur[i]) {
			if err := e.patch("remove", ptr+"/"+strconv.Itoa(i), nil); err != nil {
				return err
			}
			cur, vals = slices.Delete(cur, i, i+1), slices.Delete(vals, i, i+1)
		}
	}
	for i, name := range nn {
		child := ptr + "/" + strconv.Itoa(i)
		j := slices.Index(cur, name)
		if j < 0 {
			if err := e.insert(child, depth+1, &n[i]); err != nil {
				return err
			}
			cur, vals = slices.Insert(cur, i, name), slices.Insert(vals, i, &n[i])
			continue
		}
		if j != i { // j > i: everything before i is already in place
			if err := e.move(ptr+"/"+strconv.Itoa(j), child, depth+1); err != nil {
				return err
			}
			cur = slices.Insert(slices.Delete(cur, j, j+1), i, name)
			v := vals[j]
			vals = slices.Insert(slices.Delete(vals, j, j+1), i, v)
		}
		if err := e.sync(child, depth+1, vals[i], &n[i]); err != nil {
			return err
		}
	}
	return nil
}

// elementNames returns the "name" of every element when all of them are
// objects with distinct string names, else nil.
func elementNames(elems []hujson.Value) []string {
	names := make([]string, 0, len(elems))
	for i := range elems {
		name, ok := stringMember(asObject(&elems[i]), "name")
		if !ok || slices.Contains(names, name) {
			return nil
		}
		names = append(names, name)
	}
	return names
}

// move moves the array element at from to to (both in one array) and lays
// its comments out for its new place.
func (e *docEditor) move(from, to string, depth int) error {
	op, _ := json.Marshal([]struct {
		Op   string `json:"op"`
		From string `json:"from"`
		Path string `json:"path"`
	}{{"move", from, to}})
	if err := e.doc.Patch(op); err != nil {
		return fmt.Errorf("failed to move %q to %q in config file: %w", from, to, err)
	}
	parentPtr := to[:strings.LastIndexByte(to, '/')]
	parent := e.doc.Find(parentPtr)
	if _, multiline := compositeLayout(parent); !multiline {
		return nil
	}
	v := e.doc.Find(to)
	lead := "\n" + strings.Repeat(e.unit, depth)
	var extra []byte
	for _, line := range strings.Split(string(v.BeforeExtra), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			extra = append(extra, lead+line...)
		}
	}
	v.BeforeExtra = append(extra, lead...)
	return nil
}

func (e *docEditor) patch(op, ptr string, value []byte) error {
	path, _ := json.Marshal(ptr)
	var b bytes.Buffer
	b.WriteString(`[{"op":"` + op + `","path":`)
	b.Write(path)
	if value != nil {
		b.WriteString(`,"value":`)
		b.Write(value)
	}
	b.WriteString(`}]`)
	if err := e.doc.Patch(b.Bytes()); err != nil {
		return fmt.Errorf("failed to patch config file at %q: %w", ptr, err)
	}
	return nil
}

func (e *docEditor) replace(ptr string, depth int, v *hujson.Value) error {
	return e.patch("replace", ptr, e.format(v, depth, true))
}

// insert adds v at ptr (a new object member, or an array element) and gives it
// the layout of its parent: on its own line when the parent spans lines, else
// inline.
func (e *docEditor) insert(ptr string, depth int, v *hujson.Value) error {
	parentPtr := ptr[:strings.LastIndexByte(ptr, '/')]
	parent := e.doc.Find(parentPtr)
	if parent == nil {
		return fmt.Errorf("config file has no value at %q", parentPtr)
	}
	wasEmpty, multiline := compositeLayout(parent)
	if err := e.patch("add", ptr, e.format(v, depth, multiline)); err != nil {
		return err
	}
	parent = e.doc.Find(parentPtr)
	lead := "\n" + strings.Repeat(e.unit, depth)
	switch c := parent.Value.(type) {
	case *hujson.Object:
		i := len(c.Members) - 1 // a new member is always appended
		c.Members[i].Name.BeforeExtra = layoutExtra(c.Members[i].Name.BeforeExtra, multiline, i == 0, lead)
		c.Members[i].Value.BeforeExtra = hujson.Extra(" ")
		if wasEmpty && len(bytes.TrimSpace(c.AfterExtra)) == 0 { // else keep its comment
			c.AfterExtra = hujson.Extra("\n" + strings.Repeat(e.unit, depth-1))
		}
	case *hujson.Array:
		i, _ := strconv.Atoi(ptr[len(parentPtr)+1:])
		c.Elements[i].BeforeExtra = layoutExtra(c.Elements[i].BeforeExtra, multiline, i == 0, lead)
		if wasEmpty && len(bytes.TrimSpace(c.AfterExtra)) == 0 { // else keep its comment
			c.AfterExtra = hujson.Extra("\n" + strings.Repeat(e.unit, depth-1))
		}
	}
	return nil
}

// format renders v for insertion at depth: indented like the file when
// multiline, compact otherwise.
func (e *docEditor) format(v *hujson.Value, depth int, multiline bool) []byte {
	compact := v.Pack()
	if !multiline {
		return compact
	}
	var b bytes.Buffer
	if err := json.Indent(&b, compact, strings.Repeat(e.unit, depth), e.unit); err != nil {
		return compact
	}
	return b.Bytes()
}

// layoutExtra keeps any comment hujson moved in front of an inserted value
// and puts the value on its own line (multiline) or after a space.
func layoutExtra(extra hujson.Extra, multiline, first bool, lead string) hujson.Extra {
	kept := bytes.TrimRight(extra, " \t\r\n")
	switch {
	case multiline:
		return append(append(hujson.Extra{}, kept...), lead...)
	case first && len(kept) == 0:
		return nil
	default:
		return append(append(hujson.Extra{}, kept...), ' ')
	}
}

// compositeLayout reports whether the object or array v is empty and whether
// it spans lines (an empty one is laid out over lines once filled).
func compositeLayout(v *hujson.Value) (empty, multiline bool) {
	switch c := v.Value.(type) {
	case *hujson.Object:
		if len(c.Members) == 0 {
			return true, true
		}
		return false, bytes.ContainsRune(c.Members[0].Name.BeforeExtra, '\n') || bytes.ContainsRune(c.AfterExtra, '\n')
	case *hujson.Array:
		if len(c.Elements) == 0 {
			return true, true
		}
		return false, bytes.ContainsRune(c.Elements[0].BeforeExtra, '\n') || bytes.ContainsRune(c.AfterExtra, '\n')
	}
	return false, false
}

// indentUnit is the file's indentation step, read from its first top-level
// member; two spaces when the file shows none.
func indentUnit(doc *hujson.Value) string {
	if obj := asObject(doc); obj != nil && len(obj.Members) > 0 {
		extra := obj.Members[0].Name.BeforeExtra
		if i := bytes.LastIndexByte(extra, '\n'); i >= 0 {
			if ws := extra[i+1:]; len(ws) > 0 && len(bytes.Trim(ws, " \t")) == 0 {
				return string(ws)
			}
		}
	}
	return "  "
}

func asObject(v *hujson.Value) *hujson.Object {
	if v == nil {
		return nil
	}
	obj, _ := v.Value.(*hujson.Object)
	return obj
}

func asArray(v *hujson.Value) *hujson.Array {
	if v == nil {
		return nil
	}
	arr, _ := v.Value.(*hujson.Array)
	return arr
}

func memberName(m hujson.ObjectMember) string {
	return m.Name.Value.(hujson.Literal).String()
}

func findMember(obj *hujson.Object, name string) *hujson.Value {
	if obj == nil {
		return nil
	}
	for i := range obj.Members {
		if memberName(obj.Members[i]) == name {
			return &obj.Members[i].Value
		}
	}
	return nil
}

// equalValues compares two values of marshaled configs (compact, so equal
// bytes mean equal values).
func equalValues(a, b *hujson.Value) bool {
	return bytes.Equal(packTrimmed(a), packTrimmed(b))
}

func packTrimmed(v *hujson.Value) []byte {
	c := hujson.Value{Value: v.Value}
	return c.Pack()
}

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

func escapePointer(name string) string { return pointerEscaper.Replace(name) }

// FileSettingPaths returns the dotted path of every setting the config file
// at path sets, at any object depth but not inside arrays ("listen",
// "audit_log", "audit_log.enabled"), so a UI can tell a value the user chose
// from a default, as VS Code's settings editor does. Keys are reported under
// the name the loader gives them: TOOLS_LIMIT (the decoder ignores case) and
// the legacy "teams" alias are reported as "tools_limit" and "server_edition".
// A key the config type does not know is reported as written. A missing or
// unreadable file sets none.
func FileSettingPaths(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	doc, err := hujson.Parse(data)
	if err != nil {
		return nil
	}
	var paths []string
	var walk func(obj *hujson.Object, prefix string, t reflect.Type)
	walk = func(obj *hujson.Object, prefix string, t reflect.Type) {
		for i := range obj.Members {
			name, ft := canonicalMember(t, memberName(obj.Members[i]), prefix == "")
			p := prefix + name
			paths = append(paths, p)
			if child := asObject(&obj.Members[i].Value); child != nil {
				walk(child, p+".", ft)
			}
		}
	}
	if obj := asObject(&doc); obj != nil {
		walk(obj, "", reflect.TypeOf(Config{}))
	}
	return paths
}

// canonicalMember maps a key as written in the file to the JSON name of the
// struct field the decoder fills from it (case-insensitively) and returns that
// field's type (pointers dereferenced; nil when it is not a struct). top is
// true for the document's own keys, where the legacy "teams" alias applies.
func canonicalMember(t reflect.Type, name string, top bool) (string, reflect.Type) {
	if top && strings.EqualFold(name, "teams") {
		name = "server_edition"
	}
	if t == nil || t.Kind() != reflect.Struct {
		return name, nil
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == "" || tag == "-" || !strings.EqualFold(tag, name) {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			ft = nil
		}
		return tag, ft
	}
	return name, nil
}
