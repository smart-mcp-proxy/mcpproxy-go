package config

import (
	"strings"
	"testing"
)

func TestValidateServices(t *testing.T) {
	ok := ServiceConfig{Name: "searxng", Command: "docker", ReadyURL: "http://127.0.0.1:8888/healthz"}
	good := &Config{
		Services: []ServiceConfig{ok, {Name: "pf", Command: "kubectl", ReadyURL: "tcp://127.0.0.1:5432", DependsOn: []string{"searxng"}},
			{Name: "qdrant", Image: "docker.io/qdrant/qdrant:latest", Ports: []string{"6333", "0.0.0.0:6334:6334/udp"}, Volumes: []string{"qdrant:/qdrant/storage"}, HealthCmd: "true"}},
		Servers: []*ServerConfig{{Name: "search", DependsOn: []string{"searxng", "not-yet-added"}}},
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
		{Config{Services: []ServiceConfig{{Name: "x", Image: "docker.io/a/b:1", Env: map[string]string{"A=b": "c"}}}}, "env"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "ftp://h"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "tcp://nohost"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://u:p@127.0.0.1/"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://127.0.0.1/healthz?token=s"}}}, "ready_url"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://127.0.0.1/healthz#token=s"}}}, "fragment"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: "http://127.0.0.1/healthz#"}}}, "fragment"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", DependsOn: []string{"nope"}}}}, `no service is named "nope"`},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", DependsOn: []string{"x"}}}}, "itself"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", Image: "redis"}}}, "either command or image"},
		{Config{Services: []ServiceConfig{{Name: "x", Image: "--privileged"}}}, "image reference"},
		{Config{Services: []ServiceConfig{{Name: "x", Image: "redis", WorkingDir: "/tmp"}}}, "working_dir"},
		{Config{Services: []ServiceConfig{{Name: "x", Image: "redis", Ports: []string{"70000"}}}}, "ports"},
		{Config{Services: []ServiceConfig{{Name: "x", Image: "redis", Ports: []string{"host:1:2"}}}}, "not an ip address"},
		{Config{Services: []ServiceConfig{{Name: "x", Image: "redis", Volumes: []string{"/data"}}}}, "volumes"},
		{Config{Services: []ServiceConfig{{Name: "x", Command: "x", Ports: []string{"80"}}}}, "need image"},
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

func TestParseServicePort(t *testing.T) {
	for spec, want := range map[string]string{
		"6333":              "127.0.0.1:6333:6333/tcp",
		"8888:8080":         "127.0.0.1:8888:8080/tcp",
		"0.0.0.0:8888:8080": "0.0.0.0:8888:8080/tcp",
		"53:53/udp":         "127.0.0.1:53:53/udp",
		"[::1]:8888:8080":   "[::1]:8888:8080/tcp",
		"::1:8888:8080/tcp": "[::1]:8888:8080/tcp",
	} {
		p, err := ParseServicePort(spec)
		if err != nil || p.PublishArg() != want {
			t.Errorf("ParseServicePort(%q) = %q, %v; want %q", spec, p.PublishArg(), err, want)
		}
	}
	for _, bad := range []string{"", "0", "x", "1:2:3:4/sctp", "8080/sctp", "localhost:1:2", "1:"} {
		if _, err := ParseServicePort(bad); err == nil {
			t.Errorf("ParseServicePort(%q) accepted", bad)
		}
	}
}

// TestValidateServices_ReadyURLErrorsHideSecrets pins issue #2222 for the
// service ready_url: a malformed URL's validation error names the reason only,
// never the URL's userinfo, query or fragment (url.Parse's own error quotes the
// whole URL).
func TestValidateServices_ReadyURLErrorsHideSecrets(t *testing.T) {
	const secret = "S3CRETVALUE"
	for _, raw := range []string{
		"http://user:" + secret + "@127.0.0.1:80x/healthz?token=" + secret + "#" + secret,
		"http://127.0.0.1:" + secret + "/healthz",
		"http://user:" + secret + "/healthz",
		"http://127.0.0.1/%zz?token=" + secret,
		"http://us er:" + secret + "@127.0.0.1/",
		"http://127.0.0.1/healthz#%zz" + secret,
	} {
		cfg := Config{Services: []ServiceConfig{{Name: "x", Command: "x", ReadyURL: raw}}}
		errs := cfg.ValidateServices()
		if len(errs) == 0 {
			t.Errorf("ready_url %q accepted", raw)
			continue
		}
		for _, err := range errs {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("ready_url error leaks the secret: %v", err)
			}
		}
	}
}
