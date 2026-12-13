package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// ImageInfo is what a service form can fill in from a container image.
type ImageInfo struct {
	// Ports the image exposes, such as "6333/tcp".
	Ports []string `json:"ports"`
	// HealthCheck is the image's own health check command, "" when it has none.
	HealthCheck string `json:"health_check,omitempty"`
	// HealthCheckKnown is false when the image was read from its registry,
	// which does not tell whether it has a health check.
	HealthCheckKnown bool `json:"health_check_known"`
}

// imageConfig is the part of an image config ImageInfo comes from.
type imageConfig struct {
	ExposedPorts map[string]struct{}
	Healthcheck  *struct{ Test []string }
}

// inspectTimeout bounds Read image: a registry that doesn't answer must not
// leave the form waiting.
const inspectTimeout = 30 * time.Second

// InspectImage reads image's exposed ports and health check without pulling
// it: from the local image when there is one, otherwise from its registry. It
// runs docker with the environment services get, so a DOCKER_HOST or
// DOCKER_CONTEXT in environment.custom_vars reaches the same daemon.
func (s *Supervisor) InspectImage(ctx context.Context, image string) (*ImageInfo, error) {
	if err := config.ValidateImageRef(image); err != nil {
		return nil, err
	}
	docker, err := resolveDocker(s.log)
	if err != nil {
		return nil, fmt.Errorf("docker not found: %w", err)
	}
	// The image name is the one argument that comes from the caller.
	if err := refuseBatchShim(docker, []string{image}); err != nil {
		return nil, err
	}
	env, err := s.environment(ctx, config.ServiceConfig{})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	p := &process{docker: docker, env: env}
	out, localErr := dockerCmd(ctx, p, "image", "inspect", "--format", "{{json .Config}}", image).Output()
	if localErr == nil {
		var c imageConfig
		if err := json.Unmarshal(out, &c); err != nil {
			return nil, fmt.Errorf("read image config: %w", err)
		}
		return c.info(true), nil
	}
	// The registry read needs the buildx plugin; say why both failed (a daemon
	// that is down shows in the local one).
	out, err = dockerCmd(ctx, p, "buildx", "imagetools", "inspect", "--format", "{{json .Image}}", image).Output()
	if err != nil {
		return nil, fmt.Errorf("could not read %s locally (%s) or from its registry (%s)", image, cmdError(localErr), cmdError(err))
	}
	c, err := registryConfig(out)
	if err != nil {
		return nil, err
	}
	// The registry form drops Docker's health check field.
	return c.info(false), nil
}

// registryConfig picks this machine's platform from `imagetools inspect`
// output: one image, or one per platform for a multi-platform image.
func registryConfig(out []byte) (imageConfig, error) {
	type image struct {
		Config *imageConfig `json:"config"`
	}
	var one image
	if err := json.Unmarshal(out, &one); err == nil && one.Config != nil {
		return *one.Config, nil
	}
	var many map[string]image
	if err := json.Unmarshal(out, &many); err != nil {
		return imageConfig{}, fmt.Errorf("read image config: %w", err)
	}
	if img, ok := many["linux/"+runtime.GOARCH]; ok && img.Config != nil {
		return *img.Config, nil
	}
	for _, platform := range slices.Sorted(maps.Keys(many)) {
		if c := many[platform].Config; c != nil {
			return *c, nil
		}
	}
	return imageConfig{}, errors.New("the image has no config")
}

func (c imageConfig) info(healthKnown bool) *ImageInfo {
	info := &ImageInfo{Ports: []string{}, HealthCheckKnown: healthKnown}
	for port := range c.ExposedPorts {
		info.Ports = append(info.Ports, port)
	}
	slices.Sort(info.Ports)
	if hc := c.Healthcheck; hc != nil && len(hc.Test) > 1 {
		switch hc.Test[0] {
		case "CMD":
			info.HealthCheck = strings.Join(hc.Test[1:], " ")
		case "CMD-SHELL":
			info.HealthCheck = hc.Test[1]
		}
	}
	return info
}

// cmdError is what a failed docker command said, or the error itself.
func cmdError(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}
