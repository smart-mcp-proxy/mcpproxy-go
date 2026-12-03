package config

import (
	"strings"
	"testing"
)

func TestValidateServices(t *testing.T) {
	ok := ServiceConfig{Name: "searxng", Command: "docker", ReadyURL: "http://127.0.0.1:8888/healthz", UsedBy: []string{"search"}}
	if errs := ValidateServices([]ServiceConfig{ok, {Name: "pf", Command: "kubectl", ReadyURL: "tcp://127.0.0.1:5432"}}); len(errs) != 0 {
		t.Fatalf("valid services refused: %v", errs)
	}
	for _, c := range []struct {
		svcs []ServiceConfig
		want string
	}{
		{[]ServiceConfig{ok, ok}, "duplicate"},
		{[]ServiceConfig{ok, {Name: "SearXNG", Command: "x"}}, "duplicate"},
		{[]ServiceConfig{{Name: "-bad", Command: "x"}}, "name"},
		{[]ServiceConfig{{Name: "x"}}, "command"},
		{[]ServiceConfig{{Name: "x", Command: "x", ReadyURL: "ftp://h"}}, "ready_url"},
		{[]ServiceConfig{{Name: "x", Command: "x", ReadyURL: "tcp://nohost"}}, "ready_url"},
		{[]ServiceConfig{{Name: "x", Command: "x", UsedBy: []string{"a", "a"}}}, "used_by"},
		{[]ServiceConfig{{Name: "x", Command: "x", UsedBy: []string{""}}}, "used_by"},
	} {
		errs := ValidateServices(c.svcs)
		if len(errs) == 0 || !strings.Contains(strings.ToLower(errs[0].Error()), c.want) {
			t.Errorf("ValidateServices(%+v) = %v, want an error about %s", c.svcs, errs, c.want)
		}
	}
}
