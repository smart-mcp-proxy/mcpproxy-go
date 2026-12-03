package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/services"
)

// ServicesAPI is the runtime service behind the /services routes.
type ServicesAPI interface {
	List() []runtime.ServiceView
	Get(name string) (*runtime.ServiceView, error)
	Create(ctx context.Context, a runtime.Actor, svc config.ServiceConfig) (*runtime.ServiceView, error)
	Update(ctx context.Context, a runtime.Actor, name string, svc config.ServiceConfig) (*runtime.ServiceView, error)
	Delete(ctx context.Context, a runtime.Actor, name string) error
	Restart(name string) error
	Logs(name string, n int) ([]string, error)
	InspectImage(ctx context.Context, image string) (*services.ImageInfo, error)
}

var _ ServicesAPI = (*runtime.ServicesService)(nil)

// SetServicesService installs the service behind the /services routes.
func (s *Server) SetServicesService(svc ServicesAPI) { s.servicesService = svc }

// registerServiceRoutes adds the /services routes. Services run commands on
// this machine, so every route is administrator-only.
func (s *Server) registerServiceRoutes(r chi.Router) {
	r.Route("/services", func(r chi.Router) {
		r.Use(s.requireAdminReadMiddleware("services are administrator-only"))
		r.Get("/", s.handleListServices)
		r.Post("/", s.requireServerOp(auth.ServerOpConfigWrite, s.handleCreateService))
		r.Post("/inspect-image", s.requireServerOp(auth.ServerOpConfigWrite, s.handleInspectServiceImage))
		r.Get("/{name}", s.handleGetService)
		r.Put("/{name}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleUpdateService))
		r.Delete("/{name}", s.requireServerOp(auth.ServerOpConfigWrite, s.handleDeleteService))
		r.Post("/{name}/restart", s.requireServerOp(auth.ServerOpConfigWrite, s.handleRestartService))
		r.Get("/{name}/logs", s.handleServiceLogs)
	})
}

// ServiceListData is the GET /services payload.
type ServiceListData struct {
	Services []runtime.ServiceView `json:"services"`
}

// ServiceLogsData is the GET /services/{name}/logs payload.
type ServiceLogsData struct {
	Lines []string `json:"lines"`
}

func (s *Server) servicesAPI(w http.ResponseWriter, r *http.Request) ServicesAPI {
	if s.servicesService == nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "services are not available")
	}
	return s.servicesService
}

// redactService masks credentials in a service's env and args, as server views
// do (#1148), unless the operator set reveal_secret_headers.
func (s *Server) redactService(ctx context.Context, v *runtime.ServiceView) *runtime.ServiceView {
	if v == nil || s.revealSecrets(ctx) {
		return v
	}
	out := *v
	if len(v.Env) > 0 {
		out.Env = make(map[string]string, len(v.Env))
		for k, val := range v.Env {
			out.Env[k] = oauth.LiveRedaction.EnvValue(k, val)
		}
	}
	out.Args = oauth.LiveRedaction.Argv(v.Args)
	return &out
}

func (s *Server) writeServicesError(w http.ResponseWriter, r *http.Request, err error) {
	var notFound *runtime.ServiceNotFoundError
	var exists *runtime.ServiceExistsError
	var inUse *runtime.ServiceInUseError
	var invalid *runtime.ValidationError
	switch {
	case errors.As(err, &notFound), errors.Is(err, services.ErrNotFound):
		s.writeError(w, r, http.StatusNotFound, err.Error())
	case errors.As(err, &exists), errors.As(err, &inUse), errors.Is(err, services.ErrNotRunning):
		s.writeError(w, r, http.StatusConflict, err.Error())
	case errors.As(err, &invalid):
		s.writeError(w, r, http.StatusBadRequest, invalid.Message)
	default:
		s.logger.Errorw("services operation failed", "error", err)
		s.writeError(w, r, http.StatusInternalServerError, err.Error())
	}
}

// handleListServices godoc
// @Summary List services
// @Description Lists the configured services (long-running helper processes such as a container or a port-forward that servers need) with their live status. Administrator-only.
// @Tags services
// @Produce json
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=ServiceListData} "Services"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Router /api/v1/services [get]
func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	list := api.List()
	for i := range list {
		list[i] = *s.redactService(r.Context(), &list[i])
	}
	s.writeSuccess(w, ServiceListData{Services: list})
}

// handleGetService godoc
// @Summary Get a service
// @Description Returns one configured service with its live status. Administrator-only.
// @Tags services
// @Produce json
// @Param name path string true "Service name"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=runtime.ServiceView} "Service"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Service not found"
// @Router /api/v1/services/{name} [get]
func (s *Server) handleGetService(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	v, err := api.Get(chi.URLParam(r, "name"))
	if err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeSuccess(w, s.redactService(r.Context(), v))
}

// handleCreateService godoc
// @Summary Add a service
// @Description Adds a service to the configuration and starts it when it is needed. Administrator-only.
// @Tags services
// @Accept json
// @Produce json
// @Param body body config.ServiceConfig true "The service"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 201 {object} contracts.APIResponse{data=runtime.ServiceView} "Created"
// @Failure 400 {object} contracts.ErrorResponse "Invalid service"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 409 {object} contracts.ErrorResponse "A service with this name exists"
// @Router /api/v1/services [post]
func (s *Server) handleCreateService(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	var svc config.ServiceConfig
	if err := decodeProfileBody(r, &svc); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if err := checkServiceMasks(&svc, nil); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	v, err := api.Create(r.Context(), actorFromRequest(r), svc)
	if err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, contracts.NewSuccessResponse(s.redactService(r.Context(), v)))
}

// handleUpdateService godoc
// @Summary Replace a service
// @Description Replaces the named service. Omitting args (or sending null) keeps the stored arguments, unless the service switches between command and image; send [] to clear them. A change to how it starts (command, args, env, working_dir, image, ports, volumes, health_cmd, ready_url) restarts it. A service cannot be renamed. Administrator-only.
// @Tags services
// @Accept json
// @Produce json
// @Param name path string true "Service name"
// @Param body body config.ServiceConfig true "The service"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=runtime.ServiceView} "Updated"
// @Failure 400 {object} contracts.ErrorResponse "Invalid service"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Service not found"
// @Router /api/v1/services/{name} [put]
func (s *Server) handleUpdateService(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	name := chi.URLParam(r, "name")
	var svc config.ServiceConfig
	if err := decodeProfileBody(r, &svc); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if svc.Name == "" {
		svc.Name = name
	}
	stored, err := api.Get(name)
	if err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	if err := checkServiceMasks(&svc, &stored.ServiceConfig); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	v, err := api.Update(r.Context(), actorFromRequest(r), name, svc)
	if err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeSuccess(w, s.redactService(r.Context(), v))
}

// checkServiceMasks prepares a written service that may be a masked view sent
// back: absent args keep the stored ones, a masked env value keeps the stored
// one, and any mask left (an argument, a renamed env key) is refused rather
// than saved as the value. stored is nil on create.
func checkServiceMasks(svc, stored *config.ServiceConfig) error {
	var storedArgs []string
	var storedEnv map[string]string
	if stored != nil {
		storedArgs, storedEnv = stored.Args, stored.Env
		// Args mean another thing for an image than for a command: a switch
		// between the two keeps none.
		if svc.Args == nil && (svc.Image == "") == (stored.Image == "") {
			svc.Args = stored.Args
		}
		svc.Env = oauth.UnmaskEnvValues(oauth.UnmaskLiveEnvValues(svc.Env, storedEnv), storedEnv)
	}
	if err := oauth.CheckArgvMaskEcho("args", svc.Args, storedArgs); err != nil {
		return err
	}
	return oauth.CheckServerWriteMasks("service.", svc)
}

// handleDeleteService godoc
// @Summary Delete a service
// @Description Removes the named service from the configuration and stops it. Administrator-only.
// @Tags services
// @Produce json
// @Param name path string true "Service name"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Deleted"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Service not found"
// @Failure 409 {object} contracts.ErrorResponse "Other services depend on it"
// @Router /api/v1/services/{name} [delete]
func (s *Server) handleDeleteService(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	name := chi.URLParam(r, "name")
	if err := api.Delete(r.Context(), actorFromRequest(r), name); err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeSuccess(w, map[string]string{"deleted": name})
}

// handleRestartService godoc
// @Summary Restart a service
// @Description Stops and starts a started service now, skipping any wait between restarts. Administrator-only.
// @Tags services
// @Produce json
// @Param name path string true "Service name"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.SuccessResponse "Restarting"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Service not found"
// @Failure 409 {object} contracts.ErrorResponse "The service is not started (disabled, no server needs it, or it waits for another service)"
// @Router /api/v1/services/{name}/restart [post]
func (s *Server) handleRestartService(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	name := chi.URLParam(r, "name")
	if err := api.Restart(name); err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeSuccess(w, map[string]string{"restarting": name})
}

// InspectImageRequest is the POST /services/inspect-image body.
type InspectImageRequest struct {
	Image string `json:"image"`
}

// handleInspectServiceImage godoc
// @Summary Read a container image for a service
// @Description Reads the ports an image exposes and its health check, without pulling it: from the local image, or else from its registry (which does not tell the health check). Runs docker. Administrator-only.
// @Tags services
// @Accept json
// @Produce json
// @Param body body InspectImageRequest true "The image"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=services.ImageInfo} "What the image declares"
// @Failure 400 {object} contracts.ErrorResponse "Not an image reference"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 422 {object} contracts.ErrorResponse "Docker could not read the image"
// @Router /api/v1/services/inspect-image [post]
func (s *Server) handleInspectServiceImage(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	var req InspectImageRequest
	if err := decodeProfileBody(r, &req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if err := config.ValidateImageRef(req.Image); err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	info, err := api.InspectImage(r.Context(), req.Image)
	if err != nil {
		s.writeError(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.writeSuccess(w, info)
}

// handleServiceLogs godoc
// @Summary Read a service's output
// @Description Returns the last lines a service wrote to stdout and stderr (up to 500 are kept, in memory), with credentials masked. Administrator-only.
// @Tags services
// @Produce json
// @Param name path string true "Service name"
// @Param tail query int false "Number of lines (default 200, max 500)"
// @Security ApiKeyAuth
// @Security ApiKeyQuery
// @Success 200 {object} contracts.APIResponse{data=ServiceLogsData} "Output lines, oldest first"
// @Failure 403 {object} contracts.ErrorResponse "Administrator credentials required"
// @Failure 404 {object} contracts.ErrorResponse "Service not found"
// @Router /api/v1/services/{name}/logs [get]
func (s *Server) handleServiceLogs(w http.ResponseWriter, r *http.Request) {
	api := s.servicesAPI(w, r)
	if api == nil {
		return
	}
	n := 200
	if v, err := strconv.Atoi(r.URL.Query().Get("tail")); err == nil && v > 0 {
		n = min(v, 500)
	}
	lines, err := api.Logs(chi.URLParam(r, "name"), n)
	if err != nil {
		s.writeServicesError(w, r, err)
		return
	}
	s.writeSuccess(w, ServiceLogsData{Lines: lines})
}
