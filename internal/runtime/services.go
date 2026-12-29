package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	// UsedBy lists the servers whose depends_on names the service. Read-only:
	// the dependency is set on each server.
	UsedBy []string `json:"used_by"`
	// NeededBy lists the services whose depends_on names this one.
	NeededBy []string `json:"needed_by"`
}

// ServiceNotFoundError is returned for a name no service has.
type ServiceNotFoundError struct{ Name string }

func (e *ServiceNotFoundError) Error() string { return fmt.Sprintf("service %q not found", e.Name) }

// ServiceConflictError is returned by EnsureServices when a service of that name
// exists and starts a different process.
type ServiceConflictError struct{ Name string }

func (e *ServiceConflictError) Error() string {
	return fmt.Sprintf("a different service named %q already exists", e.Name)
}

// ServiceExistsError is returned when creating a service whose name is taken.
type ServiceExistsError struct{ Name string }

func (e *ServiceExistsError) Error() string { return fmt.Sprintf("service %q already exists", e.Name) }

// ServiceInUseError is returned when deleting a service other services depend on.
type ServiceInUseError struct {
	Name     string
	NeededBy []string
}

func (e *ServiceInUseError) Error() string {
	return fmt.Sprintf("service %q is needed by %s: remove it from their depends_on first", e.Name, strings.Join(e.NeededBy, ", "))
}

// ServicesService is behind every services operation (REST and Web UI).
// Writes go through MutateConfig, so they are saved to the config file and
// applied like any other config change.
type ServicesService struct{ rt *Runtime }

// ServicesService returns the runtime's services service.
func (r *Runtime) ServicesService() *ServicesService { return &ServicesService{rt: r} }

// initServices builds the supervisor and holds servers that need a service
// until it is ready. Called once from New, before any server connects. It
// starts no service: the first config commit (the admission gate, run by
// StartBackgroundInitialization) does, with the admitted config, so a server
// the gate holds never starts one.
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
}

// onServiceStateChange connects the servers of a service that became ready
// and disconnects them when it stops being ready.
func (r *Runtime) onServiceStateChange(svc config.ServiceConfig, from, to services.State) {
	r.publishEvent(newEvent(EventTypeServicesChanged, map[string]any{"service": svc.Name, "state": string(to)}))
	if r.upstreamManager != nil && (to == services.StateRunning || from == services.StateRunning) {
		for _, name := range dependents(r.Config(), svc.Name) {
			client, ok := r.upstreamManager.GetClient(name)
			if !ok || client == nil {
				continue
			}
			// Spec 144 FR-042: a service change is a background path. It
			// never starts a sleeper, never tears down a sleeping server (its
			// retained lists stay published, and there is no loss row), and
			// never disconnects or redials a wake that is running.
			if r.sleepHoldsServiceChange(name) {
				continue
			}
			if to == services.StateRunning {
				r.connectReleasedServer(name)
			} else if err := r.upstreamManager.DisconnectServerAt(name, client.Generation(), client.InstanceID()); err != nil {
				r.logger.Debug("Disconnect after service stop failed", zap.String("server", name), zap.Error(err))
			}
		}
	}
	r.emitServersChanged("service_state", nil) // no service name: service names are administrator-only
}

// sleepHoldsServiceChange reports whether a service state change must leave
// this server alone (Spec 144 FR-042). A sleeping server stays enabled, so its
// service keeps running and is still wanted; the service's own state changes
// never wake it and never disconnect it (its retained lists stay published and
// no loss row is written). A wake in progress (or retained in its failed state
// until the next successful connect) is neither torn down nor redialed: the
// sleep marker stays set only until the connect edge, so the client's wake
// flight covers the rest of the wake as well. Only a sleeping server or a wake
// is held: an ordinary reconnect is not a wake and keeps the normal
// teardown/redial behavior.
func (r *Runtime) sleepHoldsServiceChange(name string) bool {
	if r.supervisor != nil {
		if state, ok := r.supervisor.CurrentSnapshot().Servers[name]; ok && state != nil && state.Sleeping {
			return true
		}
	}
	if r.upstreamManager != nil {
		if client, ok := r.upstreamManager.GetClient(name); ok && client != nil && client.IsWakeInFlight() {
			return true
		}
	}
	return false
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
	// Another service it depends on may still be starting.
	if allowed && cfg.Enabled && !client.IsUserLoggedOut() && r.services.WaitFor(cfg.DependsOn) == nil {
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
	v.UsedBy = dependents(cfg, svc.Name)
	v.NeededBy = neededBy(cfg, svc.Name)
	return v
}

// neededBy returns the services whose depends_on names service, in config order.
func neededBy(cfg *config.Config, service string) []string {
	out := []string{}
	for _, other := range cfg.Services {
		if slices.Contains(other.DependsOn, service) {
			out = append(out, other.Name)
		}
	}
	return out
}

// dependsOnOf maps each server that depends on a service to its depends_on.
func dependsOnOf(cfg *config.Config) map[string][]string {
	out := map[string][]string{}
	for _, sc := range cfg.Servers {
		if sc != nil && len(sc.DependsOn) > 0 {
			out[sc.Name] = sc.DependsOn
		}
	}
	return out
}

// dependents returns the servers whose depends_on names service, in config order.
func dependents(cfg *config.Config, service string) []string {
	out := []string{}
	if cfg == nil {
		return out
	}
	for _, sc := range cfg.Servers {
		if sc != nil && slices.Contains(sc.DependsOn, service) {
			out = append(out, sc.Name)
		}
	}
	return out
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

// EnsureServices adds each of svcs that cfg lacks. A service that already
// exists is kept as it is when it starts the same process (its enabled,
// always_on and depends_on stay the user's), and refused with
// *ServiceConflictError when it does not, or when only its name's case differs
// (names are unique ignoring case); nothing is added then. It runs on the
// working copy of a config commit, so the services and the server that needs
// them are written together or not at all.
func EnsureServices(cfg *config.Config, svcs []config.ServiceConfig) error {
	var add []config.ServiceConfig
	for _, svc := range svcs {
		i := slices.IndexFunc(cfg.Services, func(cur config.ServiceConfig) bool { return strings.EqualFold(cur.Name, svc.Name) })
		switch {
		case i < 0:
			add = append(add, svc)
		case cfg.Services[i].Name != svc.Name || !services.SameProcess(cfg.Services[i], svc):
			return &ServiceConflictError{Name: svc.Name}
		}
	}
	cfg.Services = append(cfg.Services, add...)
	if errs := cfg.ValidateServices(); len(errs) > 0 {
		return &ValidationError{Field: errs[0].Field, Message: errs[0].Error()}
	}
	return nil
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

// Delete removes the named service; its process is stopped. Servers that depend
// on it keep waiting until a service of that name is added again.
func (s *ServicesService) Delete(ctx context.Context, a Actor, name string) error {
	return s.mutate(ctx, a, func(d *config.Config) error {
		i := slices.IndexFunc(d.Services, func(svc config.ServiceConfig) bool { return svc.Name == name })
		if i < 0 {
			return &ServiceNotFoundError{Name: name}
		}
		if needed := neededBy(d, name); len(needed) > 0 {
			return &ServiceInUseError{Name: name, NeededBy: needed}
		}
		d.Services = slices.Delete(slices.Clone(d.Services), i, i+1)
		return nil
	})
}

// InspectImage reads an image's exposed ports and health check for a service
// form, without pulling it.
func (s *ServicesService) InspectImage(ctx context.Context, image string) (*services.ImageInfo, error) {
	if s.rt.services == nil {
		return nil, errors.New("services are not running")
	}
	return s.rt.services.InspectImage(ctx, image)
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
	_, _, err := s.rt.MutateConfig(ctx, a, func(d *config.Config) (ChangeHint, error) {
		if err := fn(d); err != nil {
			return ChangeHint{}, err
		}
		if errs := d.ValidateServices(); len(errs) > 0 {
			return ChangeHint{}, &ValidationError{Field: errs[0].Field, Message: errs[0].Error()}
		}
		return ChangeHint{}, nil
	}, TokenRewrite{})
	return err
}
