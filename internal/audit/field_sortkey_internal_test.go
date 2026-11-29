package audit

import "testing"

// Round 32: the sort key is injective, so a segment holding NUL never
// collides with a deeper path.
func TestFieldPathSortKeyIsInjective(t *testing.T) {
	a := Path("profiles", "dev\x00mode").sortKey()
	b := Path("profiles", "dev", "mode").sortKey()
	if a == b {
		t.Fatalf("distinct paths share the sort key %q", a)
	}
	// A parent still sorts before its children.
	if Path("profiles", "dev").sortKey() >= b {
		t.Fatal("a parent sorts before its children")
	}
}
