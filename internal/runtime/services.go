package runtime

import (
	"context"
	"fmt"
	"slices"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/services"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
)

// ServiceView is one configured service with its live status.
type ServiceView struct {
	config.ServiceConfig
	Enabled bool            `json:"enabled"`
	Status  services.Status `json:"status"`
	// UnknownServers lists used_by names no configured server has.
	UnknownServers []string `json:"unknown_servers,omitempty"`
}

// ServiceNotFoundError is returned for a name no service has.
type ServiceNotFoundError struct{ Name string }

func (e *ServiceNotFoundError) Error() string { return fmt.Sprintf("service %q not found", e.Name) }

// ServiceExistsError is returned when creating a service whose name is taken.
type ServiceExistsError struct{ Name string }

func (e *ServiceExistsError) Error() string { return fmt.Sprintf("service %q already exists", e.Name) }

// ServicesService is behind every services operation (REST and Web UI).
// Writes go through MutateConfig, so they are saved to the config file and
// applied like any other config change.
type ServicesService struct{ rt *Runtime }

// ServicesService returns the runtime's services service.
func (r *Runtime) ServicesService() *ServicesService { return &ServicesService{rt: r} }

// initServices builds the supervisor, holds servers that need a service until
// it is ready, and starts the services cfg needs. Called once from New, before
// any server connects.
func (r *Runtime) initServices(cfg *config.Config) {
	r.services = services.New(services.Options{
		Logger:  r.logger,
		DataDir: cfg.DataDir,
		ExpandEnv: func(ctx context.Context, v string) (string, error) {
			if res := r.secretResolver.Load(); res != nil {
				return res.ExpandSecretRefs(ctx, v)
			}
			return v, nil
		},
		OnChange: r.onServiceStateChange,
	})
	if r.upstreamManager != nil {
		r.upstreamManager.SetServiceGate(r.services.WaitFor)
	}
	r.services.Apply(cfg)
}

// onServiceStateChange connects the servers of a service that became ready
// and disconnects them when it stops being ready.
func (r *Runtime) onServiceStateChange(svc config.ServiceConfig, from, to services.State) {
	r.publishEvent(newEvent(EventTypeServicesChanged, map[string]any{"service": svc.Name, "state": string(to)}))
	if r.upstreamManager != nil && (to == services.StateRunning || from == services.StateRunning) {
		for _, name := range svc.UsedBy {
			client, ok := r.upstreamManager.GetClient(name)
			if !ok || client == nil {
				continue
			}
			if to == services.StateRunning {
				r.connectReleasedServer(name)
			} else if err := r.upstreamManager.DisconnectServerAt(name, client.Generation(), client.InstanceID()); err != nil {
				r.logger.Debug("Disconnect after service stop failed", zap.String("server", name), zap.Error(err))
			}
		}
	}
	r.emitServersChanged("service_state", map[string]any{"service": svc.Name})
}

// connectReleasedServer connects a server that no longer waits for a service,
// if it would connect at all.
func (r *Runtime) connectReleasedServer(name string) {
	client, ok := r.upstreamManager.GetClient(name)
	if !ok || client == nil {
		return
	}
	cfg := client.GetConfig()
	// A quarantined server connects only while exempted for inspection.
	allowed := cfg != nil && (!cfg.Quarantined || (r.supervisor != nil && r.supervisor.IsInspectionExempted(name)))
	if allowed && cfg.Enabled && !client.IsUserLoggedOut() {
		_ = r.upstreamManager.RetryConnection(name)
	}
}

// closeServices stops every service process. Close runs it alongside the
// upstream shutdown, so it costs no time of its own in the shutdown limits.
func (r *Runtime) closeServices() {
	if r.services == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdown.Services)
	defer cancel()
	r.services.Close(ctx)
}

// List returns every configured service, in config order.
func (s *ServicesService) List() []ServiceView {
	cfg := s.rt.Config()
	out := make([]ServiceView, 0, len(cfg.Services))
	for _, svc := range cfg.Services {
		out = append(out, s.view(cfg, svc))
	}
	return out
}

// Get returns one service.
func (s *ServicesService) Get(name string) (*ServiceView, error) {
	cfg := s.rt.Config()
	svc := cfg.FindService(name)
	if svc == nil {
		return nil, &ServiceNotFoundError{Name: name}
	}
	v := s.view(cfg, *svc)
	return &v, nil
}

func (s *ServicesService) view(cfg *config.Config, svc config.ServiceConfig) ServiceView {
	v := ServiceView{ServiceConfig: svc, Enabled: svc.IsEnabled()}
	v.ServiceConfig.Enabled = nil
	if s.rt.services != nil {
		if st, ok := s.rt.services.Status(svc.Name); ok {
			v.Status = st
		}
	}
	if v.Status.Name == "" {
		v.Status = services.Status{Name: svc.Name, State: services.StateIdle}
	}
	for _, name := range svc.UsedBy {
		if !slices.ContainsFunc(cfg.Servers, func(sc *config.ServerConfig) bool { return sc != nil && sc.Name == name }) {
			v.UnknownServers = append(v.UnknownServers, name)
		}
	}
	return v
}

// Create adds a service.
func (s *ServicesService) Create(ctx context.Context, a Actor, svc config.ServiceConfig) (*ServiceView, error) {
	err := s.mutate(ctx, a, func(d *config.Config) error {
		if d.FindService(svc.Name) != nil {
			return &ServiceExistsError{Name: svc.Name}
		}
		d.Services = append(d.Services, svc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(svc.Name)
}

// Update replaces the named service. svc.Name must be name: a service is
// renamed by deleting and adding it.
func (s *ServicesService) Update(ctx context.Context, a Actor, name string, svc config.ServiceConfig) (*ServiceView, error) {
	if svc.Name != name {
		return nil, &ValidationError{Field: "name", Message: "a service cannot be renamed; delete it and add it again"}
	}
	err := s.mutate(ctx, a, func(d *config.Config) error {
		cur := d.FindService(name)
		if cur == nil {
			return &ServiceNotFoundError{Name: name}
		}
		*cur = svc
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.Get(name)
}

// Delete removes the named service; its process is stopped.
func (s *ServicesService) Delete(ctx context.Context, a Actor, name string) error {
	return s.mutate(ctx, a, func(d *config.Config) error {
		i := slices.IndexFunc(d.Services, func(svc config.ServiceConfig) bool { return svc.Name == name })
		if i < 0 {
			return &ServiceNotFoundError{Name: name}
		}
		d.Services = slices.Delete(slices.Clone(d.Services), i, i+1)
		return nil
	})
}

// Restart stops and starts a running service now.
func (s *ServicesService) Restart(name string) error {
	if s.rt.services == nil {
		return &ServiceNotFoundError{Name: name}
	}
	return s.rt.services.Restart(name)
}

// Logs returns the last n output lines of a service.
func (s *ServicesService) Logs(name string, n int) ([]string, error) {
	if s.rt.services == nil {
		return []string{}, nil
	}
	return s.rt.services.Logs(name, n)
}

func (s *ServicesService) mutate(ctx context.Context, a Actor, fn func(d *config.Config) error) error {
	// Servers a removed or edited service held connect now, not at the next sweep.
	var held []string
	if s.rt.services != nil {
		for _, svc := range s.rt.Config().Services {
			for _, name := range svc.UsedBy {
				if !slices.Contains(held, name) && s.rt.services.WaitFor(name) != nil {
					held = append(held, name)
				}
			}
		}
		defer func() {
			for _, name := range held {
				if s.rt.upstreamManager != nil && s.rt.services.WaitFor(name) == nil {
					s.rt.connectReleasedServer(name)
				}
			}
		}()
	}
	_, _, err := s.rt.MutateConfig(ctx, a, func(d *config.Config) (ChangeHint, error) {
		if err := fn(d); err != nil {
			return ChangeHint{}, err
		}
		if errs := config.ValidateServices(d.Services); len(errs) > 0 {
			return ChangeHint{}, &ValidationError{Field: errs[0].Field, Message: errs[0].Error()}
		}
		return ChangeHint{}, nil
	}, TokenRewrite{})
	return err
}
