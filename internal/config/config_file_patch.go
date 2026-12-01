package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
func renderConfigFile(current, next []byte) ([]byte, error) {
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

	// The loader fills an unset data_dir with ~/.mcpproxy; writing that back
	// would pin a machine-specific path into a file that never named one.
	if raw.Find("/data_dir") == nil {
		if v := nextDoc.Find("/data_dir"); v != nil && v.Value.Kind() == '"' &&
			v.Value.(hujson.Literal).String() == defaultDataDirPath() {
			v.Value = hujson.String("")
		}
	}

	pruneDefaults(&nextDoc, &defaults, &raw)
	pruneDefaults(&base, &defaults, &raw)

	e := &docEditor{doc: &raw, unit: indentUnit(&raw)}
	if err := e.sync("", 0, &base, &nextDoc); err != nil {
		return nil, err
	}
	return raw.Pack(), nil
}

// sameConfigDocument reports whether two config documents load to the same
// configuration (server created stamps aside: the loader fills a missing one
// with the time of the load).
func sameConfigDocument(a, b []byte) bool {
	ca, errA := canonicalConfig(a)
	cb, errB := canonicalConfig(b)
	return errA == nil && errB == nil && bytes.Equal(ca, cb)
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

// FileHoldsConfig reports whether saving the config that marshals to cfgJSON
// over the file bytes disk would leave the file unchanged, i.e. the file
// already holds that config. The config watcher uses it to recognise its own
// saves, whose bytes depend on what the file held before.
func FileHoldsConfig(disk, cfgJSON []byte) bool {
	out, err := renderConfigFile(disk, cfgJSON)
	if err != nil {
		return bytes.Equal(bytes.TrimSpace(disk), bytes.TrimSpace(cfgJSON))
	}
	return bytes.Equal(out, disk)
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
	doc  *hujson.Value
	unit string // one indentation level of the file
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
		if wasEmpty {
			c.AfterExtra = hujson.Extra("\n" + strings.Repeat(e.unit, depth-1))
		}
	case *hujson.Array:
		i, _ := strconv.Atoi(ptr[len(parentPtr)+1:])
		c.Elements[i].BeforeExtra = layoutExtra(c.Elements[i].BeforeExtra, multiline, i == 0, lead)
		if wasEmpty {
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
// from a default, as VS Code's settings editor does. A missing or unreadable
// file sets none.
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
	var walk func(obj *hujson.Object, prefix string)
	walk = func(obj *hujson.Object, prefix string) {
		for i := range obj.Members {
			p := prefix + memberName(obj.Members[i])
			paths = append(paths, p)
			if child := asObject(&obj.Members[i].Value); child != nil {
				walk(child, p+".")
			}
		}
	}
	if obj := asObject(&doc); obj != nil {
		walk(obj, "")
	}
	return paths
}
