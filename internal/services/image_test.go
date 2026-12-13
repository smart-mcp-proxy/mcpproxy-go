package services

import (
	"slices"
	"testing"
)

func TestRegistryConfigAndInfo(t *testing.T) {
	single := []byte(`{"config":{"ExposedPorts":{"8080/tcp":{}},"Healthcheck":{"Test":["CMD-SHELL","curl -f localhost:8080"]}}}`)
	c, err := registryConfig(single)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.info(true); !slices.Equal(got.Ports, []string{"8080/tcp"}) || got.HealthCheck != "curl -f localhost:8080" || !got.HealthCheckKnown {
		t.Errorf("single-platform info = %+v", got)
	}

	multi := []byte(`{"linux/zzz":{"config":{"ExposedPorts":{"1/tcp":{}}}},"linux/aaa":{"config":{"ExposedPorts":{"6334/tcp":{},"6333/tcp":{}},"Healthcheck":{"Test":["CMD","/healthcheck.sh","-q"]}}}}`)
	c, err = registryConfig(multi)
	if err != nil {
		t.Fatal(err)
	}
	// No entry for this machine's platform: the first by name.
	if got := c.info(false); !slices.Equal(got.Ports, []string{"6333/tcp", "6334/tcp"}) || got.HealthCheck != "/healthcheck.sh -q" || got.HealthCheckKnown {
		t.Errorf("multi-platform info = %+v", got)
	}

	if got := (imageConfig{}).info(true); got.Ports == nil || got.HealthCheck != "" {
		t.Errorf("empty config info = %+v, want an empty port list", got)
	}
	if _, err := registryConfig([]byte(`{}`)); err == nil {
		t.Error("an output with no config was accepted")
	}
}
