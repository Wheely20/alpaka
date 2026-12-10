package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"alpaka/tools"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type toolItemKind int

const (
	toolItemNative toolItemKind = iota
	toolItemMCP
)

type toolManagerItem struct {
	kind              toolItemKind
	name              string
	enabled           bool
	confirmBuiltIn    bool
	confirmConfigured bool
	detail            string
}

// toolManagerState holds the interactive state for toggling native tools,
// external MCP servers, and confirmation rules. It is shared between the
// standalone `alpaka tool` TUI and the `/tools` overlay inside `alpaka run`.
type toolManagerState struct {
	items     []toolManagerItem
	cursor    int
	dirty     bool
	statusMsg string
}

func newToolManagerState(cfg *Config) toolManagerState {
	if cfg == nil {
		cfg = &Config{}
	}

	var items []toolManagerItem

	// Native tools (sorted)
	nativeNames := make([]string, 0, len(tools.Registry))
	for name := range tools.Registry {
		nativeNames = append(nativeNames, name)
	}
	sort.Strings(nativeNames)

	for _, name := range nativeNames {
		def := tools.Registry[name]
		prefixed := internalServerName + toolNameSeparator + name
		items = append(items, toolManagerItem{
			kind:              toolItemNative,
			name:              name,
			enabled:           cfg.IsToolActive(name),
			confirmBuiltIn:    def.NeedsConfirmation,
			confirmConfigured: slices.Contains(cfg.ConfirmTools, prefixed),
		})
	}

	// External MCP servers (sorted)
	mcpNames := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		mcpNames = append(mcpNames, name)
	}
	sort.Strings(mcpNames)

	for _, name := range mcpNames {
		srv := cfg.MCPServers[name]
		wildcard := name + toolNameSeparator + "*"
		detail := "stdio"
		if srv.URL != "" {
			if srv.Type != "" {
				detail = srv.Type
			} else {
				detail = "http"
			}
		}
		items = append(items, toolManagerItem{
			kind:              toolItemMCP,
			name:              name,
			enabled:           !srv.Disabled,
			confirmConfigured: slices.Contains(cfg.ConfirmTools, wildcard),
			detail:            detail,
		})
	}

	return toolManagerState{items: items}
}

func (s *toolManagerState) MoveUp() {
	if len(s.items) == 0 {
		return
	}
	if s.cursor > 0 {
		s.cursor--
	} else {
		s.cursor = len(s.items) - 1
	}
	s.statusMsg = ""
}

func (s *toolManagerState) MoveDown() {
	if len(s.items) == 0 {
		return
	}
	if s.cursor < len(s.items)-1 {
		s.cursor++
	} else {
		s.cursor = 0
	}
	s.statusMsg = ""
}

func (s *toolManagerState) ToggleEnabled() {
	if len(s.items) == 0 {
		return
	}
	s.items[s.cursor].enabled = !s.items[s.cursor].enabled
	s.dirty = true
	s.statusMsg = ""
}

func (s *toolManagerState) ToggleConfirm() {
	if len(s.items) == 0 {
		return
	}
	it := &s.items[s.cursor]
	if it.confirmBuiltIn {
		s.statusMsg = "Built-in confirmation cannot be disabled."
		return
	}
	it.confirmConfigured = !it.confirmConfigured
	s.dirty = true
	s.statusMsg = ""
}

// ApplyToConfig writes the toggled states back into cfg without losing unrelated fields.
func (s *toolManagerState) ApplyToConfig(cfg *Config) {
	var enabledTools []string
	for _, it := range s.items {
		switch it.kind {
		case toolItemNative:
			if it.enabled {
				enabledTools = append(enabledTools, it.name)
			}
			if !it.confirmBuiltIn {
				pattern := internalServerName + toolNameSeparator + it.name
				if it.confirmConfigured {
					addConfirmPattern(cfg, pattern)
				} else {
					removeConfirmPattern(cfg, pattern)
				}
			}
		case toolItemMCP:
			if srv, ok := cfg.MCPServers[it.name]; ok {
				srv.Disabled = !it.enabled
				cfg.MCPServers[it.name] = srv
			}
			pattern := it.name + toolNameSeparator + "*"
			if it.confirmConfigured {
				addConfirmPattern(cfg, pattern)
			} else {
				removeConfirmPattern(cfg, pattern)
			}
		}
	}
	cfg.EnabledTools = enabledTools
}

var (
	tmTitleStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	tmSectionStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	tmCursorStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	tmOnStyle       = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	tmOffStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	tmConfirmStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	tmDimStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	tmWarningStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
	tmBoxStyle      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(1, 2)
)

func (s toolManagerState) Render(title string) string {
	var b strings.Builder
	b.WriteString(tmTitleStyle.Render(title))
	b.WriteString("\n\n")

	if len(s.items) == 0 {
		b.WriteString(tmDimStyle.Render("No native tools or MCP servers found."))
		b.WriteString("\n\n")
		b.WriteString(tmDimStyle.Render("Press Esc or q to close."))
		return b.String()
	}

	printedNativeHeader := false
	printedMCPHeader := false

	for i, it := range s.items {
		if it.kind == toolItemNative && !printedNativeHeader {
			b.WriteString(tmSectionStyle.Render("Native Tools"))
			b.WriteString("\n")
			printedNativeHeader = true
		}
		if it.kind == toolItemMCP && !printedMCPHeader {
			if printedNativeHeader {
				b.WriteString("\n")
			}
			b.WriteString(tmSectionStyle.Render("External MCP Servers"))
			b.WriteString("\n")
			printedMCPHeader = true
		}

		pointer := "  "
		if i == s.cursor {
			pointer = tmCursorStyle.Render("> ")
		}

		toggle := tmOffStyle.Render("[OFF]")
		if it.enabled {
			toggle = tmOnStyle.Render("[ON] ")
		}

		nameStr := it.name
		if i == s.cursor {
			nameStr = tmCursorStyle.Render(it.name)
		}

		var badges []string
		if it.detail != "" {
			badges = append(badges, tmDimStyle.Render("("+it.detail+")"))
		}
		if it.confirmBuiltIn {
			badges = append(badges, tmConfirmStyle.Render("[confirm: built-in]"))
		} else if it.confirmConfigured {
			badges = append(badges, tmConfirmStyle.Render("[confirm]"))
		}

		line := fmt.Sprintf("%s%s %s", pointer, toggle, nameStr)
		if len(badges) > 0 {
			line += " " + strings.Join(badges, " ")
		}
		b.WriteString(line)
		b.WriteString("\n")
	}

	if s.statusMsg != "" {
		b.WriteString("\n")
		b.WriteString(tmWarningStyle.Render(s.statusMsg))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	b.WriteString(tmDimStyle.Render("↑/↓ navigate • Space toggle • c toggle confirm • Enter save • Esc cancel"))
	return b.String()
}

// Standalone Bubbletea model for `alpaka tool`.
type toolManagerModel struct {
	state     toolManagerState
	cfg       *Config
	saved     bool
	cancelled bool
	saveErr   error
}

func (m toolManagerModel) Init() tea.Cmd { return nil }

func (m toolManagerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "up", "k":
			m.state.MoveUp()
		case "down", "j":
			m.state.MoveDown()
		case "space", " ":
			m.state.ToggleEnabled()
		case "c":
			m.state.ToggleConfirm()
		case "enter", "s":
			m.state.ApplyToConfig(m.cfg)
			if err := saveConfig(m.cfg); err != nil {
				m.saveErr = err
			} else {
				m.saved = true
			}
			return m, tea.Quit
		case "q", "esc", "ctrl+c":
			m.cancelled = true
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m toolManagerModel) View() tea.View {
	return tea.NewView(tmBoxStyle.Render(m.state.Render("🦙 Alpaka Tool & MCP Manager")) + "\n")
}

func startToolManagerTUI() error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("Could not load configuration: %w", err)
	}
	m := toolManagerModel{
		state: newToolManagerState(cfg),
		cfg:   cfg,
	}
	p := tea.NewProgram(m)
	finalModel, err := p.Run()
	if err != nil {
		return err
	}
	res := finalModel.(toolManagerModel)
	if res.saveErr != nil {
		return fmt.Errorf("Error saving configuration: %w", res.saveErr)
	}
	if res.saved {
		fmt.Println("Tool configuration saved.")
	}
	return nil
}
