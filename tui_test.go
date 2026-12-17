package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestToolManagerStateToggleAndApply(t *testing.T) {
	cfg := &Config{
		EnabledTools: []string{},
		MCPServers: map[string]MCPServerConfig{
			"remote": {URL: "https://example.com/mcp", Disabled: false},
		},
	}

	s := newToolManagerState(cfg)
	if len(s.items) < 2 {
		t.Fatalf("expected native tools + remote MCP server, got %d items", len(s.items))
	}

	// Find add_numbers, execute_terminal, and remote indices
	idxAdd, idxTerm, idxRemote := -1, -1, -1
	for i, it := range s.items {
		switch {
		case it.kind == toolItemNative && it.name == "add_numbers":
			idxAdd = i
		case it.kind == toolItemNative && it.name == "execute_terminal":
			idxTerm = i
		case it.kind == toolItemMCP && it.name == "remote":
			idxRemote = i
		}
	}
	if idxAdd == -1 || idxTerm == -1 || idxRemote == -1 {
		t.Fatalf("expected add_numbers, execute_terminal, and remote in items: %+v", s.items)
	}

	// Enable add_numbers and require confirmation on it
	s.cursor = idxAdd
	s.ToggleEnabled()
	s.ToggleConfirm()

	// Try toggling confirmation on execute_terminal (built-in) -> should warn and keep built-in
	s.cursor = idxTerm
	s.ToggleConfirm()
	if !strings.Contains(s.statusMsg, "Built-in confirmation") {
		t.Errorf("expected built-in confirmation warning, got %q", s.statusMsg)
	}

	// Disable remote MCP server and require confirmation on remote__*
	s.cursor = idxRemote
	s.ToggleEnabled()
	s.ToggleConfirm()

	s.ApplyToConfig(cfg)

	if !slices.Contains(cfg.EnabledTools, "add_numbers") {
		t.Errorf("expected add_numbers in EnabledTools, got %v", cfg.EnabledTools)
	}
	if !cfg.MCPServers["remote"].Disabled {
		t.Errorf("expected remote MCP server to be disabled")
	}
	if !slices.Contains(cfg.ConfirmTools, "alpaka__add_numbers") {
		t.Errorf("expected alpaka__add_numbers in ConfirmTools, got %v", cfg.ConfirmTools)
	}
	if !slices.Contains(cfg.ConfirmTools, "remote__*") {
		t.Errorf("expected remote__* in ConfirmTools, got %v", cfg.ConfirmTools)
	}

	rendered := s.Render("Test Manager")
	if !strings.Contains(rendered, "Native Tools") || !strings.Contains(rendered, "External MCP Servers") {
		t.Errorf("unexpected rendered tool manager output:\n%s", rendered)
	}
}

func TestChatTUIMarkdownAndFlow(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	if err := initAlpakaDir(); err != nil {
		t.Fatalf("initAlpakaDir: %v", err)
	}

	clients := map[string]*mcpConnection{}
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "test-model", 8192, GGUFMetadata{}, "", "You are helpful.", &clients, nil, "dark")

	// Resize to initialize viewport + glamour renderer
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if !m.ready {
		t.Fatal("expected model to be ready after WindowSizeMsg")
	}

	// Markdown rendering should strip literal ** markers
	md := m.renderMarkdown("Hello **World**")
	if strings.Contains(md, "**World**") || !strings.Contains(md, "World") {
		t.Errorf("expected markdown to be rendered without literal **, got %q", md)
	}

	// Streaming tokens -> turn end -> done
	m.Update(streamTokenMsg{token: "Hello "})
	m.Update(streamTokenMsg{token: "**Alpaka**"})
	m.Update(streamTurnEndMsg{content: "Hello **Alpaka**"})
	m.Update(streamDoneMsg{history: []ChatMessage{
		{Role: "system", Content: "You are helpful."},
		{Role: "assistant", Content: "Hello **Alpaka**"},
	}})
	if m.streaming {
		t.Error("expected streaming to be false after streamDoneMsg")
	}
	if len(m.entries) < 2 {
		t.Fatalf("expected welcome + assistant entry, got %d", len(m.entries))
	}

	// View must declare AltScreen + MouseModeCellMotion
	v := m.View()
	if !v.AltScreen || v.MouseMode != tea.MouseModeCellMotion {
		t.Errorf("expected AltScreen=true and MouseModeCellMotion, got AltScreen=%v MouseMode=%v", v.AltScreen, v.MouseMode)
	}

	// Confirmation flow: allow
	replyAllow := make(chan bool, 1)
	m.Update(confirmRequestMsg{toolName: "alpaka__execute_terminal", argsJSON: `{"command":"ls"}`, reply: replyAllow})
	if m.mode != chatModeConfirm {
		t.Fatalf("expected chatModeConfirm, got %v", m.mode)
	}
	if !strings.Contains(m.View().Content, "Allow execution?") {
		t.Error("expected confirmation view to ask for approval")
	}
	m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	if got := <-replyAllow; !got {
		t.Error("expected 'y' to allow tool execution")
	}
	if m.mode != chatModeNormal {
		t.Fatalf("expected chatModeNormal after confirmation, got %v", m.mode)
	}

	// Confirmation flow: deny on Esc
	replyDeny := make(chan bool, 1)
	m.Update(confirmRequestMsg{toolName: "alpaka__execute_terminal", argsJSON: `{"command":"rm -rf /"}`, reply: replyDeny})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if got := <-replyDeny; got {
		t.Error("expected Esc to deny tool execution")
	}

	// /tools opens overlay, Esc closes it
	m.textarea.SetValue("/tools")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != chatModeTools {
		t.Fatalf("expected chatModeTools after /tools, got %v", m.mode)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.mode != chatModeNormal {
		t.Fatalf("expected chatModeNormal after Esc from tools, got %v", m.mode)
	}

	// /clear resets history while keeping system prompt
	m.textarea.SetValue("/clear")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.history) != 1 || m.history[0].Role != "system" {
		t.Fatalf("expected only system prompt in history after /clear, got %+v", m.history)
	}
}

func TestChatSelectionAndCopy(t *testing.T) {
	content := "\x1b[1mHello World\x1b[0m\nSecond line here\nThird line"

	// Single-line forward selection
	sel := chatSelection{anchorRow: 0, anchorCol: 6, curRow: 0, curCol: 11, hasRange: true}
	if got := extractSelectedText(content, sel); got != "World" {
		t.Errorf("single-line extract = %q, want %q", got, "World")
	}

	// Single-line reverse selection (right to left)
	rev := chatSelection{anchorRow: 0, anchorCol: 11, curRow: 0, curCol: 6, hasRange: true}
	if got := extractSelectedText(content, rev); got != "World" {
		t.Errorf("reverse extract = %q, want %q", got, "World")
	}

	// Multi-line selection
	multi := chatSelection{anchorRow: 0, anchorCol: 6, curRow: 2, curCol: 5, hasRange: true}
	wantMulti := "World\nSecond line here\nThird"
	if got := extractSelectedText(content, multi); got != wantMulti {
		t.Errorf("multi-line extract = %q, want %q", got, wantMulti)
	}

	// Highlight preserves plain text content
	hl := applySelectionHighlight(content, sel)
	if ansi.Strip(hl) != ansi.Strip(content) {
		t.Errorf("highlighted plain text mismatch: got %q, want %q", ansi.Strip(hl), ansi.Strip(content))
	}

	// Double-click word bounds
	l, r, ok := wordBoundsAtCol("echo hello_world!", 8)
	if !ok || l != 5 || r != 16 {
		t.Errorf("wordBoundsAtCol = (%d, %d, %v), want (5, 16, true)", l, r, ok)
	}

	// Interactive lifecycle: drag + release keeps selection, typing clears it, ctrl+c copies without quitting
	clients := map[string]*mcpConnection{}
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "test-model", 8192, GGUFMetadata{}, "", "", &clients, nil, "dark")
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.entries = []chatEntry{{kind: entrySystem, raw: "Alpha Beta Gamma", rendered: "Alpha Beta Gamma"}}
	m.refreshViewport(false)

	m.Update(tea.MouseClickMsg{X: 6, Y: 0, Button: tea.MouseLeft})
	m.Update(tea.MouseMotionMsg{X: 10, Y: 0, Button: tea.MouseLeft})
	m.Update(tea.MouseReleaseMsg{X: 10, Y: 0, Button: tea.MouseLeft})

	if !m.sel.hasRange || m.sel.dragging {
		t.Fatalf("expected selection to stay active after release: %+v", m.sel)
	}
	if got := extractSelectedText(m.plainContent, m.sel); got != "Beta" {
		t.Fatalf("selected text = %q, want %q", got, "Beta")
	}

	// Cmd+C (super+c) even with Text="c" must copy without quitting
	_, cmdSuper := m.Update(tea.KeyPressMsg{Code: 'c', Text: "c", Mod: tea.ModSuper})
	if cmdSuper == nil {
		t.Fatal("expected copy command on Cmd+C (super+c) with active selection")
	}

	// Ctrl+C while selection is active should copy (not quit)
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("expected copy command on Ctrl+C with active selection")
	}
	if _, isQuit := cmd().(tea.QuitMsg); isQuit {
		t.Fatal("Ctrl+C with active selection must not quit")
	}

	// Typing clears the selection
	m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if m.sel.hasRange {
		t.Fatal("expected typing to clear active selection")
	}
}

func TestRenderContextBar(t *testing.T) {
	if got := renderContextBar(100, 0); got != "" {
		t.Errorf("expected empty bar when limit=0, got %q", got)
	}

	empty := ansi.Strip(renderContextBar(0, 8192))
	if empty != "░░░░░░░░░░ 0% (0/8.2k)" {
		t.Errorf("0%% bar = %q, want %q", empty, "░░░░░░░░░░ 0% (0/8.2k)")
	}

	mid := ansi.Strip(renderContextBar(4096, 8192))
	if mid != "█████░░░░░ 50% (4.1k/8.2k)" {
		t.Errorf("50%% bar = %q, want %q", mid, "█████░░░░░ 50% (4.1k/8.2k)")
	}

	over := ansi.Strip(renderContextBar(9000, 8192))
	if !strings.HasPrefix(over, "██████████ 110% (9.0k/8.2k)") {
		t.Errorf("overflow bar = %q", over)
	}

	// Usage updates context bar in TUI and /clear resets it to 0
	clients := map[string]*mcpConnection{}
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "test-model", 8192, GGUFMetadata{}, "", "", &clients, nil, "dark")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m.Update(streamUsageMsg{promptSpeed: 100, genSpeed: 40, usedTokens: 3400})
	if m.usedTokens != 3400 {
		t.Fatalf("usedTokens = %d, want 3400", m.usedTokens)
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "████░░░░░░ 42% (3.4k/8.2k)") {
		t.Errorf("expected context bar in status view, got:\n%s", ansi.Strip(m.View().Content))
	}

	m.textarea.SetValue("/clear")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.usedTokens != 0 {
		t.Fatalf("expected usedTokens=0 after /clear, got %d", m.usedTokens)
	}
}

func TestRegenerateLastTurn(t *testing.T) {
	// 1. No user message -> returns false
	if _, ok := truncateHistoryToLastUser(nil); ok {
		t.Fatal("expected false on empty history")
	}
	if _, ok := truncateHistoryToLastUser([]ChatMessage{{Role: "system", Content: "sys"}}); ok {
		t.Fatal("expected false on system-only history")
	}

	// 2. Drops assistant + tool messages after the last user message
	hist := []ChatMessage{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "answer 1"},
		{Role: "user", Content: "second"},
		{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "1"}}},
		{Role: "tool", ToolCallID: "1", Content: "tool out"},
		{Role: "assistant", Content: "answer 2"},
	}
	trimmed, ok := truncateHistoryToLastUser(hist)
	if !ok || len(trimmed) != 4 || trimmed[3].Role != "user" || trimmed[3].Content != "second" {
		t.Fatalf("unexpected trimmed history: ok=%v %+v", ok, trimmed)
	}

	// 3. TUI /regen with nothing to regenerate prints notice
	clients := map[string]*mcpConnection{}
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "test-model", 8192, GGUFMetadata{}, "", "sys", &clients, nil, "dark")
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.textarea.SetValue("/regen")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.streaming {
		t.Fatal("expected /regen with no user turn not to start streaming")
	}
	if !strings.Contains(ansi.Strip(m.plainContent), "[Nothing to regenerate]") {
		t.Errorf("expected notice in viewport, got:\n%s", ansi.Strip(m.plainContent))
	}

	// 4. prepareRegenerate trims both history and visible entries back to last user entry
	m.history = append(m.history,
		ChatMessage{Role: "user", Content: "hello"},
		ChatMessage{Role: "assistant", Content: "old reply"},
	)
	m.appendEntry(entryUser, "hello")
	m.appendEntry(entryTool, "[Using Tool: web_search...]")
	m.appendEntry(entryAssistant, "old reply")

	if !m.prepareRegenerate() {
		t.Fatal("expected prepareRegenerate to succeed")
	}
	if len(m.history) != 2 || m.history[1].Content != "hello" {
		t.Fatalf("unexpected history after prepareRegenerate: %+v", m.history)
	}
	if last := m.entries[len(m.entries)-1]; last.kind != entryUser || last.raw != "hello" {
		t.Fatalf("expected last visible entry to be user 'hello', got %+v", last)
	}
}

func TestThinkingDisplayAndToggle(t *testing.T) {
	clients := map[string]*mcpConnection{}

	// 1. Non-thinking model must not advertise Ctrl+T thinking in welcome banner
	mPlain := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "llama3", 8192, GGUFMetadata{SupportsThinking: false}, "", "", &clients, nil, "dark")
	if strings.Contains(ansi.Strip(mPlain.entries[0].rendered), "Ctrl+T thinking") {
		t.Errorf("non-thinking model should not advertise Ctrl+T thinking: %s", ansi.Strip(mPlain.entries[0].rendered))
	}

	// 2. Thinking-capable model advertises Ctrl+T thinking and collapses thoughts by default
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "qwen3.5-4b", 8192, GGUFMetadata{SupportsThinking: true}, "", "", &clients, nil, "dark")
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if !strings.Contains(ansi.Strip(m.entries[0].rendered), "Ctrl+T thinking") {
		t.Errorf("thinking model should advertise Ctrl+T thinking: %s", ansi.Strip(m.entries[0].rendered))
	}

	m.streaming = true
	m.Update(streamThinkingMsg{token: "Let me reason carefully."})
	if !m.thinkingNow {
		t.Fatal("expected thinkingNow=true while streaming thinking tokens")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "Thinking...") {
		t.Errorf("expected Thinking... spinner while thinking, got:\n%s", ansi.Strip(m.View().Content))
	}

	// First answer token finalizes thinking as collapsed `> Thought for ...`
	m.Update(streamTokenMsg{token: "The answer is 42."})
	m.Update(streamTurnEndMsg{content: "The answer is 42."})
	m.Update(streamDoneMsg{history: []ChatMessage{{Role: "assistant", Content: "The answer is 42."}}})

	collapsed := ansi.Strip(m.plainContent)
	if !strings.Contains(collapsed, "> Thought for ") {
		t.Errorf("expected collapsed '> Thought for ...', got:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "Let me reason carefully.") {
		t.Errorf("expected thinking body to be hidden while collapsed:\n%s", collapsed)
	}

	// Ctrl+T expands thinking body with `v Thought for ...`
	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	expanded := ansi.Strip(m.plainContent)
	if !strings.Contains(expanded, "v Thought for ") || !strings.Contains(expanded, "Let me reason carefully.") {
		t.Errorf("expected expanded thinking body after Ctrl+T, got:\n%s", expanded)
	}

	// Ctrl+T again collapses it back
	m.Update(tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	if strings.Contains(ansi.Strip(m.plainContent), "Let me reason carefully.") {
		t.Errorf("expected thinking body to collapse again on second Ctrl+T")
	}
}

func TestModelPanelSliderAndControls(t *testing.T) {
	clients := map[string]*mcpConnection{}

	// 1. Toggle model (off / on)
	toggleMeta := GGUFMetadata{
		Name:             "Qwen3.5-4B",
		Architecture:     "qwen3",
		SizeLabel:        "4B",
		ContextLength:    32768,
		ThinkingMode:     ThinkingModeToggle,
		ThinkingOptions:  []string{"off", "on"},
		SupportsThinking: true,
	}
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "qwen3.5-4b", 8192, toggleMeta, "", "", &clients, nil, "dark")
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	m.textarea.SetValue("/model")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != chatModeModel {
		t.Fatalf("expected chatModeModel after /model, got %v", m.mode)
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Qwen3.5-4B") || !strings.Contains(view, "32768 tokens") || !strings.Contains(view, "● on") {
		t.Errorf("unexpected /model panel view:\n%s", view)
	}

	// Left slides to "off", Esc cancels without applying
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	if m.modelPanelIdx != 0 {
		t.Fatalf("expected modelPanelIdx=0 after Left, got %d", m.modelPanelIdx)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.mode != chatModeNormal || m.thinkingSetting.Value != "" {
		t.Fatalf("expected Esc to close panel without applying, mode=%v value=%q", m.mode, m.thinkingSetting.Value)
	}

	// Open again, slide left to "off", press Enter to apply
	m.textarea.SetValue("/model")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.Update(tea.KeyPressMsg{Code: tea.KeyLeft})
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != chatModeNormal || m.thinkingSetting.Value != "off" {
		t.Fatalf("expected Enter to apply 'off', mode=%v value=%q", m.mode, m.thinkingSetting.Value)
	}

	// 2. Levels model (low / medium / high)
	levelsMeta := GGUFMetadata{
		Name:             "gpt-oss-20b",
		ContextLength:    65536,
		ThinkingMode:     ThinkingModeLevels,
		ThinkingOptions:  []string{"low", "medium", "high"},
		SupportsThinking: true,
	}
	mLvl := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "gpt-oss", 8192, levelsMeta, "", "", &clients, nil, "dark")
	mLvl.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	mLvl.textarea.SetValue("/model")
	mLvl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if mLvl.modelPanelIdx != 1 { // default "medium"
		t.Fatalf("expected default levels index 1 (medium), got %d", mLvl.modelPanelIdx)
	}
	mLvl.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	mLvl.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if mLvl.thinkingSetting.Value != "high" {
		t.Fatalf("expected 'high' after Right+Enter, got %q", mLvl.thinkingSetting.Value)
	}

	// 3. Non-thinking model reports unsupported
	mNone := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "llama3", 8192, GGUFMetadata{Name: "Llama-3", ThinkingMode: ThinkingModeNone}, "", "", &clients, nil, "dark")
	mNone.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	mNone.textarea.SetValue("/model")
	mNone.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !strings.Contains(ansi.Strip(mNone.View().Content), "not supported by this model") {
		t.Errorf("expected unsupported message in /model panel, got:\n%s", ansi.Strip(mNone.View().Content))
	}
}
