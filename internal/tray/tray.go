//go:build !nogui && !headless && !linux

package tray

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"fyne.io/systray"
	"github.com/inconshreveable/go-update"
	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/shutdown"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
	// "github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/cli" // replaced by in-process OAuth
)

const (
	repo          = "smart-mcp-proxy/mcpproxy-go" // Actual repository
	osDarwin      = "darwin"
	osWindows     = "windows"
	osLinux       = "linux"
	phaseError    = "Error"
	assetZipExt   = ".zip"
	assetTarGzExt = ".tar.gz"
	trueStr       = "true"
)

//go:embed icon-mono-44.png
var iconDataPNG []byte

//go:embed icon-mono-44.ico
var iconDataICO []byte

// GitHubRelease represents a GitHub release
type GitHubRelease struct {
	TagName    string `json:"tag_name"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// ServerInterface defines the interface for server control
type ServerInterface interface {
	IsRunning() bool
	GetListenAddress() string
	GetUpstreamStats() map[string]interface{}
	StartServer(ctx context.Context) error
	StopServer() error
	GetStatus() interface{}            // Returns server status for display
	StatusChannel() <-chan interface{} // Channel for status updates
	EventsChannel() <-chan internalRuntime.Event

	// Quarantine management methods
	GetQuarantinedServers() ([]map[string]interface{}, error)

	// Server management methods for tray menu
	EnableServer(serverName string, enabled bool) error
	QuarantineServer(serverName string, quarantined bool) error
	GetAllServers() ([]map[string]interface{}, error)
	SetListenAddress(addr string, persist bool) error
	SuggestAlternateListen(baseAddr string) (string, error)

	// Config management for file watching
	ReloadConfiguration() error
	GetConfigPath() string
	GetLogDir() string

	// OAuth control. signInURL echoes health.sign_in_url once the user agreed
	// to open it; empty for an OAuth sign-in.
	TriggerOAuthLogin(serverName, signInURL string) error

	// Profile switcher (Profiles v2 T5). The tray holds no state — it reads the
	// configured profiles and the server-level default active profile from the
	// core, and writes the active profile back, all via REST.
	GetProfiles() ([]ProfileInfo, error)
	GetActiveProfile() (string, error)
	SetActiveProfile(name string) error
}

// App represents the system tray application
type App struct {
	server    ServerInterface
	apiClient interface {
		OpenWebUI() error
		OpenWebUIPath(string) error
	} // API client for web UI access (optional)
	logger   *zap.SugaredLogger
	version  string
	shutdown func()

	connectionState   ConnectionState
	connectionStateMu sync.RWMutex
	instrumentation   instrumentation

	statusMu      sync.RWMutex
	statusTitle   string
	statusTooltip string

	// Menu items for dynamic updates
	statusItem *systray.MenuItem
	// startStopItem removed - tray doesn't directly control core lifecycle
	upstreamServersMenu *systray.MenuItem
	quarantineMenu      *systray.MenuItem
	profileMenu         *systray.MenuItem
	portConflictMenu    *systray.MenuItem
	portConflictInfo    *systray.MenuItem
	portConflictRetry   *systray.MenuItem
	portConflictAuto    *systray.MenuItem
	portConflictCopy    *systray.MenuItem
	portConflictConfig  *systray.MenuItem

	// Managers for proper synchronization
	stateManager *ServerStateManager
	menuManager  *MenuManager
	syncManager  *SynchronizationManager

	// Autostart manager
	autostartManager *AutostartManager
	autostartItem    *systray.MenuItem

	// Update notification menu item (hidden until update is available)
	updateMenuItem   *systray.MenuItem
	updateAvailable  bool
	latestVersion    string
	latestReleaseURL string
	updateCheckMu    sync.RWMutex

	// selfUpdateFunc, when non-nil, replaces the legacy GitHub self-update flow
	// that runs after the core-API update-check gate. Tests inject it to assert
	// whether the network path runs once the gate passes; production leaves it
	// nil so performSelfUpdate runs.
	selfUpdateFunc func()

	// applyUpdateFn, when non-nil, replaces the real binary swap
	// (update.Apply). Tests inject it to observe whether the self-update path
	// would have installed an artifact; production leaves it nil.
	applyUpdateFn func(io.Reader, update.Options) error

	// Config path for opening from menu
	configPath string

	// Context for background operations
	ctx    context.Context
	cancel context.CancelFunc

	// Menu tracking fields for dynamic updates
	coreMenusReady    bool                         // Track if core menu items are ready
	lastServerList    []string                     // Track last known server list for change detection
	serverMenus       map[string]*systray.MenuItem // Track server menu items
	serverActionMenus map[string]*systray.MenuItem // Track server action menu items

	// Quarantine menu tracking fields
	lastQuarantineList    []string                     // Track last known quarantine list for change detection
	quarantineServerMenus map[string]*systray.MenuItem // Track quarantine server menu items
	portConflictActive    bool
	portConflictAddress   string
	portConflictSuggested string
}

// New creates a new tray application
func New(server ServerInterface, logger *zap.SugaredLogger, version string, shutdown func()) *App {
	return NewWithAPIClient(server, nil, logger, version, shutdown)
}

// NewWithAPIClient creates a new tray application with an API client for web UI access
func NewWithAPIClient(server ServerInterface, apiClient interface {
	OpenWebUI() error
	OpenWebUIPath(string) error
}, logger *zap.SugaredLogger, version string, shutdown func()) *App {
	app := &App{
		server:          server,
		apiClient:       apiClient,
		logger:          logger,
		version:         version,
		shutdown:        shutdown,
		connectionState: ConnectionStateInitializing,
		statusTitle:     "Status: Initializing...",
		statusTooltip:   "mcpproxy tray is starting",
	}

	app.instrumentation = newInstrumentation(app)

	// Initialize managers (will be fully set up in onReady)
	app.stateManager = NewServerStateManager(server, logger)

	// Initialize autostart manager
	if autostartManager, err := NewAutostartManager(); err != nil {
		logger.Warn("Failed to initialize autostart manager", zap.Error(err))
	} else {
		app.autostartManager = autostartManager
	}

	// Initialize menu tracking maps
	app.serverMenus = make(map[string]*systray.MenuItem)
	app.serverActionMenus = make(map[string]*systray.MenuItem)
	app.quarantineServerMenus = make(map[string]*systray.MenuItem)
	app.lastServerList = []string{}
	app.lastQuarantineList = []string{}

	return app
}

// SetConnectionState updates the tray's view of the core connectivity status.
func (a *App) SetConnectionState(state ConnectionState) {
	a.connectionStateMu.Lock()
	a.connectionState = state
	a.connectionStateMu.Unlock()
	a.logger.Debug("Updated connection state", zap.String("state", string(state)))
	a.instrumentation.NotifyConnectionState(state)

	// Update sync manager connection state - only sync when fully connected
	if a.syncManager != nil {
		connected := (state == ConnectionStateConnected)
		a.syncManager.SetConnected(connected)
	}

	if !a.coreMenusReady || a.statusItem == nil {
		return
	}

	a.applyConnectionStateToUI(state)
}

// getConnectionState returns the last observed connection state.
func (a *App) getConnectionState() ConnectionState {
	a.connectionStateMu.RLock()
	defer a.connectionStateMu.RUnlock()
	return a.connectionState
}

// ObserveConnectionState wires a channel of connection states into the tray UI.
func (a *App) ObserveConnectionState(ctx context.Context, states <-chan ConnectionState) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case state, ok := <-states:
				if !ok {
					a.SetConnectionState(ConnectionStateDisconnected)
					return
				}
				a.SetConnectionState(state)
			}
		}
	}()
}

// applyConnectionStateToUI mutates tray widgets to reflect the provided connection state.
func (a *App) applyConnectionStateToUI(state ConnectionState) {
	if a.statusItem == nil {
		return
	}

	var statusText string
	var tooltip string

	switch state {
	case ConnectionStateInitializing:
		statusText = "Status: Initializing..."
		tooltip = "mcpproxy tray is starting"
	case ConnectionStateStartingCore:
		statusText = "Status: Launching core..."
		tooltip = "Starting mcpproxy core process"
	case ConnectionStateConnecting:
		statusText = "Status: Connecting to core..."
		tooltip = "Waiting for core API to become reachable"
	case ConnectionStateReconnecting:
		statusText = "Status: Reconnecting..."
		tooltip = "Reconnecting to the core runtime"
	case ConnectionStateDisconnected:
		statusText = "Status: Core unavailable"
		tooltip = "Tray cannot reach the core runtime"
	case ConnectionStateAuthError:
		statusText = "Status: Authentication error"
		tooltip = "Core is running but API key authentication failed"
	// ADD: Detailed error state messages with actionable instructions
	case ConnectionStateErrorPortConflict:
		statusText = "Status: Port conflict"
		tooltip = "Port 8080 already in use. Kill other mcpproxy instance or change port in config."
	case ConnectionStateErrorDBLocked:
		statusText = "Status: Database locked"
		tooltip = "Database locked by another mcpproxy instance. Kill other instance with: pkill mcpproxy"
	case ConnectionStateErrorDocker:
		statusText = "Status: Docker unavailable"
		tooltip = "Docker Desktop is paused or unavailable. Resume Docker and retry."
	case ConnectionStateErrorConfig:
		statusText = "Status: Configuration error"
		tooltip = "Invalid configuration file. Fix ~/.mcpproxy/mcp_config.json and restart."
	case ConnectionStateErrorGeneral:
		statusText = "Status: Core startup failed"
		tooltip = "Core failed to start. Check ~/Library/Logs/mcpproxy/main.log for details."
	case ConnectionStateFailed:
		statusText = "Status: Failed"
		tooltip = "Core failed to start after multiple attempts"
	case ConnectionStateConnected:
		statusText = "Status: Connected"
		tooltip = "Core runtime is responding"
	default:
		statusText = "Status: Unknown"
		tooltip = "Core connection state is unknown"
	}

	a.statusItem.SetTitle(statusText)
	a.statusItem.SetTooltip(tooltip)
	systray.SetTooltip(tooltip)
	a.statusMu.Lock()
	a.statusTitle = statusText
	a.statusTooltip = tooltip
	a.statusMu.Unlock()

	if state != ConnectionStateConnected {
		a.hidePortConflictMenu()
	}

	// Note: startStopItem removed - no longer needed in new architecture

	a.instrumentation.NotifyConnectionState(state)
	a.instrumentation.NotifyStatus()
}

// Run starts the system tray application
func (a *App) Run(ctx context.Context) error {
	a.logger.Info("Starting system tray application")
	a.ctx, a.cancel = context.WithCancel(ctx)
	defer a.cancel()
	a.instrumentation.Start(a.ctx)

	if a.server != nil {
		a.configPath = a.server.GetConfigPath()
	}

	// Start background auto-update checker (daily)
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				a.checkForUpdates()
			case <-ctx.Done():
				return
			}
		}
	}()

	// Start background status updater (every 5 seconds for more responsive UI)
	// Wait for menu initialization to complete before starting updates
	go func() {
		a.logger.Debug("Waiting for core menu items to be initialized...")
		// Wait for menu items to be initialized using the flag
		for !a.coreMenusReady {
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(100 * time.Millisecond) // Check every 100ms
			}
		}

		a.logger.Debug("Core menu items ready, starting status updater")
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				a.updateStatus()
			case <-ctx.Done():
				return
			}
		}
	}()

	// Listen for real-time status updates
	if a.server != nil {
		a.logger.Debug("Starting status and runtime event listeners")
		go a.consumeStatusUpdates()

		if eventsCh := a.server.EventsChannel(); eventsCh != nil {
			go a.consumeRuntimeEvents(eventsCh)
		}
	}

	// Monitor context cancellation and quit systray when needed
	go func() {
		<-ctx.Done()
		a.logger.Info("Context cancelled, quitting systray")
		a.cleanup()
		systray.Quit()
	}()

	// Start systray - this is a blocking call that must run on main thread
	systray.Run(a.onReady, a.onExit)

	return ctx.Err()
}

// cleanup performs cleanup operations
func (a *App) cleanup() {
	a.instrumentation.Shutdown()
	a.cancel()
}

// Quit exits the system tray application
func (a *App) Quit() {
	systray.Quit()
}

func (a *App) consumeStatusUpdates() {
	statusCh := a.server.StatusChannel()
	if statusCh == nil {
		return
	}

	a.logger.Debug("Waiting for core menu items before processing real-time status updates...")
	for !a.coreMenusReady {
		select {
		case <-a.ctx.Done():
			return
		default:
			time.Sleep(100 * time.Millisecond)
		}
	}

	a.logger.Debug("Core menu items ready, starting real-time status updates")
	for {
		select {
		case status, ok := <-statusCh:
			if !ok {
				a.logger.Debug("Status channel closed; stopping status updates listener")
				return
			}
			a.updateStatusFromData(status)
		case <-a.ctx.Done():
			return
		}
	}
}

func (a *App) consumeRuntimeEvents(eventsCh <-chan internalRuntime.Event) {
	if eventsCh == nil {
		return
	}

	a.logger.Debug("Waiting for core menu items before processing runtime events...")
	for !a.coreMenusReady {
		select {
		case <-a.ctx.Done():
			return
		default:
			time.Sleep(100 * time.Millisecond)
		}
	}

	a.logger.Debug("Core menu items ready, starting runtime event listener")
	for {
		select {
		case evt, ok := <-eventsCh:
			if !ok {
				a.logger.Debug("Runtime events channel closed; stopping listener")
				return
			}
			a.handleRuntimeEvent(evt)
		case <-a.ctx.Done():
			return
		}
	}
}

func (a *App) handleRuntimeEvent(evt internalRuntime.Event) {
	switch evt.Type {
	case internalRuntime.EventTypeServersChanged, internalRuntime.EventTypeConfigReloaded:
		if evt.Payload != nil {
			a.logger.Debug("Processing runtime event",
				zap.String("type", string(evt.Type)),
				zap.Any("payload", evt.Payload))
		} else {
			a.logger.Debug("Processing runtime event", zap.String("type", string(evt.Type)))
		}

		if a.syncManager != nil {
			if err := a.syncManager.SyncNow(); err != nil {
				a.logger.Error("Failed to synchronize menus after runtime event", zap.Error(err))
			}
		}

		a.updateStatus()
	default:
		// Ignore other event types for now but log at debug for visibility
		a.logger.Debug("Ignoring runtime event", zap.String("type", string(evt.Type)))
	}
}

func (a *App) onReady() {
	// Use .ico format on Windows for better compatibility, PNG on other platforms
	var iconData []byte
	if runtime.GOOS == osWindows {
		iconData = iconDataICO
	} else {
		iconData = iconDataPNG
	}

	systray.SetIcon(iconData)
	// On macOS, also set as template icon for better system integration
	if runtime.GOOS == osDarwin {
		systray.SetTemplateIcon(iconData, iconData)
	}
	a.updateTooltip()

	// --- Initialize Menu Items ---
	a.logger.Debug("Initializing tray menu items")

	// Version display at the top of the menu (always visible, non-clickable)
	versionItem := systray.AddMenuItem(fmt.Sprintf("MCPProxy %s", a.version), "Current version")
	versionItem.Disable() // Disabled as it's just for display
	systray.AddSeparator()

	a.statusItem = systray.AddMenuItem("Status: Initializing...", "Proxy server status")
	a.statusItem.Disable() // Initially disabled as it's just for display
	// Note: startStopItem removed - tray doesn't directly control core lifecycle
	// Users should quit tray to restart (when tray manages core) or use CLI (when core is independent)
	a.applyConnectionStateToUI(a.getConnectionState())

	// Port conflict resolution submenu (hidden until needed)
	a.portConflictMenu = systray.AddMenuItem("Resolve port conflict", "Actions to resolve listen port issues")
	a.portConflictInfo = a.portConflictMenu.AddSubMenuItem("Waiting for status...", "Port conflict details")
	a.portConflictInfo.Disable()
	a.portConflictRetry = a.portConflictMenu.AddSubMenuItem("Retry starting MCPProxy", "Attempt to start MCPProxy on the configured port")
	a.portConflictAuto = a.portConflictMenu.AddSubMenuItem("Use next available port", "Automatically select an available port")
	a.portConflictCopy = a.portConflictMenu.AddSubMenuItem("Copy MCP URL", "Copy the MCP connection URL to the clipboard")
	a.portConflictConfig = a.portConflictMenu.AddSubMenuItem("Open config directory", "Edit the configuration manually")
	a.portConflictMenu.Hide()
	a.portConflictRetry.Disable()
	a.portConflictAuto.Disable()
	a.portConflictCopy.Disable()
	a.portConflictConfig.Disable()

	// Mark core menu items as ready - this will release waiting goroutines
	a.coreMenusReady = true
	a.logger.Debug("Core menu items initialized successfully - background processes can now start")
	// Reapply the last known connection state now that UI widgets exist.
	a.applyConnectionStateToUI(a.getConnectionState())
	systray.AddSeparator()

	// --- Upstream & Quarantine Menus ---
	a.upstreamServersMenu = systray.AddMenuItem("Upstream Servers", "Manage upstream servers")
	a.quarantineMenu = systray.AddMenuItem("Security Quarantine", "Manage quarantined servers")

	// --- Profile Switcher (Profiles v2 T5) ---
	a.profileMenu = systray.AddMenuItem("Profile: All servers", "Switch the active tool-discovery profile")
	systray.AddSeparator()

	// --- Initialize Managers ---
	a.menuManager = NewMenuManager(a.upstreamServersMenu, a.quarantineMenu, a.profileMenu, a.logger)
	a.syncManager = NewSynchronizationManager(a.stateManager, a.server, a.menuManager, a.logger)
	a.syncManager.SetOnSync(func() {
		a.instrumentation.NotifyMenus()
	})

	// Set initial connection state on sync manager
	// This ensures sync works when connecting to existing core (not launched by tray)
	currentState := a.getConnectionState()
	connected := (currentState == ConnectionStateConnected)
	a.syncManager.SetConnected(connected)
	a.logger.Info("Tray menus initialized; starting synchronization managers",
		zap.String("initial_state", string(currentState)),
		zap.Bool("sync_enabled", connected))

	a.instrumentation.NotifyMenus()

	// --- Set Action Callback ---
	// Centralized action handler for all menu-driven server actions
	a.menuManager.SetActionCallback(a.handleServerAction)

	// --- Other Menu Items ---
	// Update notification menu item (hidden until update is available)
	a.updateMenuItem = systray.AddMenuItem("Update available", "A new version is available")
	a.updateMenuItem.Hide() // Hidden by default, shown when update is detected

	openConfigItem := systray.AddMenuItem("Open config dir", "Open the configuration directory")
	openLogsItem := systray.AddMenuItem("Open logs dir", "Open the logs directory")

	// Add Web Control Panel menu item if API client is available
	var openWebUIItem *systray.MenuItem
	if a.apiClient != nil {
		openWebUIItem = systray.AddMenuItem("Open Web Control Panel", "Open the web control panel in your browser")
	}
	systray.AddSeparator()

	// --- Autostart Menu Item (macOS only) ---
	if runtime.GOOS == osDarwin && a.autostartManager != nil {
		a.autostartItem = systray.AddMenuItem("Start at Login", "Start mcpproxy automatically when you log in")
		a.updateAutostartMenuItem()
		systray.AddSeparator()
	}

	quitItem := systray.AddMenuItem("Quit", "Quit the application")

	// --- Set Initial State & Start Sync ---
	a.updateStatus()

	a.syncManager.Start()
	a.logger.Info("Tray synchronization loop started")

	go func() {
		if err := a.syncManager.SyncNow(); err != nil {
			a.logger.Error("Initial menu sync failed", zap.Error(err))
		}
	}()

	// --- Click Handlers ---
	if a.portConflictRetry != nil {
		retryCh := a.portConflictRetry.ClickedCh
		go func() {
			for {
				select {
				case <-retryCh:
					go a.handlePortConflictRetry()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	if a.portConflictAuto != nil {
		autoCh := a.portConflictAuto.ClickedCh
		go func() {
			for {
				select {
				case <-autoCh:
					go a.handlePortConflictAuto()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	if a.portConflictCopy != nil {
		copyCh := a.portConflictCopy.ClickedCh
		go func() {
			for {
				select {
				case <-copyCh:
					go a.handlePortConflictCopy()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	if a.portConflictConfig != nil {
		configCh := a.portConflictConfig.ClickedCh
		go func() {
			for {
				select {
				case <-configCh:
					a.openConfigDir()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	// Update menu item click handler - opens the GitHub releases page
	if a.updateMenuItem != nil {
		updateCh := a.updateMenuItem.ClickedCh
		go func() {
			for {
				select {
				case <-updateCh:
					a.openUpdateReleasePage()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	// Start background update checker
	go a.startUpdateChecker()

	if openConfigItem != nil {
		openConfigCh := openConfigItem.ClickedCh
		go func() {
			for {
				select {
				case <-openConfigCh:
					a.openConfigDir()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	if openLogsItem != nil {
		openLogsCh := openLogsItem.ClickedCh
		go func() {
			for {
				select {
				case <-openLogsCh:
					a.openLogsDir()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	if quitItem != nil {
		quitCh := quitItem.ClickedCh
		go func() {
			for {
				select {
				case <-quitCh:
					a.logger.Info("Quit item clicked, shutting down")
					if a.shutdown != nil {
						a.shutdown()
						select {
						case <-a.ctx.Done():
							a.logger.Info("Tray context cancelled, quit handler exiting")
						case <-time.After(shutdown.Tray + 15*time.Second): // above the limits for stopping the core
							a.logger.Warn("Tray shutdown timed out, forcing systray quit")
							systray.Quit()
						}
					} else {
						systray.Quit()
					}
					return
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	// --- Web UI Click Handler (separate goroutine if available) ---
	if openWebUIItem != nil {
		go func() {
			for {
				select {
				case <-openWebUIItem.ClickedCh:
					a.handleOpenWebUI()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	// --- Autostart Click Handler (separate goroutine for macOS) ---
	if runtime.GOOS == osDarwin && a.autostartItem != nil {
		go func() {
			for {
				select {
				case <-a.autostartItem.ClickedCh:
					a.handleAutostartToggle()
				case <-a.ctx.Done():
					return
				}
			}
		}()
	}

	a.logger.Info("System tray is ready - menu items fully initialized")
}

// updateTooltip updates the tooltip based on the server's running state
func (a *App) updateTooltip() {
	if a.getConnectionState() != ConnectionStateConnected {
		// Connection state handler already set an appropriate tooltip.
		return
	}

	if a.server == nil {
		systray.SetTooltip("mcpproxy core not attached")
		return
	}

	// Get full status and use comprehensive tooltip
	statusData := a.server.GetStatus()
	if status, ok := statusData.(map[string]interface{}); ok {
		a.updateTooltipFromStatusData(status)
	} else {
		// Fallback to basic tooltip if status format is unexpected
		if a.server.IsRunning() {
			systray.SetTooltip(fmt.Sprintf("mcpproxy is running on %s", a.server.GetListenAddress()))
		} else {
			systray.SetTooltip("mcpproxy is stopped")
		}
	}
}

// updateStatusFromData updates menu items based on real-time status data from the server
func (a *App) updateStatusFromData(statusData interface{}) {
	// Handle different status data formats
	var status map[string]interface{}
	var ok bool

	switch v := statusData.(type) {
	case map[string]interface{}:
		status = v
		ok = true
	case server.Status:
		// Convert Status struct to map for consistent handling
		status = map[string]interface{}{
			"running":     a.server != nil && a.server.IsRunning(),
			"listen_addr": "",
			"phase":       v.Phase,
			"message":     v.Message,
		}
		if a.server != nil {
			status["listen_addr"] = a.server.GetListenAddress()
		}
		ok = true
	default:
		// Try to handle basic server state even with unexpected format
		a.logger.Debug("Received status data in unexpected format, using fallback",
			zap.String("type", fmt.Sprintf("%T", statusData)))

		// Fallback to basic server state
		if a.server != nil {
			status = map[string]interface{}{
				"running":     a.server.IsRunning(),
				"listen_addr": a.server.GetListenAddress(),
				"phase":       "Unknown",
				"message":     "Status format unknown",
			}
			ok = true
		} else {
			// No server available, can't determine status
			return
		}
	}

	if !ok {
		a.logger.Warn("Unable to process status data, skipping update")
		return
	}

	// Check if core menu items are ready to prevent nil pointer dereference
	if !a.coreMenusReady {
		a.logger.Debug("Core menu items not ready yet, skipping status update from data")
		return
	}

	if a.getConnectionState() != ConnectionStateConnected {
		a.logger.Debug("Skipping runtime status update; core not in connected state")
		return
	}

	// Debug logging to track status updates
	running, _ := status["running"].(bool)
	phase, _ := status["phase"].(string)
	message, _ := status["message"].(string)
	listenAddr, _ := status["listen_addr"].(string)
	serverRunning := a.server != nil && a.server.IsRunning()
	// IMPORTANT: Only use listen_addr from SSE status (source of truth from core /api/v1/info)
	// Do NOT fall back to a.server.GetListenAddress() as it may be stale/wrong

	lowerMessage := strings.ToLower(message)
	portConflict := phase == phaseError && strings.Contains(lowerMessage, "port") && strings.Contains(lowerMessage, "in use")

	a.logger.Debug("Updating tray status",
		zap.Bool("status_running", running),
		zap.Bool("server_is_running", serverRunning),
		zap.String("phase", phase),
		zap.Bool("port_conflict", portConflict),
		zap.Any("status_data", status))

	// Treat either SSE running flag or RPC running flag as authoritative.
	actuallyRunning := running || serverRunning

	if portConflict {
		a.showPortConflictMenu(listenAddr, message)
	} else {
		a.hidePortConflictMenu()
	}

	if actuallyRunning {
		title := "Status: Running"
		if listenAddr != "" {
			title = fmt.Sprintf("Status: Running (%s)", listenAddr)
		}
		a.statusItem.SetTitle(title)
		a.statusMu.Lock()
		a.statusTitle = title
		a.statusMu.Unlock()
		// Note: startStopItem visibility is now managed by applyConnectionStateToUI
		// based on ConnectionState, not server running status
		a.logger.Debug("Set tray to running state")
	} else {
		title := "Status: Stopped"
		if phase == phaseError {
			title = "Status: Error"
			if portConflict && listenAddr != "" {
				title = fmt.Sprintf("Status: Port conflict (%s)", listenAddr)
			}
		}
		a.statusItem.SetTitle(title)
		a.statusMu.Lock()
		a.statusTitle = title
		a.statusMu.Unlock()
		// Note: startStopItem visibility is now managed by applyConnectionStateToUI
		// based on ConnectionState, not server running status
		a.logger.Debug("Set tray to non-running state", zap.String("phase", phase))
	}

	// Update tooltip
	a.updateTooltipFromStatusData(status)
	a.instrumentation.NotifyStatus()

	// Update server menus using the manager (only if server is running)
	if a.syncManager != nil {
		if actuallyRunning {
			a.syncManager.SyncDelayed()
		} else {
			a.logger.Debug("Server stopped, preserving menu state with disconnected status")
		}
	}
}

// updateTooltipFromStatusData updates the tray tooltip from status data map
func (a *App) updateTooltipFromStatusData(status map[string]interface{}) {
	if a.getConnectionState() != ConnectionStateConnected {
		return
	}

	running, _ := status["running"].(bool)
	phase, _ := status["phase"].(string)
	message, _ := status["message"].(string)

	if !running {
		tooltip := "mcpproxy is stopped"
		if phase == phaseError {
			if strings.TrimSpace(message) != "" {
				tooltip = fmt.Sprintf("mcpproxy error: %s", message)
			} else {
				tooltip = "mcpproxy encountered an error while starting"
			}
		}
		systray.SetTooltip(tooltip)
		a.statusMu.Lock()
		a.statusTooltip = tooltip
		a.statusMu.Unlock()
		return
	}

	// Build comprehensive tooltip for running server
	listenAddr, _ := status["listen_addr"].(string)
	toolsIndexed, _ := status["tools_indexed"].(int)

	// Get upstream stats for connected servers and total tools
	upstreamStats, _ := status["upstream_stats"].(map[string]interface{})

	var connectedServers, totalServers, totalTools int
	if upstreamStats != nil {
		if connected, ok := upstreamStats["connected_servers"].(int); ok {
			connectedServers = connected
		}
		if total, ok := upstreamStats["total_servers"].(int); ok {
			totalServers = total
		}
		if tools, ok := upstreamStats["total_tools"].(int); ok {
			totalTools = tools
		}
	}

	// Build multi-line tooltip with comprehensive information
	var tooltipLines []string

	// Main status line
	tooltipLines = append(tooltipLines, fmt.Sprintf("mcpproxy (%s) - %s", phase, listenAddr))

	// Server connection status
	if totalServers > 0 {
		tooltipLines = append(tooltipLines, fmt.Sprintf("Servers: %d/%d connected", connectedServers, totalServers))
	} else {
		tooltipLines = append(tooltipLines, "Servers: none configured")
	}

	// Tool count - this is the key information the user wanted
	if totalTools > 0 {
		tooltipLines = append(tooltipLines, fmt.Sprintf("Tools: %d available", totalTools))
	} else if toolsIndexed > 0 {
		// Fallback to indexed count if total tools not available
		tooltipLines = append(tooltipLines, fmt.Sprintf("Tools: %d indexed", toolsIndexed))
	} else {
		tooltipLines = append(tooltipLines, "Tools: none available")
	}

	tooltip := strings.Join(tooltipLines, "\n")
	systray.SetTooltip(tooltip)
	a.statusMu.Lock()
	a.statusTooltip = tooltip
	a.statusMu.Unlock()
}

// updateStatus updates the status menu item and tooltip
func (a *App) updateStatus() {
	if a.server == nil {
		return
	}

	// Check if core menu items are ready
	if !a.coreMenusReady {
		a.logger.Debug("Core menu items not ready yet, skipping status update")
		return
	}

	statusData := a.server.GetStatus()
	a.updateStatusFromData(statusData)
}

// handleStartStop - REMOVED
// In the new architecture, tray doesn't directly control the core process lifecycle.
// The state machine in cmd/mcpproxy-tray/main.go manages the core process.
// Users should:
// - Quit tray to restart (when tray manages core)
// - Use CLI to restart (when core is independent)

// onExit is called when the application is quitting
func (a *App) onExit() {
	a.logger.Info("Tray application exiting")
	a.cleanup()
	if a.cancel != nil {
		a.cancel()
	}
}

// checkForUpdates gates the tray's legacy GitHub self-update check on the
// core's decision, then runs it. Per the tray-holds-no-state rule the tray must
// never read mcp_config.json itself; instead it asks the core (via the same
// /api/v1/info endpoint checkUpdateFromAPI uses) whether update checking is on.
// The core's update_check config is thus the single source of truth (Spec 079
// FR-015). The environment kill-switch MCPPROXY_DISABLE_AUTO_UPDATE is checked
// first and wins regardless (FR-014 precedence: env > config).
func (a *App) checkForUpdates() {
	// Check if auto-update is disabled by environment variable
	if os.Getenv("MCPPROXY_DISABLE_AUTO_UPDATE") == trueStr {
		a.logger.Info("Auto-update disabled by environment variable")
		return
	}

	// Ask the core whether an update check should run. The core omits the
	// update object when update_check.enabled=false (or when no update exists),
	// so its answer gates this tray-owned GitHub check without the tray reading
	// the config file.
	info, reachable := a.fetchCoreUpdateInfo()
	if !reachable {
		// Core unreachable: skip this tick rather than fall open to a network
		// check the operator may have disabled via config. The 24h ticker
		// retries; env kill-switch semantics are unchanged.
		a.logger.Debug("Core unreachable for update-check gate; skipping tray self-update check this tick")
		return
	}
	if info == nil {
		// Core answered but omitted the update object: update checking is
		// disabled (update_check.enabled=false, Spec 079 FR-015) or no update
		// exists. Either way the tray must not run its own network check.
		a.logger.Info("Update checking disabled or no update reported by core; skipping tray self-update check")
		return
	}

	if a.selfUpdateFunc != nil {
		a.selfUpdateFunc()
		return
	}
	a.performSelfUpdate()
}

// performSelfUpdate runs the legacy tray-owned GitHub self-update flow (asset
// resolution + download/apply). It only runs after checkForUpdates confirms via
// the core that update checking is enabled. Full FR-001a convergence onto the
// core's resolved asset is out of scope; the GitHub resolution stays here.
func (a *App) performSelfUpdate() {
	// Disable auto-update for app bundles by default (DMG installation should be manual)
	if a.isAppBundle() && os.Getenv("MCPPROXY_UPDATE_APP_BUNDLE") != trueStr {
		a.logger.Info("Auto-update disabled for app bundle installations (use DMG for updates)")
		return
	}

	// Check if notification-only mode is enabled
	notifyOnly := os.Getenv("MCPPROXY_UPDATE_NOTIFY_ONLY") == trueStr

	a.statusItem.SetTitle("Checking for updates...")
	defer a.updateStatus() // Restore original status after check

	release, err := a.getLatestRelease()
	if err != nil {
		a.logger.Error("Failed to get latest release", zap.Error(err))
		return
	}

	latestVersion := strings.TrimPrefix(release.TagName, "v")
	if semver.Compare("v"+a.version, "v"+latestVersion) >= 0 {
		a.logger.Info("You are running the latest version", zap.String("version", a.version))
		return
	}

	if notifyOnly {
		a.logger.Info("Update available - notification only mode",
			zap.String("current", a.version),
			zap.String("latest", latestVersion),
			zap.String("url", fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, release.TagName)))

		// You could add desktop notification here if desired
		a.statusItem.SetTitle(fmt.Sprintf("Update available: %s", latestVersion))
		return
	}

	assetName, downloadURL, err := a.findAsset(release)
	if err != nil {
		a.logger.Error("Failed to find asset for your system", zap.Error(err))
		return
	}

	if err := a.downloadAndApplyUpdate(release, assetName, downloadURL); err != nil {
		a.logger.Error("Update failed", zap.Error(err))
	}
}

// includePrereleases reports whether this tray build may be offered a
// prerelease. The running build's own version is authoritative: a stable
// build is never offered an RC (even with the env flag set — a stale opt-in
// must not resurrect RC offers), while an RC build tracks the rc channel. A
// dev/unstamped build honors the env opt-in so local testing can exercise it.
// Mirrors internal/updatecheck.Checker.IncludePrereleases.
func (a *App) includePrereleases() bool {
	v := a.version
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if semver.IsValid(v) {
		return semver.Prerelease(v) != ""
	}
	return os.Getenv("MCPPROXY_ALLOW_PRERELEASE_UPDATES") == trueStr
}

// getLatestRelease fetches the latest release information from GitHub
func (a *App) getLatestRelease() (*GitHubRelease, error) {
	// Check if prerelease updates are allowed (build-identity authoritative)
	allowPrerelease := a.includePrereleases()

	if allowPrerelease {
		// Get all releases and find the latest (including prereleases)
		return a.getLatestReleaseIncludingPrereleases()
	}

	// Default behavior: get latest stable release only
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases/latest", repo)
	var release GitHubRelease
	if err := fetchJSON(url, maxReleaseJSONBytes, &release); err != nil {
		return nil, err
	}
	return &release, nil
}

// getLatestReleaseIncludingPrereleases fetches the latest release including prereleases
func (a *App) getLatestReleaseIncludingPrereleases() (*GitHubRelease, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/releases", repo)
	var releases []GitHubRelease
	if err := fetchJSON(url, maxReleaseJSONBytes, &releases); err != nil {
		return nil, err
	}

	if len(releases) == 0 {
		return nil, fmt.Errorf("no releases found")
	}

	// Return the first release (GitHub returns them sorted by creation date, newest first)
	return &releases[0], nil
}

// findAssetURL finds the correct asset URL for the current system.
func (a *App) findAssetURL(release *GitHubRelease) (string, error) {
	_, url, err := a.findAsset(release)
	return url, err
}

// findAsset resolves both the asset NAME and its download URL for the current
// system. The name is what checksums.txt keys its digests by, so callers must
// verify against the name actually selected here rather than rederiving one:
// the "latest-*" aliases and the versioned archives have different digests.
func (a *App) findAsset(release *GitHubRelease) (name, url string, err error) {
	// Check if this is a Homebrew installation to avoid conflicts
	if a.isHomebrewInstallation() {
		return "", "", fmt.Errorf("auto-update disabled for Homebrew installations - use 'brew upgrade mcpproxy' instead")
	}

	// Determine file extension based on platform
	var extension string
	switch runtime.GOOS {
	case osWindows:
		extension = assetZipExt
	default: // macOS, Linux
		extension = assetTarGzExt
	}

	// Try latest assets first (for website integration)
	latestSuffix := fmt.Sprintf("latest-%s-%s%s", runtime.GOOS, runtime.GOARCH, extension)
	for _, asset := range release.Assets {
		if strings.HasSuffix(asset.Name, latestSuffix) {
			return asset.Name, asset.BrowserDownloadURL, nil
		}
	}

	// Fallback to versioned assets
	versionedSuffix := fmt.Sprintf("-%s-%s%s", runtime.GOOS, runtime.GOARCH, extension)
	for _, asset := range release.Assets {
		if strings.HasSuffix(asset.Name, versionedSuffix) {
			return asset.Name, asset.BrowserDownloadURL, nil
		}
	}

	return "", "", fmt.Errorf("no suitable asset found for %s-%s (tried %s and %s)",
		runtime.GOOS, runtime.GOARCH, latestSuffix, versionedSuffix)
}

// isHomebrewInstallation checks if this is a Homebrew installation.
// Self-update is suppressed for Homebrew installs so it never conflicts with
// the package manager (Spec 079 FR-011).
func (a *App) isHomebrewInstallation() bool {
	execPath, err := os.Executable()
	if err != nil {
		return false
	}

	return isHomebrewPath(execPath)
}

// isHomebrewPath reports whether the executable path belongs to a Homebrew
// prefix. Symlinks are resolved first: on Intel macs the binary is exposed as
// /usr/local/bin/mcpproxy-tray, a symlink into /usr/local/Cellar/…, which the
// raw-path checks would miss (Spec 079 US2 gap fix).
func isHomebrewPath(execPath string) bool {
	if resolved, err := filepath.EvalSymlinks(execPath); err == nil && resolved != "" {
		execPath = resolved
	}

	return strings.Contains(execPath, "/opt/homebrew/") ||
		strings.Contains(execPath, "/usr/local/Homebrew/") ||
		strings.Contains(execPath, "/usr/local/Cellar/") ||
		strings.Contains(execPath, "/home/linuxbrew/")
}

// isAppBundle checks if running from macOS app bundle
func (a *App) isAppBundle() bool {
	if runtime.GOOS != osDarwin {
		return false
	}

	execPath, err := os.Executable()
	if err != nil {
		return false
	}

	return strings.Contains(execPath, ".app/Contents/MacOS/")
}

// maxUpdateDownloadBytes bounds a single downloaded release artifact. The
// archives are ~30-90 MB; the cap exists so a hostile or broken response
// cannot fill the disk before verification would have rejected it.
const maxUpdateDownloadBytes = 512 << 20

// checksumsAssetName is the sha256sum-format manifest every release publishes
// beside its artifacts (.github/workflows/release.yml and prerelease.yml both
// generate it over every file in release-files/).
const checksumsAssetName = "checksums.txt"

// applyUpdate performs the binary swap. Tests inject applyUpdateFn so the
// gating logic can be exercised without rewriting the test binary.
func (a *App) applyUpdate(r io.Reader, opts update.Options) error {
	if a.applyUpdateFn != nil {
		return a.applyUpdateFn(r, opts)
	}
	return update.Apply(r, opts)
}

// maxReleaseJSONBytes bounds a GitHub releases API response. The all-releases
// listing (prerelease channel) is the largest; 8 MiB is far above a real page.
const maxReleaseJSONBytes = 8 << 20

// maxChecksumsDownloadBytes bounds the checksums.txt download. It matches the
// parser's own ceiling in internal/updatecheck.
const maxChecksumsDownloadBytes = 4 << 20

// Shared HTTP clients for the updater. http.Get uses the default client, which
// has no timeout, so a stalled GitHub/CDN connection would hang the update
// goroutine forever. Variables so tests can substitute short timeouts.
var (
	updateAPIClient      = &http.Client{Timeout: 30 * time.Second}
	updateDownloadClient = &http.Client{Timeout: 15 * time.Minute}
)

// fetchJSON GETs url and decodes at most maxBytes of JSON into v. A non-200
// status or a body larger than maxBytes is an error.
func fetchJSON(url string, maxBytes int64, v any) error {
	resp, err := updateAPIClient.Get(url) // #nosec G107 -- URL is constructed from known repo constant
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > maxBytes {
		return fmt.Errorf("response from %s exceeds %d bytes", url, maxBytes)
	}
	return json.Unmarshal(body, v)
}

// downloadToFile fetches url into destPath, refusing any non-200 response and
// any body larger than maxBytes (the partial file is removed).
func downloadToFile(url, destPath string, maxBytes int64) error {
	resp, err := updateDownloadClient.Get(url) // #nosec G107 -- URL comes from the GitHub releases API for this repo
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	f, err := os.Create(destPath) // #nosec G304 -- destPath is inside a temp dir this process just created
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := f.Close()
	if copyErr == nil && n > maxBytes {
		copyErr = fmt.Errorf("download exceeds the %d byte limit", maxBytes)
	}
	if copyErr != nil {
		_ = os.Remove(destPath)
		return copyErr
	}
	return closeErr
}

// resolveAssetDigest fetches checksums.txt from the SAME release and returns
// the digest it publishes for assetName. Every failure mode - no manifest
// asset, an unreachable or unparseable manifest, an asset the manifest does not
// list - is an error, so the caller can never fall through to an unverified
// install.
//
// The lookup keys on the exact asset name that was selected for download: a
// release publishes both "mcpproxy-latest-<os>-<arch>" aliases and versioned
// archives, and on macOS their digests differ (notarization), so rederiving a
// name here instead of using the downloaded one would compare the wrong entry.
func (a *App) resolveAssetDigest(release *GitHubRelease, assetName, workDir string) (string, error) {
	var checksumsURL string
	for _, asset := range release.Assets {
		if asset.Name == checksumsAssetName {
			checksumsURL = asset.BrowserDownloadURL
			break
		}
	}
	if checksumsURL == "" {
		return "", fmt.Errorf("release %s publishes no %s, so %s cannot be verified; refusing to install it",
			release.TagName, checksumsAssetName, assetName)
	}

	checksumsPath := filepath.Join(workDir, checksumsAssetName)
	if err := downloadToFile(checksumsURL, checksumsPath, maxChecksumsDownloadBytes); err != nil {
		return "", fmt.Errorf("download %s for release %s: %w", checksumsAssetName, release.TagName, err)
	}

	f, err := os.Open(checksumsPath) // #nosec G304 -- checksumsPath is inside a temp dir this process just created
	if err != nil {
		return "", fmt.Errorf("open %s: %w", checksumsAssetName, err)
	}
	defer f.Close()

	manifest, err := updatecheck.ParseChecksums(f)
	if err != nil {
		return "", fmt.Errorf("parse %s for release %s: %w", checksumsAssetName, release.TagName, err)
	}

	digest, ok := manifest[assetName]
	if !ok {
		return "", fmt.Errorf("%s is not listed in %s for release %s; refusing to install an unlisted artifact",
			assetName, checksumsAssetName, release.TagName)
	}
	return digest, nil
}

// downloadAndApplyUpdate downloads the release asset and applies it, but only
// once the downloaded bytes match the SHA-256 that the release's own
// checksums.txt publishes for that exact asset. It fails closed: a missing
// manifest, a missing entry or any mismatch refuses the update rather than
// installing an unverified binary.
//
// The digest covers the ARCHIVE as published, so the hash is taken over the
// downloaded file before anything is extracted from it - update.Options.Checksum
// would instead hash the extracted member, which the manifest says nothing
// about. Signature verification of checksums.txt itself (the cosign bundle the
// release also publishes, as `mcpproxy update --self` verifies) is a follow-up:
// the CLI shells out to an external cosign binary, which a tray user's machine
// usually lacks, so it cannot be reused here without an in-process verifier.
func (a *App) downloadAndApplyUpdate(release *GitHubRelease, assetName, url string) error {
	workDir, err := os.MkdirTemp("", "mcpproxy-tray-update-*")
	if err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	defer os.RemoveAll(workDir)

	// Resolved before the ~90 MB download so an unverifiable release costs
	// nothing, and so no code path can reach the apply without a digest.
	wantDigest, err := a.resolveAssetDigest(release, assetName, workDir)
	if err != nil {
		return err
	}

	// The archive keeps the published extension (and only that — never the
	// asset name itself, which is server-supplied): ExtractBinary dispatches
	// tar.gz vs zip off the path suffix.
	archivePath := filepath.Join(workDir, "artifact"+archiveExt(assetName))
	if err := downloadToFile(url, archivePath, maxUpdateDownloadBytes); err != nil {
		return fmt.Errorf("download %s: %w", assetName, err)
	}

	if err := updatecheck.VerifyFileSHA256(archivePath, wantDigest); err != nil {
		return fmt.Errorf("refusing to install %s from release %s: %w", assetName, release.TagName, err)
	}

	a.logger.Info("Update artifact verified against release checksums",
		zap.String("asset", assetName),
		zap.String("release", release.TagName),
		zap.String("sha256", wantDigest))

	switch {
	case archiveExt(assetName) != "":
		return a.applyArchiveUpdate(archivePath)
	default:
		f, err := os.Open(archivePath) // #nosec G304 -- archivePath is inside a temp dir this process just created
		if err != nil {
			return err
		}
		defer f.Close()
		return a.applyUpdate(f, update.Options{})
	}
}

// archiveExt returns the archive extension assetName carries, or "" when it is
// not an archive this path knows how to open.
func archiveExt(assetName string) string {
	switch {
	case strings.HasSuffix(assetName, assetZipExt):
		return assetZipExt
	case strings.HasSuffix(assetName, assetTarGzExt):
		return assetTarGzExt
	default:
		return ""
	}
}

// trayBinaryName is the archive member this process installs over itself.
//
// The self-update runs inside mcpproxy-tray (cmd/mcpproxy-tray is the only
// importer of this package) and hands update.Apply a TargetPath of
// os.Executable(), so the member extracted has to be the TRAY binary. Release
// archives ship the core binary and the tray binary side by side —
// .github/workflows/release.yml stages mcpproxy plus mcpproxy-tray[.exe] — and
// list the core first, so any "first entry" or suffix-based rule pulls out the
// core and installs it over the tray, leaving the user with a tray executable
// that is really a headless core. The core keeps updating itself through
// `mcpproxy update`, which selects its own member the same way
// (coreBinaryName in cmd/mcpproxy/update_cmd.go).
func trayBinaryName() string {
	name := "mcpproxy-tray"
	if runtime.GOOS == osWindows {
		name += ".exe"
	}
	return name
}

// applyArchiveUpdate extracts the tray binary out of the already-downloaded,
// already-checksum-verified archive and swaps it over the running executable.
//
// Extraction matches the member on its exact base name and fails closed when it
// is absent: an archive without the tray binary means the layout changed, and
// installing some other member instead is worse than not updating.
func (a *App) applyArchiveUpdate(archivePath string) error {
	member := trayBinaryName()

	stageDir, err := os.MkdirTemp(filepath.Dir(archivePath), "extract-*")
	if err != nil {
		return fmt.Errorf("create extraction directory: %w", err)
	}
	defer os.RemoveAll(stageDir)

	stagedPath := filepath.Join(stageDir, member)
	if err := updatecheck.ExtractBinary(archivePath, member, stagedPath); err != nil {
		return fmt.Errorf("extract %s: %w", member, err)
	}

	staged, err := os.Open(stagedPath) // #nosec G304 -- stagedPath is inside a temp dir this process just created
	if err != nil {
		return fmt.Errorf("open extracted %s: %w", member, err)
	}
	defer staged.Close()

	executablePath, err := os.Executable()
	if err != nil {
		return err
	}

	a.logger.Info("Installing tray binary from update archive",
		zap.String("member", member),
		zap.String("target", executablePath))

	return a.applyUpdate(staged, update.Options{TargetPath: executablePath})
}

// openConfigDir opens the directory containing the configuration file
func (a *App) openConfigDir() {
	if a.configPath == "" {
		a.logger.Warn("Config path is not set, cannot open")
		return
	}

	configDir := filepath.Dir(a.configPath)
	a.openDirectory(configDir, "config directory")
}

// openLogsDir opens the logs directory
func (a *App) openLogsDir() {
	if a.server == nil {
		a.logger.Warn("Server interface not available, cannot open logs directory")
		return
	}

	logDir := a.server.GetLogDir()
	if logDir == "" {
		a.logger.Warn("Log directory path is not set, cannot open")
		return
	}

	a.openDirectory(logDir, "logs directory")
}

// openDirectory opens a directory using the OS-specific file manager
func (a *App) openDirectory(dirPath, dirType string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case osDarwin:
		cmd = exec.Command("open", dirPath)
	case osLinux:
		cmd = exec.Command("xdg-open", dirPath)
	case osWindows:
		cmd = exec.Command("explorer", dirPath)
	default:
		a.logger.Warn("Unsupported OS for opening directory", zap.String("os", runtime.GOOS))
		return
	}

	if err := cmd.Run(); err != nil {
		a.logger.Error("Failed to open directory", zap.Error(err), zap.String("dir_type", dirType), zap.String("path", dirPath))
	} else {
		a.logger.Info("Successfully opened directory", zap.String("dir_type", dirType), zap.String("path", dirPath))
	}
}

func (a *App) showPortConflictMenu(listenAddr, message string) {
	if a.portConflictMenu == nil {
		return
	}

	if listenAddr == "" && a.server != nil {
		listenAddr = a.server.GetListenAddress()
	}

	a.portConflictActive = true
	a.portConflictAddress = listenAddr

	headline := "Resolve port conflict"
	if listenAddr != "" {
		headline = fmt.Sprintf("Resolve port conflict (%s)", listenAddr)
	}
	a.portConflictMenu.SetTitle(headline)

	info := message
	if strings.TrimSpace(info) == "" {
		info = "Another process is using the configured port."
	}
	if a.portConflictInfo != nil {
		a.portConflictInfo.SetTitle(info)
		a.portConflictInfo.Disable()
	}

	if a.portConflictRetry != nil {
		a.portConflictRetry.Enable()
	}

	if a.portConflictConfig != nil {
		a.portConflictConfig.Enable()
	}

	suggestion := ""
	var err error
	if a.server != nil {
		suggestion, err = a.server.SuggestAlternateListen(listenAddr)
	}
	if err != nil {
		a.logger.Warn("Failed to suggest alternate listen address", zap.Error(err))
		a.portConflictSuggested = ""
		if a.portConflictAuto != nil {
			a.portConflictAuto.SetTitle("Find available port (retry)")
			a.portConflictAuto.Enable()
		}
	} else {
		a.portConflictSuggested = suggestion
		if a.portConflictAuto != nil {
			label := "Use next available port"
			if suggestion != "" {
				label = fmt.Sprintf("Use available port %s", suggestion)
			}
			a.portConflictAuto.SetTitle(label)
			a.portConflictAuto.Enable()
		}
	}

	if a.portConflictCopy != nil {
		connectionURL := a.buildConnectionURL(listenAddr)
		if connectionURL != "" {
			a.portConflictCopy.SetTitle(fmt.Sprintf("Copy MCP URL (%s)", connectionURL))
			a.portConflictCopy.Enable()
			a.portConflictCopy.SetTooltip("Copy the MCP connection URL to the clipboard")
		} else {
			a.portConflictCopy.SetTitle("Copy MCP URL (unavailable)")
			a.portConflictCopy.Disable()
		}
	}

	a.portConflictMenu.Show()
}

func (a *App) hidePortConflictMenu() {
	if !a.portConflictActive {
		return
	}

	a.portConflictActive = false
	a.portConflictAddress = ""
	a.portConflictSuggested = ""

	if a.portConflictMenu != nil {
		a.portConflictMenu.Hide()
		// Reset headline to default for next time
		a.portConflictMenu.SetTitle("Resolve port conflict")
	}

	if a.portConflictInfo != nil {
		a.portConflictInfo.SetTitle("Waiting for status...")
	}

	if a.portConflictRetry != nil {
		a.portConflictRetry.Disable()
	}

	if a.portConflictAuto != nil {
		a.portConflictAuto.Disable()
	}

	if a.portConflictCopy != nil {
		a.portConflictCopy.Disable()
	}

	if a.portConflictConfig != nil {
		a.portConflictConfig.Disable()
	}
}

func (a *App) handlePortConflictRetry() {
	if !a.portConflictActive {
		return
	}
	a.logger.Info("Port conflict retry requested - user should quit and restart MCPProxy")
	// In new architecture, tray doesn't control process lifecycle directly
	// User must quit tray and restart to retry on the configured port
}

func (a *App) handlePortConflictAuto() {
	if a.server == nil {
		a.logger.Warn("Port conflict auto action requested without server interface")
		return
	}

	listen := a.portConflictAddress
	if listen == "" {
		listen = a.server.GetListenAddress()
	}

	suggestion := a.portConflictSuggested
	var err error
	if suggestion == "" {
		suggestion, err = a.server.SuggestAlternateListen(listen)
		if err != nil {
			a.logger.Error("Failed to calculate alternate listen address", zap.Error(err))
			return
		}
	}

	a.logger.Info("Applying alternate listen address",
		zap.String("requested", listen),
		zap.String("alternate", suggestion))

	if err := a.server.SetListenAddress(suggestion, true); err != nil {
		a.logger.Error("Failed to update listen address", zap.Error(err), zap.String("listen", suggestion))
		return
	}

	a.hidePortConflictMenu()

	a.logger.Info("Alternate port configured - user should restart to apply changes",
		zap.String("new_port", suggestion))
	// In new architecture, config changes require manual restart
	// User must quit tray and restart to use the new port
}

func (a *App) handlePortConflictCopy() {
	if !a.portConflictActive {
		return
	}

	listen := a.portConflictAddress
	if listen == "" && a.server != nil {
		listen = a.server.GetListenAddress()
	}

	connectionURL := a.buildConnectionURL(listen)
	if connectionURL == "" {
		a.logger.Warn("Unable to build connection URL for clipboard", zap.String("listen", listen))
		return
	}

	if err := copyToClipboard(connectionURL); err != nil {
		a.logger.Error("Failed to copy connection URL to clipboard",
			zap.String("url", connectionURL),
			zap.Error(err))
		return
	}

	a.logger.Info("Copied connection URL to clipboard", zap.String("url", connectionURL))
}

func (a *App) buildConnectionURL(listenAddr string) string {
	if listenAddr == "" {
		return ""
	}

	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		a.logger.Debug("Failed to parse listen address for connection URL", zap.String("listen", listenAddr), zap.Error(err))
		return ""
	}

	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}

	return fmt.Sprintf("http://%s/mcp", net.JoinHostPort(host, port))
}

func copyToClipboard(text string) error {
	switch runtime.GOOS {
	case osDarwin:
		cmd := exec.Command("pbcopy")
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()
	case osWindows:
		cmd := exec.Command("powershell", "-NoProfile", "-Command", fmt.Sprintf("Set-Clipboard -Value %s", quoteForPowerShell(text)))
		return cmd.Run()
	default:
		return fmt.Errorf("clipboard copy not supported on %s", runtime.GOOS)
	}
}

func quoteForPowerShell(text string) string {
	escaped := strings.ReplaceAll(text, "'", "''")
	return "'" + escaped + "'"
}

// handleServerAction is the centralized handler for all server-related menu actions.
func (a *App) handleServerAction(serverName, action string) {
	var err error
	a.logger.Info("Handling server action", zap.String("server", serverName), zap.String("action", action))

	switch action {
	case "toggle_enable":
		allServers, getErr := a.stateManager.GetAllServers()
		if getErr != nil {
			a.logger.Error("Failed to get servers for toggle action", zap.Error(getErr))
			return
		}

		var serverEnabled bool
		found := false
		for _, server := range allServers {
			if name, ok := server["name"].(string); ok && name == serverName {
				if enabled, ok := server["enabled"].(bool); ok {
					serverEnabled = enabled
					found = true
					break
				}
			}
		}

		if !found {
			a.logger.Error("Server not found for toggle action", zap.String("server", serverName))
			return
		}
		err = a.syncManager.HandleServerEnable(serverName, !serverEnabled)

	case "oauth_login":
		err = a.handleOAuthLogin(serverName)

	case "quarantine":
		err = a.syncManager.HandleServerQuarantine(serverName, true)

	case "review":
		if a.apiClient == nil {
			err = fmt.Errorf("API client unavailable")
		} else {
			err = a.apiClient.OpenWebUIPath("/review/" + url.PathEscape(serverName))
		}

	case "switch_profile":
		// Profiles v2 T5: serverName carries the profile slug ("" = all servers).
		err = a.handleSwitchProfile(serverName)

	default:
		a.logger.Warn("Unknown server action requested", zap.String("action", action))
	}

	if err != nil {
		a.logger.Error("Failed to handle server action",
			zap.String("server", serverName),
			zap.String("action", action),
			zap.Error(err))
	}
}

// handleSwitchProfile sets the server-level default active profile via the core
// REST surface (Profiles v2 T5) and triggers an immediate sync so the submenu's
// title and checkmarks reflect the new selection without waiting for the next
// poll. An empty slug clears the profile (all servers).
func (a *App) handleSwitchProfile(slug string) error {
	if a.server == nil {
		return fmt.Errorf("server interface unavailable")
	}
	a.logger.Info("Switching active profile from tray", zap.String("profile", slug))
	if err := a.server.SetActiveProfile(slug); err != nil {
		return fmt.Errorf("failed to set active profile %q: %w", slug, err)
	}
	if a.syncManager != nil {
		if err := a.syncManager.SyncNow(); err != nil {
			a.logger.Debug("Profile switch sync refresh failed", zap.Error(err))
		}
	}
	return nil
}

// handleOAuthLogin handles OAuth authentication for a server from the tray menu
func (a *App) handleOAuthLogin(serverName string) error {
	a.logger.Info("Starting OAuth login from tray menu", zap.String("server", serverName))

	// Get server information from the state manager (same source as tray menu)
	allServers, err := a.stateManager.GetAllServers()
	if err != nil {
		a.logger.Error("Failed to get servers for OAuth login",
			zap.String("server", serverName),
			zap.Error(err))
		return fmt.Errorf("failed to get servers: %w", err)
	}

	// Debug: List all available servers
	var availableServerNames []string
	for _, server := range allServers {
		if name, ok := server["name"].(string); ok {
			availableServerNames = append(availableServerNames, name)
		}
	}
	a.logger.Info("Available servers from state manager",
		zap.String("requested_server", serverName),
		zap.Strings("available_servers", availableServerNames))

	// Find the requested server
	var targetServer map[string]interface{}
	for _, server := range allServers {
		if name, ok := server["name"].(string); ok && name == serverName {
			targetServer = server
			break
		}
	}

	if targetServer == nil {
		err := fmt.Errorf("server '%s' not found in available servers", serverName)
		a.logger.Error("Server not found for OAuth login",
			zap.String("server", serverName),
			zap.Strings("available_servers", availableServerNames))
		return err
	}

	// Name only: health can carry a sign-in URL with one-time state.
	a.logger.Info("Found server for OAuth", zap.String("server", serverName))

	// A server that asked for its own sign-in names the page in health: the
	// user sees it and agrees before the core opens it.
	health, _ := targetServer["health"].(map[string]interface{})
	signInURL, _ := health["sign_in_url"].(string)
	if signInURL != "" {
		detail, _ := health["detail"].(string)
		if !confirmSignIn(signInPrompt(serverName, detail, signInURL)) {
			a.logger.Info("Sign-in cancelled from tray", zap.String("server", serverName))
			return nil
		}
	}

	// Trigger OAuth inside the running daemon to avoid DB lock conflicts
	a.logger.Info("Triggering in-process OAuth from tray", zap.String("server", serverName))
	if err := a.server.TriggerOAuthLogin(serverName, signInURL); err != nil {
		return fmt.Errorf("failed to trigger OAuth: %w", err)
	}
	return nil
}

// updateAutostartMenuItem updates the autostart menu item based on current state
func (a *App) updateAutostartMenuItem() {
	if a.autostartItem == nil || a.autostartManager == nil {
		return
	}

	if a.autostartManager.IsEnabled() {
		a.autostartItem.SetTitle("☑️ Start at Login")
		a.autostartItem.SetTooltip("mcpproxy will start automatically when you log in (click to disable)")
	} else {
		a.autostartItem.SetTitle("Start at Login")
		a.autostartItem.SetTooltip("Start mcpproxy automatically when you log in (click to enable)")
	}
}

// handleAutostartToggle handles toggling the autostart functionality
func (a *App) handleAutostartToggle() {
	if a.autostartManager == nil {
		a.logger.Warn("Autostart manager not available")
		return
	}

	a.logger.Info("Toggling autostart functionality")

	if err := a.autostartManager.Toggle(); err != nil {
		a.logger.Error("Failed to toggle autostart", zap.Error(err))
		return
	}

	// Update the menu item to reflect the new state
	a.updateAutostartMenuItem()

	// Log the new state
	if a.autostartManager.IsEnabled() {
		a.logger.Info("Autostart enabled - mcpproxy will start automatically at login")
	} else {
		a.logger.Info("Autostart disabled - mcpproxy will not start automatically at login")
	}
}

// handleOpenWebUI opens the web control panel in the default browser
func (a *App) handleOpenWebUI() {
	if a.apiClient == nil {
		a.logger.Warn("API client not available, cannot open web UI")
		return
	}

	a.logger.Info("Opening web control panel from tray menu")

	if err := a.apiClient.OpenWebUI(); err != nil {
		a.logger.Error("Failed to open web control panel", zap.Error(err))
	} else {
		a.logger.Info("Successfully opened web control panel")
	}
}

// startUpdateChecker starts a background goroutine that periodically checks for updates
// by querying the core's /api/v1/info endpoint
func (a *App) startUpdateChecker() {
	// Wait for connection to be established before checking
	ticker := time.NewTicker(30 * time.Second) // Check every 30 seconds initially
	defer ticker.Stop()

	// Do an initial check after a short delay
	time.Sleep(5 * time.Second)
	a.checkUpdateFromAPI()

	// Then check periodically (less frequently after initial check)
	for {
		select {
		case <-ticker.C:
			a.checkUpdateFromAPI()
			// After first successful check, slow down to every 5 minutes
			ticker.Reset(5 * time.Minute)
		case <-a.ctx.Done():
			return
		}
	}
}

// coreUpdateInfo mirrors the update object the core exposes at /api/v1/info.
type coreUpdateInfo struct {
	Available     bool   `json:"available"`
	LatestVersion string `json:"latest_version"`
	ReleaseURL    string `json:"release_url"`
	IsPrerelease  bool   `json:"is_prerelease"`
	// NudgesSuppressed: the core runs in a CI / non-interactive context and
	// UI nudges must stay quiet (Spec 079 FR-019).
	NudgesSuppressed bool `json:"nudges_suppressed"`
	// BehindSummary is the core-rendered "N releases / M weeks behind" clause
	// (Spec 079 FR-002). Rendered verbatim, never re-derived here — that is
	// what keeps this tray, the Web UI banner and the CLI wording identical.
	// Empty against a core that predates it, or when the delta could not be
	// resolved; the menu item then reads exactly as it did before.
	BehindSummary string `json:"behind_summary"`
}

// fetchCoreUpdateInfo queries the core's /api/v1/info endpoint. It returns the
// update object and whether the core was reachable and answered successfully:
//   - reachable=false → the core could not be reached / did not answer OK; the
//     caller cannot infer anything and should skip (not fall open).
//   - reachable=true, info=nil → the core omitted the update object, meaning
//     update checking is disabled (update_check.enabled=false, Spec 079 FR-015)
//     or no update exists.
//   - reachable=true, info!=nil → the core reported update details.
//
// This lets the tray use the core as the single source of truth for update
// checking without ever reading mcp_config.json itself.
func (a *App) fetchCoreUpdateInfo() (info *coreUpdateInfo, reachable bool) {
	// Only check when connected
	if a.getConnectionState() != ConnectionStateConnected {
		return nil, false
	}

	// Build URL to core's API
	listenAddr := ""
	if a.server != nil {
		listenAddr = a.server.GetListenAddress()
	}
	if listenAddr == "" {
		listenAddr = ":8080"
	}

	// Build base URL
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		a.logger.Debug("Failed to parse listen address for update check", zap.Error(err))
		return nil, false
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}

	apiURL := fmt.Sprintf("http://%s:%s/api/v1/info", host, port)

	// Make HTTP request with timeout
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(apiURL)
	if err != nil {
		a.logger.Debug("Failed to fetch update info from core", zap.Error(err))
		return nil, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		a.logger.Debug("Unexpected status from core info endpoint", zap.Int("status", resp.StatusCode))
		return nil, false
	}

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Version string          `json:"version"`
			Update  *coreUpdateInfo `json:"update"`
		} `json:"data"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		a.logger.Debug("Failed to parse update info from core", zap.Error(err))
		return nil, false
	}

	if !response.Success {
		return nil, false
	}

	return response.Data.Update, true
}

// checkUpdateFromAPI queries the core's /api/v1/info endpoint and reflects the
// result onto the tray's update nudge menu item.
func (a *App) checkUpdateFromAPI() {
	update, reachable := a.fetchCoreUpdateInfo()
	if !reachable {
		return
	}

	if update == nil {
		// The core omits the update object entirely when update checking is
		// disabled (update_check.enabled=false, Spec 079 FR-015). Treat the
		// absence as "no update": clear state and hide any previously shown
		// nudge so a hot-reload disable doesn't leave a stale
		// "New version available" menu item until tray restart.
		a.updateCheckMu.Lock()
		wasAvailable := a.updateAvailable
		a.updateAvailable = false
		a.latestVersion = ""
		a.latestReleaseURL = ""
		a.updateCheckMu.Unlock()
		if wasAvailable {
			a.logger.Info("Update checking disabled on core; clearing update nudge")
		}
		a.hideUpdateMenuItem()
		return
	}

	// Update internal state
	a.updateCheckMu.Lock()
	wasAvailable := a.updateAvailable
	a.updateAvailable = update.Available
	a.latestVersion = update.LatestVersion
	a.latestReleaseURL = update.ReleaseURL
	a.updateCheckMu.Unlock()

	// Update menu visibility. When the core reports nudges_suppressed
	// (CI / non-interactive context, Spec 079 FR-019) the tray keeps the
	// facts in its state but shows no nudge and logs at debug only.
	if update.Available && !update.NudgesSuppressed {
		if !wasAvailable {
			// Sugared logger: loose key/value args, and the FR-002 delta only
			// when the core resolved one.
			if update.BehindSummary != "" {
				a.logger.Infow("Update available",
					"current", a.version,
					"latest", update.LatestVersion,
					"behind", update.BehindSummary)
			} else {
				a.logger.Infow("Update available",
					"current", a.version,
					"latest", update.LatestVersion)
			}
		}
		a.showUpdateMenuItem(update.LatestVersion, update.IsPrerelease, update.BehindSummary)
	} else {
		if update.Available && update.NudgesSuppressed {
			a.logger.Debug("Update available but nudges suppressed (CI/non-interactive)",
				zap.String("latest", update.LatestVersion))
		}
		a.hideUpdateMenuItem()
	}
}

// showUpdateMenuItem shows the update menu item with the new version
func (a *App) showUpdateMenuItem(version string, isPrerelease bool, behindSummary string) {
	if a.updateMenuItem == nil {
		return
	}

	title := fmt.Sprintf("New version available (%s)", version)
	if isPrerelease {
		title = fmt.Sprintf("New prerelease available (%s)", version)
	}

	// Check if this is a Homebrew installation
	if a.isHomebrewInstallation() {
		title = fmt.Sprintf("Update available: %s (use brew upgrade)", version)
	}

	// Spec 079 FR-002: how far behind the running build is. It goes in the
	// tooltip rather than the title because the title is already carrying the
	// version and the channel's update hint, and a menu-bar item that grows to
	// "New version available (v0.62.0) — 8 releases / ~14 weeks behind" stops
	// being scannable. Printed verbatim from the core so this tray cannot word
	// the delta differently from status, doctor and the Web UI banner.
	tooltip := "Click to open the download page"
	if behindSummary != "" {
		tooltip = "You are " + behindSummary + ". Click to open the download page."
	}

	a.updateMenuItem.SetTitle(title)
	a.updateMenuItem.SetTooltip(tooltip)
	a.updateMenuItem.Show()
}

// hideUpdateMenuItem hides the update menu item
func (a *App) hideUpdateMenuItem() {
	if a.updateMenuItem == nil {
		return
	}
	a.updateMenuItem.Hide()
}

// openUpdateReleasePage opens the GitHub releases page in the default browser
func (a *App) openUpdateReleasePage() {
	a.updateCheckMu.RLock()
	releaseURL := a.latestReleaseURL
	a.updateCheckMu.RUnlock()

	if releaseURL == "" {
		// Fallback to main releases page
		releaseURL = fmt.Sprintf("https://github.com/%s/releases", repo)
	}

	a.logger.Info("Opening release page", zap.String("url", releaseURL))

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case osDarwin:
		cmd = exec.Command("open", releaseURL)
	case osLinux:
		cmd = exec.Command("xdg-open", releaseURL)
	case osWindows:
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", releaseURL)
	default:
		a.logger.Warn("Unsupported OS for opening URL", zap.String("os", runtime.GOOS))
		return
	}

	if err := cmd.Run(); err != nil {
		a.logger.Error("Failed to open release page", zap.Error(err))
	}
}
