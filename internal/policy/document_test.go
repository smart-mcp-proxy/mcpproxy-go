package policy

import (
	"reflect"
	"strings"
	"testing"
)

// TestProfileHasNoOwnerFields pins FR-065 (the Spec 108 FR-009 rule): a
// document profile stays edition-neutral, so no field of Profile, or of a
// struct it holds, may name a user, team or owner.
func TestProfileHasNoOwnerFields(t *testing.T) {
	forbidden := []string{"user", "team", "owner", "tenant"}
	seen := map[reflect.Type]bool{}
	var walk func(rt reflect.Type, where string)
	walk = func(rt reflect.Type, where string) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Map {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct || seen[rt] {
			return
		}
		seen[rt] = true
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			names := []string{strings.ToLower(f.Name), strings.ToLower(strings.Split(f.Tag.Get("json"), ",")[0]), strings.ToLower(strings.Split(f.Tag.Get("yaml"), ",")[0])}
			for _, n := range names {
				for _, bad := range forbidden {
					if strings.Contains(n, bad) {
						t.Errorf("%s.%s: profile objects must not carry a %q field (FR-065)", where, f.Name, bad)
					}
				}
			}
			walk(f.Type, where+"."+f.Name)
		}
	}
	walk(reflect.TypeOf(Profile{}), "Profile")
	if len(seen) < 3 {
		t.Fatalf("walk visited only %d struct types; expected Profile, Capabilities, Rule and more", len(seen))
	}
}
