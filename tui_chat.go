package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
)

type chatMode int

const (
	chatModeNormal chatMode = iota
	chatModeConfirm
	chatModeTools
)

type entryKind int

const (
	entrySystem entryKind = iota
	entryUser
	entryAssistant
	entryTool
	entryError
)

type chatEntry struct {
	kind     entryKind
	raw      string
	rendered string
}

// Bubbletea messages from the background streaming goroutine
type streamTokenMsg struct{ token string }
type streamTurnEndMsg struct{ content string }
type streamToolStartMsg struct{ toolName string }
type streamToolDeniedMsg struct{ toolName string }
type streamUsageMsg struct{ promptSpeed, genSpeed float64 }
type streamWarningMsg struct{ text string }
type streamDoneMsg struct {
	history []ChatMessage
	err     error
}

type confirmRequestMsg struct {
	toolName string
	argsJSON string
	reply    chan bool
}

type toolsReloadedMsg struct {
	clients map[string]*mcpConnection
	tools   []interface{}
	err     error
}

type chatTUIModel struct {
	ctx        context.Context
	serverURL  string
	modelName  string
	sysPrompt  string
	mcpClients *map[string]*mcpConnection
	availTools []interface{}
	history    []ChatMessage

	program       *tea.Program
	glamourStyle  string
	mdRenderer    *glamour.TermRenderer
	viewport      viewport.Model
	textarea      textarea.Model
	spinner       spinner.Model
	width         int
	height        int
	ready         bool
	mode          chatMode
	entries       []chatEntry
	streaming     bool
	cancelTurn    context.CancelFunc
	streamBuf     string
	streamRender  string
	lastRenderAt  time.Time
	activeTool    string
	lastUsage     string
	pendingConf   *confirmRequestMsg
	toolMgr       toolManagerState
	toolMgrCfg    *Config
	reloadingMCP  bool
}

var (
	chatHeaderStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	chatUserPrompt  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	chatUserText    = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	chatToolStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	chatErrStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	chatStatusStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	chatStatsStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("177"))
	chatInputBorder = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	chatConfBox     = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(lipgloss.Color("196")).Padding(1, 2)
)

func newChatTUIModel(ctx context.Context, serverURL, modelName, sysPrompt string, mcpClients *map[string]*mcpConnection, availableTools []interface{}, glamourStyle string) *chatTUIModel {
	ta := textarea.New()
	ta.Placeholder = "Type a message... (Enter to send, Alt+Enter for newline, /tools, /clear, /exit)"
	ta.Focus()
	ta.SetPromptFunc(2, func(lineIdx int) string {
		if lineIdx == 0 {
			return "> "
		}
		return "  "
	})
	ta.CharLimit = 0
	ta.SetHeight(3)
	ta.ShowLineNumbers = false
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Bold(true)

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))

	var history []ChatMessage
	if sysPrompt != "" {
		history = append(history, ChatMessage{Role: "system", Content: sysPrompt})
	}

	m := &chatTUIModel{
		ctx:          ctx,
		serverURL:    serverURL,
		modelName:    modelName,
		sysPrompt:    sysPrompt,
		mcpClients:   mcpClients,
		availTools:   availableTools,
		history:      history,
		glamourStyle: glamourStyle,
		textarea:     ta,
		spinner:      sp,
		mode:         chatModeNormal,
	}

	m.addWelcomeEntry()
	return m
}

func (m *chatTUIModel) addWelcomeEntry() {
	ascii := strings.TrimSpace(`
 █████╗ ██╗     ██████╗  █████╗ ██╗  ██╗ █████╗
██╔══██╗██║     ██╔══██╗██╔══██╗██║ ██╔╝██╔══██╗
███████║██║     ██████╔╝███████║█████╔╝ ███████║
██╔══██║██║     ██╔═══╝ ██╔══██║██╔═██╗ ██╔══██║
██║  ██║███████╗██║     ██║  ██║██║  ██╗██║  ██║
╚═╝  ╚═╝╚══════╝╚═╝     ╚═╝  ╚═╝╚═╝  ╚═╝╚═╝  ╚═╝`)

	var info strings.Builder
	info.WriteString(chatHeaderStyle.Render(ascii))
	info.WriteString("\n")
	info.WriteString(chatStatusStyle.Render(fmt.Sprintf("model: %s  •  tools: %d active  •  /tools  /clear  /exit", m.modelName, len(m.availTools))))

	m.entries = append(m.entries, chatEntry{
		kind:     entrySystem,
		raw:      info.String(),
		rendered: info.String(),
	})
}

func (m *chatTUIModel) initRenderer(width int) {
	wrap := width - 2
	if wrap < 20 {
		wrap = 20
	}
	styleCfg := styles.DarkStyleConfig
	if m.glamourStyle == "light" {
		styleCfg = styles.LightStyleConfig
	}
	zero := uint(0)
	styleCfg.Document.Margin = &zero
	styleCfg.Document.BlockPrefix = ""
	styleCfg.Document.BlockSuffix = ""

	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(styleCfg),
		glamour.WithWordWrap(wrap),
	)
	if err == nil {
		m.mdRenderer = r
	}
}

func (m *chatTUIModel) renderMarkdown(text string) string {
	if text == "" {
		return ""
	}
	if m.mdRenderer == nil {
		return text
	}
	out, err := m.mdRenderer.Render(text)
	if err != nil {
		return text
	}
	return strings.Trim(out, "\n")
}

func (m *chatTUIModel) renderEntry(e chatEntry) string {
	wrapWidth := m.viewport.Width - 2
	if wrapWidth < 20 {
		wrapWidth = 20
	}
	switch e.kind {
	case entrySystem:
		return e.raw
	case entryUser:
		wrapped := lipgloss.NewStyle().Width(wrapWidth).Render("> " + e.raw)
		return chatUserPrompt.Render("> ") + chatUserText.Render(strings.TrimPrefix(wrapped, "> "))
	case entryAssistant:
		return m.renderMarkdown(e.raw)
	case entryTool:
		return chatToolStyle.Width(wrapWidth).Render(e.raw)
	case entryError:
		return chatErrStyle.Width(wrapWidth).Render(e.raw)
	default:
		return e.raw
	}
}

func (m *chatTUIModel) rerenderAllEntries() {
	for i := range m.entries {
		m.entries[i].rendered = m.renderEntry(m.entries[i])
	}
	if m.streamBuf != "" {
		m.streamRender = m.renderMarkdown(m.streamBuf)
	}
}

func (m *chatTUIModel) refreshViewport(autoScroll bool) {
	if !m.ready {
		return
	}
	atBottom := m.viewport.AtBottom()

	parts := make([]string, 0, len(m.entries)+1)
	for _, e := range m.entries {
		if e.rendered != "" {
			parts = append(parts, e.rendered)
		}
	}
	if m.streamBuf != "" {
		rendered := m.streamRender
		if rendered == "" {
			rendered = m.streamBuf
		}
		parts = append(parts, rendered)
	}

	m.viewport.SetContent(strings.Join(parts, "\n\n"))
	if autoScroll && atBottom {
		m.viewport.GotoBottom()
	}
}

func (m *chatTUIModel) resizeLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	inputBoxHeight := 5 // 3 lines textarea + 2 border lines
	statusHeight := 1
	vpHeight := m.height - inputBoxHeight - statusHeight - 1
	if vpHeight < 3 {
		vpHeight = 3
	}

	taWidth := m.width - 6
	if taWidth < 20 {
		taWidth = 20
	}
	m.textarea.SetWidth(taWidth)

	if !m.ready {
		m.viewport = viewport.New(m.width, vpHeight)
		m.ready = true
	} else {
		m.viewport.Width = m.width
		m.viewport.Height = vpHeight
	}

	m.initRenderer(m.width)
	m.rerenderAllEntries()
	m.refreshViewport(true)
}

func (m *chatTUIModel) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.spinner.Tick)
}

func (m *chatTUIModel) startStreamingTurn() {
	turnCtx, cancel := context.WithCancel(m.ctx)
	m.cancelTurn = cancel
	m.streaming = true
	m.streamBuf = ""
	m.streamRender = ""
	m.activeTool = ""

	historyCopy := make([]ChatMessage, len(m.history))
	copy(historyCopy, m.history)
	clients := *m.mcpClients
	availTools := m.availTools
	prog := m.program
	serverURL := m.serverURL

	go func() {
		defer cancel()
		newHistory, err := sendToModelWithCallbacks(turnCtx, serverURL, clients, historyCopy, availTools, streamCallbacks{
			onToken: func(token string) {
				if prog != nil {
					prog.Send(streamTokenMsg{token: token})
				}
			},
			onTurnEnd: func(content string) {
				if prog != nil {
					prog.Send(streamTurnEndMsg{content: content})
				}
			},
			onToolStart: func(toolName string) {
				if prog != nil {
					prog.Send(streamToolStartMsg{toolName: toolName})
				}
			},
			onToolDenied: func(toolName string) {
				if prog != nil {
					prog.Send(streamToolDeniedMsg{toolName: toolName})
				}
			},
			onUsage: func(promptSpeed, genSpeed float64) {
				if prog != nil {
					prog.Send(streamUsageMsg{promptSpeed: promptSpeed, genSpeed: genSpeed})
				}
			},
			onWarning: func(msg string) {
				if prog != nil {
					prog.Send(streamWarningMsg{text: msg})
				}
			},
			onConfirmTool: func(toolName, argumentsJSON string) bool {
				if prog == nil {
					return false
				}
				replyCh := make(chan bool, 1)
				prog.Send(confirmRequestMsg{
					toolName: toolName,
					argsJSON: argumentsJSON,
					reply:    replyCh,
				})
				select {
				case allowed := <-replyCh:
					return allowed
				case <-turnCtx.Done():
					return false
				}
			},
		})
		if prog != nil {
			prog.Send(streamDoneMsg{history: newHistory, err: err})
		}
	}()
}

func (m *chatTUIModel) reloadMCPToolsCmd() tea.Cmd {
	ctx := m.ctx
	oldClients := *m.mcpClients
	return func() tea.Msg {
		for _, c := range oldClients {
			c.Client.Close()
		}
		newClients, err := startMCPClients(ctx)
		if err != nil {
			return toolsReloadedMsg{err: err}
		}
		newTools, err := getAllAvailableTools(ctx, newClients)
		if err != nil {
			return toolsReloadedMsg{clients: newClients, err: err}
		}
		return toolsReloadedMsg{clients: newClients, tools: newTools}
	}
}

func (m *chatTUIModel) appendEntry(kind entryKind, raw string) {
	e := chatEntry{kind: kind, raw: raw}
	e.rendered = m.renderEntry(e)
	m.entries = append(m.entries, e)
}

func (m *chatTUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resizeLayout()
		return m, nil

	case spinner.TickMsg:
		if m.streaming || m.reloadingMCP {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)

	case streamTokenMsg:
		m.activeTool = ""
		m.streamBuf += msg.token
		if strings.Contains(msg.token, "\n") || time.Since(m.lastRenderAt) >= 60*time.Millisecond {
			m.streamRender = m.renderMarkdown(m.streamBuf)
			m.lastRenderAt = time.Now()
		}
		m.refreshViewport(true)
		return m, nil

	case streamTurnEndMsg:
		if strings.TrimSpace(m.streamBuf) != "" {
			m.appendEntry(entryAssistant, m.streamBuf)
		}
		m.streamBuf = ""
		m.streamRender = ""
		m.refreshViewport(true)
		return m, nil

	case streamToolStartMsg:
		m.activeTool = msg.toolName
		m.appendEntry(entryTool, fmt.Sprintf("[Using Tool: %s...]", msg.toolName))
		m.refreshViewport(true)
		return m, nil

	case streamToolDeniedMsg:
		m.activeTool = ""
		m.appendEntry(entryError, fmt.Sprintf("[Execution denied by user: %s]", msg.toolName))
		m.refreshViewport(true)
		return m, nil

	case streamUsageMsg:
		m.lastUsage = fmt.Sprintf("[ Prompt: %.1f t/s | Generation: %.1f t/s ]", msg.promptSpeed, msg.genSpeed)
		return m, nil

	case streamWarningMsg:
		m.appendEntry(entryTool, msg.text)
		m.refreshViewport(true)
		return m, nil

	case confirmRequestMsg:
		req := msg
		m.pendingConf = &req
		m.mode = chatModeConfirm
		return m, nil

	case streamDoneMsg:
		m.streaming = false
		m.activeTool = ""
		m.cancelTurn = nil
		if m.streamBuf != "" {
			m.appendEntry(entryAssistant, m.streamBuf)
			m.streamBuf = ""
			m.streamRender = ""
		}
		if msg.err != nil {
			if msg.err == context.Canceled {
				m.appendEntry(entryTool, "[Generation cancelled]")
			} else {
				m.appendEntry(entryError, fmt.Sprintf("[Error: %v]", msg.err))
			}
		} else {
			m.history = msg.history
		}
		m.refreshViewport(true)
		return m, nil

	case toolsReloadedMsg:
		m.reloadingMCP = false
		if msg.clients != nil {
			*m.mcpClients = msg.clients
		}
		if msg.err != nil {
			m.appendEntry(entryError, fmt.Sprintf("[Error reloading tools: %v]", msg.err))
		} else {
			m.availTools = msg.tools
			m.appendEntry(entryTool, fmt.Sprintf("[Tools reloaded: %d active from %d servers]", len(m.availTools), len(*m.mcpClients)))
		}
		m.refreshViewport(true)
		return m, nil

	case tea.MouseMsg:
		if m.mode == chatModeNormal && m.ready {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		return m, nil

	case tea.KeyMsg:
		switch m.mode {
		case chatModeConfirm:
			return m.handleConfirmKey(msg)
		case chatModeTools:
			return m.handleToolsKey(msg)
		default:
			return m.handleChatKey(msg)
		}
	}

	return m, tea.Batch(cmds...)
}

func (m *chatTUIModel) handleConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.pendingConf == nil {
		m.mode = chatModeNormal
		return m, nil
	}
	switch msg.String() {
	case "y", "Y":
		m.pendingConf.reply <- true
		m.pendingConf = nil
		m.mode = chatModeNormal
	case "n", "N", "esc", "enter":
		m.pendingConf.reply <- false
		m.pendingConf = nil
		m.mode = chatModeNormal
	case "ctrl+c":
		m.pendingConf.reply <- false
		m.pendingConf = nil
		m.mode = chatModeNormal
		if m.cancelTurn != nil {
			m.cancelTurn()
		}
	}
	return m, nil
}

func (m *chatTUIModel) handleToolsKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		m.toolMgr.MoveUp()
	case "down", "j":
		m.toolMgr.MoveDown()
	case " ":
		m.toolMgr.ToggleEnabled()
	case "c":
		m.toolMgr.ToggleConfirm()
	case "enter", "s":
		m.toolMgr.ApplyToConfig(m.toolMgrCfg)
		if err := saveConfig(m.toolMgrCfg); err != nil {
			m.appendEntry(entryError, fmt.Sprintf("[Error saving tool config: %v]", err))
			m.mode = chatModeNormal
			m.refreshViewport(true)
			return m, nil
		}
		m.mode = chatModeNormal
		m.reloadingMCP = true
		m.appendEntry(entryTool, "[Tool configuration saved. Reloading MCP clients...]")
		m.refreshViewport(true)
		return m, tea.Batch(m.reloadMCPToolsCmd(), m.spinner.Tick)
	case "esc", "q", "ctrl+c":
		m.mode = chatModeNormal
	}
	return m, nil
}

func (m *chatTUIModel) handleChatKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		if m.streaming && m.cancelTurn != nil {
			m.cancelTurn()
			return m, nil
		}
		return m, tea.Quit

	case "esc":
		if m.streaming && m.cancelTurn != nil {
			m.cancelTurn()
			return m, nil
		}
		return m, nil

	case "pgup", "pgdown":
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd

	case "alt+enter", "ctrl+j":
		m.textarea.InsertString("\n")
		return m, nil

	case "enter":
		if m.streaming || m.reloadingMCP {
			return m, nil
		}
		input := strings.TrimSpace(m.textarea.Value())
		m.textarea.Reset()
		if input == "" {
			return m, nil
		}

		switch input {
		case "/exit", "/quit":
			return m, tea.Quit
		case "/clear":
			m.history = nil
			if m.sysPrompt != "" {
				m.history = append(m.history, ChatMessage{Role: "system", Content: m.sysPrompt})
			}
			m.entries = nil
			m.addWelcomeEntry()
			m.appendEntry(entryTool, "[Chat history cleared]")
			m.refreshViewport(true)
			return m, nil
		case "/tools":
			cfg, err := loadConfig()
			if err != nil {
				m.appendEntry(entryError, fmt.Sprintf("[Error loading configuration: %v]", err))
				m.refreshViewport(true)
				return m, nil
			}
			m.toolMgrCfg = cfg
			m.toolMgr = newToolManagerState(cfg)
			m.mode = chatModeTools
			return m, nil
		}

		m.appendEntry(entryUser, input)
		m.history = append(m.history, ChatMessage{Role: "user", Content: input})
		m.refreshViewport(true)
		m.viewport.GotoBottom()
		m.startStreamingTurn()
		return m, m.spinner.Tick
	}

	var cmd tea.Cmd
	m.textarea, cmd = m.textarea.Update(msg)
	return m, cmd
}

func (m *chatTUIModel) View() string {
	if !m.ready {
		return "Initializing Alpaka TUI..."
	}

	if m.mode == chatModeTools {
		box := tmBoxStyle.Render(m.toolMgr.Render("🦙 Alpaka Tool & MCP Manager"))
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	}

	if m.mode == chatModeConfirm && m.pendingConf != nil {
		prompt := strings.TrimSpace(formatConfirmationPrompt(m.pendingConf.toolName, m.pendingConf.argsJSON))
		body := prompt + "\n\n" + tmTitleStyle.Render("Allow execution? [y/N]")
		box := chatConfBox.MaxWidth(m.width - 4).Render(body)
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	}

	var status string
	switch {
	case m.reloadingMCP:
		status = m.spinner.View() + " Reloading MCP tools..."
	case m.streaming && m.activeTool != "":
		status = m.spinner.View() + fmt.Sprintf(" Running tool %s... (Esc to cancel)", m.activeTool)
	case m.streaming:
		status = m.spinner.View() + " Generating... (Esc to cancel)"
	default:
		left := chatStatusStyle.Render(fmt.Sprintf("Model: %s • Tools: %d • PgUp/PgDn scroll • /tools • /clear • /exit", m.modelName, len(m.availTools)))
		if m.lastUsage != "" {
			status = left + "  " + chatStatsStyle.Render(m.lastUsage)
		} else {
			status = left
		}
	}

	inputBox := chatInputBorder.Width(m.width - 2).Render(m.textarea.View())
	return fmt.Sprintf("%s\n%s\n%s", m.viewport.View(), status, inputBox)
}

func startChatTUI(ctx context.Context, serverURL, modelName string, mcpClients *map[string]*mcpConnection, sysPrompt string, availableTools []interface{}) error {
	// Detect dark/light theme before Bubbletea takes over stdin/stdout so OSC queries don't leak.
	style := "dark"
	if !lipgloss.HasDarkBackground() {
		style = "light"
	}

	m := newChatTUIModel(ctx, serverURL, modelName, sysPrompt, mcpClients, availableTools, style)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	m.program = p

	_, err := p.Run()
	if m.cancelTurn != nil {
		m.cancelTurn()
	}
	return err
}
