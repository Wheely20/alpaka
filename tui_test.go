package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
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
	m := newChatTUIModel(context.Background(), "http://127.0.0.1:8081", "test-model", "You are helpful.", &clients, nil, "dark")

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

	// Confirmation flow: allow
	replyAllow := make(chan bool, 1)
	m.Update(confirmRequestMsg{toolName: "alpaka__execute_terminal", argsJSON: `{"command":"ls"}`, reply: replyAllow})
	if m.mode != chatModeConfirm {
		t.Fatalf("expected chatModeConfirm, got %v", m.mode)
	}
	if !strings.Contains(m.View(), "Allow execution?") {
		t.Error("expected confirmation view to ask for approval")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if got := <-replyAllow; !got {
		t.Error("expected 'y' to allow tool execution")
	}
	if m.mode != chatModeNormal {
		t.Fatalf("expected chatModeNormal after confirmation, got %v", m.mode)
	}

	// Confirmation flow: deny on Esc
	replyDeny := make(chan bool, 1)
	m.Update(confirmRequestMsg{toolName: "alpaka__execute_terminal", argsJSON: `{"command":"rm -rf /"}`, reply: replyDeny})
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if got := <-replyDeny; got {
		t.Error("expected Esc to deny tool execution")
	}

	// /tools opens overlay, Esc closes it
	m.textarea.SetValue("/tools")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != chatModeTools {
		t.Fatalf("expected chatModeTools after /tools, got %v", m.mode)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.mode != chatModeNormal {
		t.Fatalf("expected chatModeNormal after Esc from tools, got %v", m.mode)
	}

	// /clear resets history while keeping system prompt
	m.textarea.SetValue("/clear")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(m.history) != 1 || m.history[0].Role != "system" {
		t.Fatalf("expected only system prompt in history after /clear, got %+v", m.history)
	}
}
