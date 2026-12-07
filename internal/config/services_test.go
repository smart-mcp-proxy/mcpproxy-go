package config

import (
	"strings"
	"testing"
)

func TestValidateServices(t *testing.T) {
	ok := ServiceConfig{Name: "searxng", Command: "docker", ReadyURL: "http://127.0.0.1:8888/healthz"}
	good := &Config{
		Services: []ServiceConfig{ok, {Name: "pf", Command: "kubectl", ReadyURL: "tcp://127.0.0.1:5432", DependsOn: []string{"searxng"}}},
		Servers:  []*ServerConfig{{Name: "search", DependsOn: []string{"searxng", "not-yet-added"}}},
	}
	if errs := good.ValidateServices(); len(errs) != 0 {
		t.Fatalf("valid services refused: %v", errs)
	}
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{Services: []ServiceConfig{ok, ok}}, "duplicate"},
		{Config{Services: []ServiceConfig{ok, {Name: "SearXNG", Command: "x"}}}, "duplicate"},
		{Config{Services: []ServiceConfig{{Name: "-bad", Command: "x"}}}, "name"},
		{Config{Services: []ServiceConfig{{Name: "x"}}}, "command"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "ftp://h"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "tcp://nohost"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://u:p@127.0.0.1/"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://127.0.0.1/healthz?token=s"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", DependsOn: []string{"nope"}}}}, `no service is named "nope"`},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", DependsOn: []string{"x"}}}}, "itself"},
		{Config{Services: []ServiceConfig{
			{Name: "a", Command: "x", DependsOn: []string{"b"}},
			{Name: "b", Command: "x", DependsOn: []string{"c"}},
			{Name: "c", Command: "x", DependsOn: []string{"a"}},
		}}, "cycle: a -> b -> c -> a"},
	} {
		errs := c.cfg.ValidateServices()
		if len(errs) == 0 || !strings.Contains(strings.ToLower(errs[0].Error()), c.want) {
			t.Errorf("ValidateServices(%+v) = %v, want an error about %s", c.cfg, errs, c.want)
		}
	}
}
