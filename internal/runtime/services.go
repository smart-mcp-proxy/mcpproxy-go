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

// ServiceConflictError is returned by Ensure when a service of that name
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
			if to == services.StateRunning {
				r.connectReleasedServer(name)
			} else if err := r.upstreamManager.DisconnectServerAt(name, client.Generation(), client.InstanceID()); err != nil {
				r.logger.Debug("Disconnect after service stop failed", zap.String("server", name), zap.Error(err))
			}
		}
	}
	r.emitServersChanged("service_state", nil) // no service name: service names are administrator-only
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

// Ensure adds each of svcs that is missing, in one config write. A service
// that already exists is kept as it is when it starts the same process (its
// enabled, always_on and depends_on stay the user's), and refused with
// *ServiceConflictError when it does not, or when only its name's case
// differs (names are unique ignoring case); then nothing is written. It returns
// the names it added, so a caller whose next step fails can take them back.
func (s *ServicesService) Ensure(ctx context.Context, a Actor, svcs []config.ServiceConfig) ([]string, error) {
	missing := func(d *config.Config) ([]config.ServiceConfig, error) {
		var out []config.ServiceConfig
		for _, svc := range svcs {
			i := slices.IndexFunc(d.Services, func(cur config.ServiceConfig) bool { return strings.EqualFold(cur.Name, svc.Name) })
			switch {
			case i < 0:
				out = append(out, svc)
			case d.Services[i].Name != svc.Name || !services.SameProcess(d.Services[i], svc):
				return nil, &ServiceConflictError{Name: svc.Name}
			}
		}
		return out, nil
	}
	if cfg := s.rt.Config(); cfg != nil {
		if add, err := missing(cfg); err != nil || len(add) == 0 {
			return nil, err // all present already: no config write
		}
	}
	var added []string
	err := s.mutate(ctx, a, func(d *config.Config) error {
		add, err := missing(d)
		d.Services = append(d.Services, add...)
		added = added[:0]
		for _, svc := range add {
			added = append(added, svc.Name)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return added, nil
}

// Retract takes back services that Ensure added when the step after it failed.
// A service that a server or another service depends on by now stays: it is
// checked inside the same config write, so a concurrent add that reused the
// service cannot lose it.
func (s *ServicesService) Retract(ctx context.Context, a Actor, names []string) error {
	return s.mutate(ctx, a, func(d *config.Config) error {
		d.Services = slices.DeleteFunc(slices.Clone(d.Services), func(svc config.ServiceConfig) bool {
			return slices.Contains(names, svc.Name) && len(dependents(d, svc.Name)) == 0 && len(neededBy(d, svc.Name)) == 0
		})
		return nil
	})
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
