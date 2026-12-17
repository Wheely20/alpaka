package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"
	"time"
	"unicode"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"
)

type chatMode int

const (
	chatModeNormal chatMode = iota
	chatModeConfirm
	chatModeTools
	chatModeModel
)

type entryKind int

const (
	entrySystem entryKind = iota
	entryUser
	entryThinking
	entryAssistant
	entryTool
	entryError
)

type chatEntry struct {
	kind     entryKind
	raw      string
	rendered string
	duration time.Duration
}

// chatSelection tracks an in-app mouse text selection in content coordinates
// (row = line index in viewport content, col = visible cell column).
type chatSelection struct {
	anchorRow int
	anchorCol int
	curRow    int
	curCol    int
	dragging  bool
	hasRange  bool

	lastClickAt  time.Time
	lastClickRow int
	lastClickCol int
}

func (s *chatSelection) clear() {
	s.dragging = false
	s.hasRange = false
}

func (s chatSelection) ordered() (startRow, startCol, endRow, endCol int) {
	if s.anchorRow < s.curRow || (s.anchorRow == s.curRow && s.anchorCol <= s.curCol) {
		return s.anchorRow, s.anchorCol, s.curRow, s.curCol
	}
	return s.curRow, s.curCol, s.anchorRow, s.anchorCol
}

func selectionBoundsForRow(s chatSelection, row, lineWidth int) (left, right int, ok bool) {
	if !s.hasRange {
		return 0, 0, false
	}
	startRow, startCol, endRow, endCol := s.ordered()
	if row < startRow || row > endRow {
		return 0, 0, false
	}
	switch {
	case startRow == endRow:
		left, right = startCol, endCol
	case row == startRow:
		left, right = startCol, lineWidth
	case row == endRow:
		left, right = 0, endCol
	default:
		left, right = 0, lineWidth
	}
	if left < 0 {
		left = 0
	}
	if right > lineWidth {
		right = lineWidth
	}
	if right <= left {
		return 0, 0, false
	}
	return left, right, true
}

func applySelectionHighlight(content string, s chatSelection) string {
	if !s.hasRange || content == "" {
		return content
	}
	lines := strings.Split(content, "\n")
	startRow, _, endRow, _ := s.ordered()
	if startRow < 0 {
		startRow = 0
	}
	if endRow >= len(lines) {
		endRow = len(lines) - 1
	}
	for r := startRow; r <= endRow; r++ {
		line := lines[r]
		w := ansi.StringWidth(line)
		left, right, ok := selectionBoundsForRow(s, r, w)
		if !ok {
			continue
		}
		before := ansi.Cut(line, 0, left)
		mid := ansi.Cut(line, left, right)
		after := ansi.Cut(line, right, w)
		lines[r] = before + chatSelStyle.Render(ansi.Strip(mid)) + after
	}
	return strings.Join(lines, "\n")
}

func extractSelectedText(content string, s chatSelection) string {
	if !s.hasRange || content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	startRow, _, endRow, _ := s.ordered()
	if startRow < 0 {
		startRow = 0
	}
	if endRow >= len(lines) {
		endRow = len(lines) - 1
	}
	var out []string
	for r := startRow; r <= endRow; r++ {
		plain := ansi.Strip(lines[r])
		w := ansi.StringWidth(plain)
		left, right, ok := selectionBoundsForRow(s, r, w)
		if !ok {
			if r > startRow && r < endRow {
				out = append(out, "")
			}
			continue
		}
		seg := ansi.Cut(plain, left, right)
		if r < endRow {
			seg = strings.TrimRight(seg, " ")
		}
		out = append(out, seg)
	}
	return strings.Join(out, "\n")
}

func wordBoundsAtCol(line string, col int) (left, right int, ok bool) {
	plain := ansi.Strip(line)
	runes := []rune(plain)
	if len(runes) == 0 {
		return 0, 0, false
	}

	// Map display column to rune index
	curCol := 0
	runeIdx := -1
	for i, r := range runes {
		rw := ansi.StringWidth(string(r))
		if col >= curCol && col < curCol+rw {
			runeIdx = i
			break
		}
		curCol += rw
	}
	if runeIdx < 0 {
		return 0, 0, false
	}

	isWord := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == '/'
	}
	if !isWord(runes[runeIdx]) {
		return 0, 0, false
	}

	start := runeIdx
	for start > 0 && isWord(runes[start-1]) {
		start--
	}
	end := runeIdx + 1
	for end < len(runes) && isWord(runes[end]) {
		end++
	}

	left = ansi.StringWidth(string(runes[:start]))
	right = ansi.StringWidth(string(runes[:end]))
	return left, right, right > left
}

// Bubbletea messages from the background streaming goroutine
type streamTokenMsg struct{ token string }
type streamThinkingMsg struct{ token string }
type streamTurnEndMsg struct{ content string }
type streamToolStartMsg struct{ toolName string }
type streamToolDeniedMsg struct{ toolName string }
type streamUsageMsg struct {
	promptSpeed, genSpeed float64
	usedTokens            int
}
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
	ctx              context.Context
	serverURL        string
	modelName        string
	modelMeta        GGUFMetadata
	ctxSize          int
	usedTokens       int
	supportsThinking bool
	showThinking     bool
	thinkingSetting  ThinkingSetting
	modelPanelIdx    int
	sysPrompt        string
	mcpClients *map[string]*mcpConnection
	availTools []interface{}
	history    []ChatMessage

	program      *tea.Program
	glamourStyle string
	mdRenderer   *glamour.TermRenderer
	viewport     viewport.Model
	textarea     textarea.Model
	spinner      spinner.Model
	width        int
	height       int
	ready        bool
	mode         chatMode
	entries      []chatEntry
	plainContent string
	sel          chatSelection
	streaming    bool
	cancelTurn   context.CancelFunc
	thinkBuf     string
	thinkStart   time.Time
	thinkingNow  bool
	streamBuf    string
	streamRender string
	lastRenderAt time.Time
	activeTool   string
	lastUsage    string
	pendingConf  *confirmRequestMsg
	toolMgr      toolManagerState
	toolMgrCfg   *Config
	reloadingMCP bool
}

var (
	chatHeaderStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("205"))
	chatUserPrompt   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	chatUserText     = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	chatToolStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	chatErrStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	chatStatusStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	chatThinkHeaderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("244")).Italic(true)
	chatThinkBodyStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("242"))
	chatStatsStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("177"))
	chatCtxOkStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	chatCtxWarnStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	chatCtxCritStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	chatSelStyle         = lipgloss.NewStyle().Background(lipgloss.Color("#2563eb")).Foreground(lipgloss.Color("#ffffff"))
	chatInputBorder      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1)
	chatModelBorder      = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("39")).Padding(0, 2)
	chatSliderGreen      = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42"))
	chatSliderOrange     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	chatSliderRed        = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196"))
	chatSliderTrack      = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
	chatConfBox          = lipgloss.NewStyle().Border(lipgloss.DoubleBorder()).BorderForeground(lipgloss.Color("196")).Padding(1, 2)
)

func newChatTUIModel(ctx context.Context, serverURL, modelName string, ctxSize int, meta GGUFMetadata, initialThink string, sysPrompt string, mcpClients *map[string]*mcpConnection, availableTools []interface{}, glamourStyle string) *chatTUIModel {
	ta := textarea.New()
	ta.Placeholder = "Type a message... (Enter to send, Alt+Enter for newline, /tools, /clear, /exit)"
	ta.Focus()
	ta.SetPromptFunc(2, func(info textarea.PromptInfo) string {
		if info.LineNumber == 0 {
			return "> "
		}
		return "  "
	})
	ta.CharLimit = 0
	ta.SetHeight(3)
	ta.ShowLineNumbers = false

	taStyles := textarea.DefaultDarkStyles()
	if glamourStyle == "light" {
		taStyles = textarea.DefaultLightStyles()
	}
	taStyles.Focused.CursorLine = lipgloss.NewStyle()
	taStyles.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Bold(true)
	ta.SetStyles(taStyles)

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("205"))

	var history []ChatMessage
	if sysPrompt != "" {
		history = append(history, ChatMessage{Role: "system", Content: sysPrompt})
	}

	m := &chatTUIModel{
		ctx:              ctx,
		serverURL:        serverURL,
		modelName:        modelName,
		modelMeta:        meta,
		ctxSize:          ctxSize,
		supportsThinking: meta.SupportsThinking,
		thinkingSetting: ThinkingSetting{
			Mode:  meta.ThinkingMode,
			Value: initialThink,
		},
		sysPrompt:    sysPrompt,
		mcpClients:   mcpClients,
		availTools:   availableTools,
		history:      history,
		glamourStyle: glamourStyle,
		textarea:     ta,
		spinner:      sp,
		mode:         chatModeNormal,
	}
	m.modelPanelIdx = m.currentThinkingIndex()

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
	metaLine := fmt.Sprintf("model: %s  •  tools: %d active  •  /model  /tools  /regen  /clear  /exit", m.modelName, len(m.availTools))
	if m.supportsThinking {
		metaLine += "  •  Ctrl+T thinking"
	}
	info.WriteString(chatStatusStyle.Render(metaLine))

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
	wrapWidth := m.viewport.Width() - 2
	if wrapWidth < 20 {
		wrapWidth = 20
	}
	switch e.kind {
	case entrySystem:
		return e.raw
	case entryUser:
		wrapped := lipgloss.NewStyle().Width(wrapWidth).Render("> " + e.raw)
		return chatUserPrompt.Render("> ") + chatUserText.Render(strings.TrimPrefix(wrapped, "> "))
	case entryThinking:
		dur := formatThoughtDuration(e.duration)
		if !m.showThinking {
			return chatThinkHeaderStyle.Render(fmt.Sprintf("> Thought for %s", dur))
		}
		header := chatThinkHeaderStyle.Render(fmt.Sprintf("v Thought for %s", dur))
		body := chatThinkBodyStyle.Width(wrapWidth).Render(strings.TrimSpace(e.raw))
		return header + "\n" + body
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

func (m *chatTUIModel) syncViewportHighlight() {
	if !m.ready {
		return
	}
	if m.sel.hasRange {
		m.viewport.SetContent(applySelectionHighlight(m.plainContent, m.sel))
	} else {
		m.viewport.SetContent(m.plainContent)
	}
}

func (m *chatTUIModel) refreshViewport(autoScroll bool) {
	if !m.ready {
		return
	}
	atBottom := m.viewport.AtBottom()

	parts := make([]string, 0, len(m.entries)+2)
	for _, e := range m.entries {
		if e.rendered != "" {
			parts = append(parts, e.rendered)
		}
	}
	if m.thinkBuf != "" && m.showThinking {
		wrapWidth := m.viewport.Width() - 2
		if wrapWidth < 20 {
			wrapWidth = 20
		}
		header := chatThinkHeaderStyle.Render("v Thinking...")
		body := chatThinkBodyStyle.Width(wrapWidth).Render(strings.TrimSpace(m.thinkBuf))
		parts = append(parts, header+"\n"+body)
	}
	if m.streamBuf != "" {
		rendered := m.streamRender
		if rendered == "" {
			rendered = m.streamBuf
		}
		parts = append(parts, rendered)
	}

	m.plainContent = strings.Join(parts, "\n\n")
	m.syncViewportHighlight()
	if autoScroll && atBottom {
		m.viewport.GotoBottom()
	}
}

func (m *chatTUIModel) clearSelection() {
	if m.sel.hasRange || m.sel.dragging {
		m.sel.clear()
		m.syncViewportHighlight()
	}
}

func (m *chatTUIModel) resizeLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	inputBoxHeight := 5 // 3 lines textarea + 2 border lines
	statusHeight := 1
	panelHeight := 0
	if m.mode == chatModeModel {
		panelHeight = lipgloss.Height(m.renderModelPanel()) + 1
	}
	vpHeight := m.height - inputBoxHeight - statusHeight - 1 - panelHeight
	if vpHeight < 3 {
		vpHeight = 3
	}

	taWidth := m.width - 6
	if taWidth < 20 {
		taWidth = 20
	}
	m.textarea.SetWidth(taWidth)

	if !m.ready {
		m.viewport = viewport.New(viewport.WithWidth(m.width), viewport.WithHeight(vpHeight))
		m.ready = true
	} else {
		m.viewport.SetWidth(m.width)
		m.viewport.SetHeight(vpHeight)
	}

	// Re-wrapping changes line coordinates, so clear any stale selection.
	m.sel.clear()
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
	m.thinkBuf = ""
	m.thinkStart = time.Time{}
	m.thinkingNow = false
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
			thinking: m.thinkingSetting,
			onToken: func(token string) {
				if prog != nil {
					prog.Send(streamTokenMsg{token: token})
				}
			},
			onThinking: func(token string) {
				if prog != nil {
					prog.Send(streamThinkingMsg{token: token})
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
			onUsage: func(promptSpeed, genSpeed float64, usedTokens int) {
				if prog != nil {
					prog.Send(streamUsageMsg{promptSpeed: promptSpeed, genSpeed: genSpeed, usedTokens: usedTokens})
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

func (m *chatTUIModel) finalizeThinking() {
	if strings.TrimSpace(m.thinkBuf) != "" {
		dur := time.Since(m.thinkStart)
		e := chatEntry{
			kind:     entryThinking,
			raw:      m.thinkBuf,
			duration: dur,
		}
		e.rendered = m.renderEntry(e)
		m.entries = append(m.entries, e)
	}
	m.thinkBuf = ""
	m.thinkStart = time.Time{}
	m.thinkingNow = false
}

func (m *chatTUIModel) hasThinkingEntries() bool {
	if m.thinkBuf != "" {
		return true
	}
	for _, e := range m.entries {
		if e.kind == entryThinking {
			return true
		}
	}
	return false
}

func (m *chatTUIModel) prepareRegenerate() bool {
	trimmed, ok := truncateHistoryToLastUser(m.history)
	if !ok {
		return false
	}
	m.history = trimmed
	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].kind == entryUser {
			m.entries = m.entries[:i+1]
			break
		}
	}
	m.refreshViewport(true)
	m.viewport.GotoBottom()
	return true
}

func (m *chatTUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		newStyle := "dark"
		if !msg.IsDark() {
			newStyle = "light"
		}
		if newStyle != m.glamourStyle {
			m.glamourStyle = newStyle
			if m.ready {
				m.initRenderer(m.width)
				m.rerenderAllEntries()
				m.refreshViewport(false)
			}
		}
		return m, nil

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

	case streamThinkingMsg:
		m.activeTool = ""
		m.supportsThinking = true
		if !m.thinkingNow {
			m.thinkingNow = true
			m.thinkStart = time.Now()
		}
		m.thinkBuf += msg.token
		if m.showThinking {
			m.refreshViewport(true)
		}
		return m, nil

	case streamTokenMsg:
		m.activeTool = ""
		if m.thinkingNow || m.thinkBuf != "" {
			m.finalizeThinking()
		}
		m.streamBuf += msg.token
		if strings.Contains(msg.token, "\n") || time.Since(m.lastRenderAt) >= 60*time.Millisecond {
			m.streamRender = m.renderMarkdown(m.streamBuf)
			m.lastRenderAt = time.Now()
		}
		m.refreshViewport(true)
		return m, nil

	case streamTurnEndMsg:
		if m.thinkingNow || m.thinkBuf != "" {
			m.finalizeThinking()
		}
		if strings.TrimSpace(m.streamBuf) != "" {
			m.appendEntry(entryAssistant, m.streamBuf)
		}
		m.streamBuf = ""
		m.streamRender = ""
		m.refreshViewport(true)
		return m, nil

	case streamToolStartMsg:
		if m.thinkingNow || m.thinkBuf != "" {
			m.finalizeThinking()
		}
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
		if msg.usedTokens > 0 {
			m.usedTokens = msg.usedTokens
		}
		if msg.promptSpeed > 0 || msg.genSpeed > 0 {
			m.lastUsage = fmt.Sprintf("[ Prompt: %.1f t/s | Generation: %.1f t/s ]", msg.promptSpeed, msg.genSpeed)
		}
		return m, nil

	case streamWarningMsg:
		m.appendEntry(entryTool, msg.text)
		m.refreshViewport(true)
		return m, nil

	case confirmRequestMsg:
		req := msg
		m.pendingConf = &req
		m.clearSelection()
		m.mode = chatModeConfirm
		return m, nil

	case streamDoneMsg:
		m.streaming = false
		m.activeTool = ""
		m.cancelTurn = nil
		if m.thinkingNow || m.thinkBuf != "" {
			m.finalizeThinking()
		}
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

	case tea.MouseWheelMsg:
		if m.mode == chatModeNormal && m.ready {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		return m, nil

	case tea.MouseClickMsg:
		if m.mode == chatModeNormal && m.ready {
			return m.handleMouseClick(msg)
		}
		return m, nil

	case tea.MouseMotionMsg:
		if m.mode == chatModeNormal && m.ready {
			return m.handleMouseMotion(msg)
		}
		return m, nil

	case tea.MouseReleaseMsg:
		if m.mode == chatModeNormal && m.ready {
			return m.handleMouseRelease(msg)
		}
		return m, nil

	case tea.KeyPressMsg:
		switch m.mode {
		case chatModeConfirm:
			return m.handleConfirmKey(msg)
		case chatModeTools:
			return m.handleToolsKey(msg)
		case chatModeModel:
			return m.handleModelKey(msg)
		default:
			return m.handleChatKey(msg)
		}
	}

	return m, tea.Batch(cmds...)
}

func (m *chatTUIModel) handleMouseClick(msg tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if msg.Button != tea.MouseLeft {
		m.clearSelection()
		return m, nil
	}
	if msg.Y < 0 || msg.Y >= m.viewport.Height() {
		m.clearSelection()
		return m, nil
	}

	row := msg.Y + m.viewport.YOffset()
	col := msg.X
	now := time.Now()

	// Double-click selects the word under the cursor.
	if now.Sub(m.sel.lastClickAt) < 400*time.Millisecond && row == m.sel.lastClickRow && col == m.sel.lastClickCol {
		lines := strings.Split(m.plainContent, "\n")
		if row >= 0 && row < len(lines) {
			if left, right, ok := wordBoundsAtCol(lines[row], col); ok {
				m.sel.anchorRow = row
				m.sel.anchorCol = left
				m.sel.curRow = row
				m.sel.curCol = right
				m.sel.dragging = false
				m.sel.hasRange = true
				m.sel.lastClickAt = time.Time{}
				m.syncViewportHighlight()
				return m, nil
			}
		}
	}

	m.sel.lastClickAt = now
	m.sel.lastClickRow = row
	m.sel.lastClickCol = col
	m.sel.anchorRow = row
	m.sel.anchorCol = col
	m.sel.curRow = row
	m.sel.curCol = col
	m.sel.dragging = true
	m.sel.hasRange = false
	m.syncViewportHighlight()
	return m, nil
}

func (m *chatTUIModel) handleMouseMotion(msg tea.MouseMotionMsg) (tea.Model, tea.Cmd) {
	if !m.sel.dragging {
		return m, nil
	}
	y := msg.Y
	if y < 0 {
		m.viewport.ScrollUp(1)
		y = 0
	} else if y >= m.viewport.Height() {
		m.viewport.ScrollDown(1)
		y = m.viewport.Height() - 1
	}
	x := msg.X
	if x < 0 {
		x = 0
	}
	if x > m.width {
		x = m.width
	}

	m.sel.curRow = y + m.viewport.YOffset()
	m.sel.curCol = x
	m.sel.hasRange = m.sel.anchorRow != m.sel.curRow || m.sel.anchorCol != m.sel.curCol
	m.syncViewportHighlight()
	return m, nil
}

func (m *chatTUIModel) handleMouseRelease(msg tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if !m.sel.dragging {
		return m, nil
	}
	y := msg.Y
	if y < 0 {
		y = 0
	} else if y >= m.viewport.Height() {
		y = m.viewport.Height() - 1
	}
	x := msg.X
	if x < 0 {
		x = 0
	}
	if x > m.width {
		x = m.width
	}
	m.sel.curRow = y + m.viewport.YOffset()
	m.sel.curCol = x
	m.sel.dragging = false
	m.sel.hasRange = m.sel.anchorRow != m.sel.curRow || m.sel.anchorCol != m.sel.curCol
	m.syncViewportHighlight()
	return m, nil
}

func (m *chatTUIModel) copySelectionCmd() tea.Cmd {
	text := extractSelectedText(m.plainContent, m.sel)
	if text == "" {
		return nil
	}
	_ = clipboard.WriteAll(text)
	return tea.SetClipboard(text)
}

func (m *chatTUIModel) handleConfirmKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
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

func (m *chatTUIModel) handleToolsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k":
		m.toolMgr.MoveUp()
	case "down", "j":
		m.toolMgr.MoveDown()
	case "space", " ":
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

func (m *chatTUIModel) currentThinkingIndex() int {
	opts := m.modelMeta.ThinkingOptions
	if len(opts) == 0 {
		return 0
	}
	target := strings.ToLower(strings.TrimSpace(m.thinkingSetting.Value))
	if target == "" {
		target = defaultThinkingValue(m.modelMeta.ThinkingMode)
	}
	for i, opt := range opts {
		if opt == target {
			return i
		}
	}
	return 0
}

func sliderStyleForOption(opt string) lipgloss.Style {
	switch strings.ToLower(opt) {
	case "off", "high":
		return chatSliderRed
	case "medium":
		return chatSliderOrange
	case "on", "low":
		return chatSliderGreen
	default:
		return chatSliderGreen
	}
}

func renderThinkingSlider(options []string, activeIdx int) string {
	if len(options) == 0 {
		return ""
	}
	if activeIdx < 0 {
		activeIdx = 0
	}
	if activeIdx >= len(options) {
		activeIdx = len(options) - 1
	}

	var parts []string
	for i, opt := range options {
		if i == activeIdx {
			parts = append(parts, sliderStyleForOption(opt).Render("● "+opt))
		} else {
			parts = append(parts, chatStatusStyle.Render("○ "+opt))
		}
	}
	sep := chatSliderTrack.Render(" ─── ")
	return chatStatusStyle.Render("◄ ") + strings.Join(parts, sep) + chatStatusStyle.Render(" ►")
}

func (m *chatTUIModel) renderModelPanel() string {
	displayName := m.modelMeta.Name
	if displayName == "" {
		displayName = m.modelName
	}
	var extras []string
	if m.modelMeta.Architecture != "" {
		extras = append(extras, m.modelMeta.Architecture)
	}
	if m.modelMeta.SizeLabel != "" {
		extras = append(extras, m.modelMeta.SizeLabel)
	}
	if len(extras) > 0 {
		displayName = fmt.Sprintf("%s (%s)", displayName, strings.Join(extras, ", "))
	}

	ctxLine := fmt.Sprintf("%d tokens (active)", m.ctxSize)
	if m.modelMeta.ContextLength > 0 {
		ctxLine = fmt.Sprintf("%d tokens (active: %d)", m.modelMeta.ContextLength, m.ctxSize)
	}

	var thinkLine string
	var hintLine string
	switch m.modelMeta.ThinkingMode {
	case ThinkingModeToggle, ThinkingModeLevels:
		thinkLine = renderThinkingSlider(m.modelMeta.ThinkingOptions, m.modelPanelIdx)
		hintLine = "←/→ adjust • Enter apply • Esc close"
	case ThinkingModeAlways:
		thinkLine = chatStatusStyle.Render("always on (fixed by model)")
		hintLine = "Enter / Esc close"
	default:
		thinkLine = chatStatusStyle.Render("not supported by this model")
		hintLine = "Enter / Esc close"
	}

	var b strings.Builder
	b.WriteString(tmSectionStyle.Render("Model Settings"))
	b.WriteString("\n")
	fmt.Fprintf(&b, "Model:       %s\n", displayName)
	fmt.Fprintf(&b, "Max Context: %s\n", ctxLine)
	fmt.Fprintf(&b, "Thinking:    %s\n", thinkLine)
	b.WriteString(chatStatusStyle.Render(hintLine))

	boxWidth := m.width - 2
	if boxWidth < 20 {
		boxWidth = 20
	}
	return chatModelBorder.Width(boxWidth).Render(b.String())
}

func (m *chatTUIModel) handleModelKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	opts := m.modelMeta.ThinkingOptions
	switch strings.ToLower(msg.Keystroke()) {
	case "left", "h":
		if len(opts) > 0 && m.modelPanelIdx > 0 {
			m.modelPanelIdx--
		}
	case "right", "l":
		if len(opts) > 0 && m.modelPanelIdx < len(opts)-1 {
			m.modelPanelIdx++
		}
	case "enter":
		if len(opts) > 0 && m.modelPanelIdx >= 0 && m.modelPanelIdx < len(opts) {
			m.thinkingSetting = ThinkingSetting{
				Mode:  m.modelMeta.ThinkingMode,
				Value: opts[m.modelPanelIdx],
			}
		}
		m.mode = chatModeNormal
		m.textarea.Focus()
		m.resizeLayout()
	case "esc", "q", "ctrl+c":
		m.modelPanelIdx = m.currentThinkingIndex()
		m.mode = chatModeNormal
		m.textarea.Focus()
		m.resizeLayout()
	}
	return m, nil
}

func (m *chatTUIModel) handleChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch strings.ToLower(msg.Keystroke()) {
	case "super+c", "meta+c", "ctrl+shift+c":
		if m.sel.hasRange {
			return m, m.copySelectionCmd()
		}
		return m, nil

	case "ctrl+c":
		if m.sel.hasRange {
			return m, m.copySelectionCmd()
		}
		if m.streaming && m.cancelTurn != nil {
			m.cancelTurn()
			return m, nil
		}
		return m, tea.Quit

	case "esc":
		if m.sel.hasRange {
			m.clearSelection()
			return m, nil
		}
		if m.streaming && m.cancelTurn != nil {
			m.cancelTurn()
			return m, nil
		}
		return m, nil

	case "ctrl+t":
		if m.supportsThinking || m.hasThinkingEntries() {
			m.showThinking = !m.showThinking
			m.rerenderAllEntries()
			m.refreshViewport(false)
		}
		return m, nil

	case "pgup", "pgdown", "ctrl+u", "ctrl+d":
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd

	case "alt+enter", "ctrl+j":
		m.clearSelection()
		m.textarea.InsertString("\n")
		return m, nil

	case "enter":
		m.clearSelection()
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
			m.usedTokens = 0
			m.lastUsage = ""
			m.entries = nil
			m.addWelcomeEntry()
			m.refreshViewport(true)
			return m, nil
		case "/model":
			m.modelPanelIdx = m.currentThinkingIndex()
			m.mode = chatModeModel
			m.textarea.Blur()
			m.resizeLayout()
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
		case "/regen", "/regenerate":
			if !m.prepareRegenerate() {
				m.appendEntry(entryTool, "[Nothing to regenerate]")
				m.refreshViewport(true)
				return m, nil
			}
			m.startStreamingTurn()
			return m, m.spinner.Tick
		}

		m.appendEntry(entryUser, input)
		m.history = append(m.history, ChatMessage{Role: "user", Content: input})
		m.refreshViewport(true)
		m.viewport.GotoBottom()
		m.startStreamingTurn()
		return m, m.spinner.Tick
	}

	// Typing clears any active selection.
	m.clearSelection()
	var cmd tea.Cmd
	m.textarea, cmd = m.textarea.Update(msg)
	return m, cmd
}

func (m *chatTUIModel) View() tea.View {
	var content string
	switch {
	case !m.ready:
		content = "Initializing Alpaka..."
	case m.mode == chatModeTools:
		box := tmBoxStyle.Render(m.toolMgr.Render("🦙 Alpaka Tool & MCP Manager"))
		content = lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	case m.mode == chatModeConfirm && m.pendingConf != nil:
		prompt := strings.TrimSpace(formatConfirmationPrompt(m.pendingConf.toolName, m.pendingConf.argsJSON))
		body := prompt + "\n\n" + tmTitleStyle.Render("Allow execution? [y/N]")
		box := chatConfBox.MaxWidth(m.width - 4).Render(body)
		content = lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, box)
	default:
		var status string
		switch {
		case m.reloadingMCP:
			status = m.spinner.View() + " Reloading MCP tools..."
		case m.streaming && m.activeTool != "":
			status = m.spinner.View() + fmt.Sprintf(" Running tool %s... (Esc to cancel)", m.activeTool)
		case m.streaming && m.thinkingNow:
			status = m.spinner.View() + " Thinking... (Esc to cancel)"
		case m.streaming:
			status = m.spinner.View() + " Generating... (Esc to cancel)"
		default:
			parts := []string{
				chatStatusStyle.Render(fmt.Sprintf("Model: %s • Tools: %d", m.modelName, len(m.availTools))),
			}
			if bar := renderContextBar(m.usedTokens, m.ctxSize); bar != "" {
				parts = append(parts, bar)
			}
			if m.lastUsage != "" {
				parts = append(parts, chatStatsStyle.Render(m.lastUsage))
			}
			status = strings.Join(parts, "  ")
		}

		inputBox := chatInputBorder.Width(m.width - 2).Render(m.textarea.View())
		if m.mode == chatModeModel {
			content = fmt.Sprintf("%s\n\n%s\n%s\n%s", m.viewport.View(), status, inputBox, m.renderModelPanel())
		} else {
			content = fmt.Sprintf("%s\n\n%s\n%s", m.viewport.View(), status, inputBox)
		}
	}

	v := tea.NewView(content)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func formatTokenCount(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func renderContextBar(used, limit int) string {
	if limit <= 0 {
		return ""
	}
	if used < 0 {
		used = 0
	}
	ratio := float64(used) / float64(limit)
	pct := int(math.Round(ratio * 100))

	barRatio := ratio
	if barRatio > 1 {
		barRatio = 1
	}
	const barWidth = 10
	filled := int(math.Round(barRatio * barWidth))
	if used > 0 && filled == 0 {
		filled = 1
	}
	bar := strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)

	style := chatCtxOkStyle
	switch {
	case pct >= 90:
		style = chatCtxCritStyle
	case pct >= 70:
		style = chatCtxWarnStyle
	}

	return style.Render(bar) + " " + chatStatusStyle.Render(fmt.Sprintf("%d%% (%s/%s)", pct, formatTokenCount(used), formatTokenCount(limit)))
}

func formatThoughtDuration(d time.Duration) string {
	if d < 100*time.Millisecond {
		return "0.1s"
	}
	if d >= time.Minute {
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm%ds", mins, secs)
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func startChatTUI(ctx context.Context, serverURL, modelName string, ctxSize int, meta GGUFMetadata, initialThink string, mcpClients *map[string]*mcpConnection, sysPrompt string, availableTools []interface{}) error {
	// Detect dark/light theme before Bubbletea takes over stdin/stdout.
	style := "dark"
	if !lipgloss.HasDarkBackground(os.Stdin, os.Stdout) {
		style = "light"
	}

	m := newChatTUIModel(ctx, serverURL, modelName, ctxSize, meta, initialThink, sysPrompt, mcpClients, availableTools, style)
	p := tea.NewProgram(m)
	m.program = p

	_, err := p.Run()
	if m.cancelTurn != nil {
		m.cancelTurn()
	}
	return err
}
