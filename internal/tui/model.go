package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
)

// tab represents TUI tabs
type tab int

const (
	tabServers tab = iota
	tabActivity
)

// UIMode represents the current interaction mode
type UIMode string

const (
	ModeNormal     UIMode = "normal"      // Navigate table
	ModeFilterEdit UIMode = "filter_edit" // Edit filters
	ModeSortSelect UIMode = "sort_select" // Choose sort column
	ModeSearch     UIMode = "search"      // Text search
	ModeHelp       UIMode = "help"        // Show keybindings
)

// serverInfo holds parsed server data for display
type serverInfo struct {
	Name           string
	HealthLevel    string
	HealthSummary  string
	HealthAction   string
	SignInURL      string // a sign-in page the server asked for itself
	AdminState     string
	ToolCount      int
	OAuthStatus    string
	TokenExpiresAt string
	LastError      string
}

// activityInfo holds parsed activity data for display
type activityInfo struct {
	ID         string
	Type       string
	ServerName string
	ToolName   string
	Status     string
	Timestamp  string
	DurationMs string
}

// Client defines the interface for API operations
type Client interface {
	GetServers(ctx context.Context) ([]map[string]interface{}, error)
	ListActivities(ctx context.Context, filter cliclient.ActivityFilterParams) ([]map[string]interface{}, int, error)
	ServerAction(ctx context.Context, name, action string) error
	TriggerOAuthLogin(ctx context.Context, name string) error
}

// model is the main Bubble Tea model
type model struct {
	client Client
	ctx    context.Context

	// UI state
	activeTab tab
	cursor    int
	width     int
	height    int
	uiMode    UIMode

	// Data
	servers    []serverInfo
	activities []activityInfo
	lastUpdate time.Time
	err        error
	status     string    // Transient status message (e.g. "Disabled github")
	statusTime time.Time // When status was set (auto-clears after 3s)

	// Sorting
	sortState sortState

	// Filtering
	filterState   filterState
	focusedFilter string // Which filter is currently being edited
	filterQuery   string // Temporary text input for filters

	// Refresh
	refreshInterval time.Duration
}

// Messages

type serversMsg struct {
	servers []serverInfo
}

type activitiesMsg struct {
	activities []activityInfo
}

type errMsg struct {
	err error
}

type statusMsg string

type tickMsg time.Time

// Commands

func fetchServers(client Client, ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		rawServers, err := client.GetServers(ctx)
		if err != nil {
			return errMsg{err}
		}

		servers := make([]serverInfo, 0, len(rawServers))
		for _, raw := range rawServers {
			s := serverInfo{
				Name: strVal(raw, "name"),
			}

			if health, ok := raw["health"].(map[string]interface{}); ok {
				s.HealthLevel = strVal(health, "level")
				s.HealthSummary = strVal(health, "summary")
				s.HealthAction = strVal(health, "action")
				s.SignInURL = strVal(health, "sign_in_url")
				s.AdminState = strVal(health, "admin_state")
			}

			if tc, ok := raw["tool_count"].(float64); ok {
				s.ToolCount = int(tc)
			}

			s.OAuthStatus = strVal(raw, "oauth_status")
			s.TokenExpiresAt = strVal(raw, "token_expires_at")
			s.LastError = strVal(raw, "last_error")

			servers = append(servers, s)
		}

		return serversMsg{servers}
	}
}

func fetchActivities(client Client, ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		rawActivities, _, err := client.ListActivities(ctx, nil)
		if err != nil {
			return errMsg{err}
		}

		activities := make([]activityInfo, 0, len(rawActivities))
		for _, raw := range rawActivities {
			a := activityInfo{
				ID:         strVal(raw, "id"),
				Type:       strVal(raw, "type"),
				ServerName: strVal(raw, "server_name"),
				ToolName:   strVal(raw, "tool_name"),
				Status:     strVal(raw, "status"),
				Timestamp:  strVal(raw, "timestamp"),
			}
			if dur, ok := raw["duration_ms"].(float64); ok {
				a.DurationMs = fmt.Sprintf("%.0fms", dur)
			} else if _, measured := raw["duration_us"].(float64); measured {
				// A measured call under a millisecond carries only duration_us.
				a.DurationMs = "<1ms"
			}
			activities = append(activities, a)
		}

		return activitiesMsg{activities}
	}
}

func tickCmd(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func serverActionCmd(client Client, ctx context.Context, name, action string) tea.Cmd {
	return func() tea.Msg {
		if err := client.ServerAction(ctx, name, action); err != nil {
			return errMsg{fmt.Errorf("%s %s: %w", action, name, err)}
		}
		return statusMsg(fmt.Sprintf("%s: %s", name, action))
	}
}

// signInURLMsg shows the sign-in page a server asked for itself. The TUI does
// not open it: that needs the URL shown first and confirmed, which the Web UI
// and `mcpproxy auth login` do.
func signInURLMsg(s serverInfo) tea.Cmd {
	return func() tea.Msg {
		return statusMsg(fmt.Sprintf("%s asks you to sign in at %s - open it from the Web UI or `mcpproxy auth login --server %s`", s.Name, s.SignInURL, s.Name))
	}
}

func oauthLoginCmd(client Client, ctx context.Context, name string) tea.Cmd {
	return func() tea.Msg {
		if err := client.TriggerOAuthLogin(ctx, name); err != nil {
			return errMsg{fmt.Errorf("login %s: %w", name, err)}
		}
		return statusMsg(fmt.Sprintf("%s: login started", name))
	}
}

// triggerOAuthRefresh triggers OAuth refresh for all servers needing auth
func (m model) triggerOAuthRefresh() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		defer cancel()

		// Trigger OAuth login for each server that needs auth
		var count int
		var lastErr error
		var ownSignIn []string
		for _, s := range m.servers {
			if s.SignInURL != "" {
				ownSignIn = append(ownSignIn, s.Name)
				continue
			}
			if s.HealthAction == "login" {
				count++
				err := m.client.TriggerOAuthLogin(ctx, s.Name)
				if err != nil {
					lastErr = err
				}
			}
		}

		if lastErr != nil {
			return errMsg{fmt.Errorf("oauth refresh failed: %w", lastErr)}
		}

		skipped := ""
		if len(ownSignIn) > 0 {
			skipped = fmt.Sprintf("; %s asked for their own sign-in page (press l on one to see it)", strings.Join(ownSignIn, ", "))
		}
		if count == 0 {
			return statusMsg("No servers need OAuth login" + skipped)
		}

		return statusMsg(fmt.Sprintf("OAuth login started for %d server(s)%s", count, skipped))
	}
}

func strVal(m map[string]interface{}, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// NewModel creates a new TUI model. The context controls the lifetime of all
// API calls; cancel it to cleanly abort in-flight requests on shutdown.
func NewModel(ctx context.Context, client Client, refreshInterval time.Duration) model {
	return model{
		client:          client,
		ctx:             ctx,
		activeTab:       tabServers,
		refreshInterval: refreshInterval,
		uiMode:          ModeNormal,
		sortState:       newServerSortState(),
		filterState:     newFilterState(),
	}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(
		fetchServers(m.client, m.ctx),
		fetchActivities(m.client, m.ctx),
		tickCmd(m.refreshInterval),
	)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case serversMsg:
		m.servers = msg.servers
		m.lastUpdate = time.Now()
		// Only clear errors after they've been visible for at least 3s
		if m.err != nil && time.Since(m.statusTime) > 3*time.Second {
			m.err = nil
		}
		// Auto-clear status after 3s
		if m.status != "" && time.Since(m.statusTime) > 3*time.Second {
			m.status = ""
		}
		if m.activeTab == tabServers {
			visible := m.getVisibleServers()
			if len(visible) > 0 && m.cursor >= len(visible) {
				m.cursor = len(visible) - 1
			}
		}
		return m, nil

	case activitiesMsg:
		m.activities = msg.activities
		m.lastUpdate = time.Now()
		if m.err != nil && time.Since(m.statusTime) > 3*time.Second {
			m.err = nil
		}
		if m.status != "" && time.Since(m.statusTime) > 3*time.Second {
			m.status = ""
		}
		if m.activeTab == tabActivity {
			visible := m.getVisibleActivities()
			if len(visible) > 0 && m.cursor >= len(visible) {
				m.cursor = len(visible) - 1
			}
		}
		return m, nil

	case errMsg:
		m.err = msg.err
		m.status = ""
		m.statusTime = time.Now()
		return m, nil

	case statusMsg:
		m.status = string(msg)
		m.statusTime = time.Now()
		m.err = nil
		// Trigger an immediate data refresh
		return m, tea.Batch(
			fetchServers(m.client, m.ctx),
			fetchActivities(m.client, m.ctx),
		)

	case tickMsg:
		return m, tea.Batch(
			fetchServers(m.client, m.ctx),
			fetchActivities(m.client, m.ctx),
			tickCmd(m.refreshInterval),
		)
	}

	return m, nil
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// ctrl+c always quits regardless of mode
	if key == "ctrl+c" {
		return m, tea.Quit
	}

	// Dispatch to mode-specific handler
	switch m.uiMode {
	case ModeNormal:
		m, cmd := m.handleNormalMode(key)
		return m, cmd
	case ModeFilterEdit:
		m, cmd := m.handleFilterMode(key)
		return m, cmd
	case ModeSortSelect:
		m, cmd := m.handleSortMode(key)
		return m, cmd
	case ModeSearch:
		m, cmd := m.handleSearchMode(key)
		return m, cmd
	case ModeHelp:
		m, cmd := m.handleHelpMode(key)
		return m, cmd
	}

	return m, nil
}

func (m model) maxIndex() int {
	switch m.activeTab {
	case tabServers:
		visible := m.getVisibleServers()
		if len(visible) == 0 {
			return 0
		}
		return len(visible) - 1
	case tabActivity:
		visible := m.getVisibleActivities()
		if len(visible) == 0 {
			return 0
		}
		return len(visible) - 1
	}
	return 0
}

func (m model) View() string {
	if m.width == 0 {
		return "Loading..."
	}

	return renderView(m)
}
