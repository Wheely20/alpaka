package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSendToModelContextExceededHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":{"code":400,"message":"request (9500 tokens) exceeds the available context size (8192 tokens), try increasing it","type":"exceed_context_size_error"}}`)
	}))
	defer srv.Close()

	_, err := sendToModelWithCallbacks(context.Background(), srv.URL, nil, []ChatMessage{{Role: "user", Content: "hi"}}, nil, streamCallbacks{})
	if err == nil {
		t.Fatal("expected error on HTTP 400 exceed_context_size_error, got nil")
	}
	if !strings.Contains(err.Error(), "context limit exceeded") || !strings.Contains(err.Error(), "--ctx") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestSendToModelLengthTruncationWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Partial answer\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var warnings []string
	var tokens string
	_, err := sendToModelWithCallbacks(context.Background(), srv.URL, nil, []ChatMessage{{Role: "user", Content: "hi"}}, nil, streamCallbacks{
		onToken: func(tok string) { tokens += tok },
		onWarning: func(msg string) {
			warnings = append(warnings, msg)
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tokens != "Partial answer" {
		t.Errorf("tokens = %q, want %q", tokens, "Partial answer")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "context limit reached") {
		t.Errorf("expected truncation warning, got %v", warnings)
	}
}

func TestSendToModelReasoningContentSeparatedFromHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Step 1. \"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Step 2.\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Final answer.\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var thoughts, tokens string
	hist, err := sendToModelWithCallbacks(context.Background(), srv.URL, nil, []ChatMessage{{Role: "user", Content: "hi"}}, nil, streamCallbacks{
		onThinking: func(tok string) { thoughts += tok },
		onToken:    func(tok string) { tokens += tok },
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if thoughts != "Step 1. Step 2." {
		t.Errorf("thoughts = %q, want %q", thoughts, "Step 1. Step 2.")
	}
	if tokens != "Final answer." {
		t.Errorf("tokens = %q, want %q", tokens, "Final answer.")
	}
	if len(hist) != 2 || hist[1].Content != "Final answer." {
		t.Errorf("assistant history must exclude reasoning_content, got %+v", hist)
	}
}

func TestSendToModelInlineThinkTagsSplitAcrossChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"<th\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ink>deep thought</thi\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"nk>\\n\\nVisible reply\"},\"finish_reason\":\"\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var thoughts, tokens string
	hist, err := sendToModelWithCallbacks(context.Background(), srv.URL, nil, []ChatMessage{{Role: "user", Content: "hi"}}, nil, streamCallbacks{
		onThinking: func(tok string) { thoughts += tok },
		onToken:    func(tok string) { tokens += tok },
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if thoughts != "deep thought" {
		t.Errorf("thoughts = %q, want %q", thoughts, "deep thought")
	}
	if tokens != "Visible reply" {
		t.Errorf("tokens = %q, want %q", tokens, "Visible reply")
	}
	if len(hist) != 2 || hist[1].Content != "Visible reply" {
		t.Errorf("assistant history must exclude inline <think> tags, got %+v", hist)
	}
}

func TestApplyThinkingSetting(t *testing.T) {
	// Toggle off
	req := map[string]interface{}{}
	applyThinkingSetting(req, ThinkingSetting{Mode: ThinkingModeToggle, Value: "off"})
	kwargs, ok := req["chat_template_kwargs"].(map[string]interface{})
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("expected enable_thinking=false, got %+v", req)
	}

	// Levels high
	req2 := map[string]interface{}{}
	applyThinkingSetting(req2, ThinkingSetting{Mode: ThinkingModeLevels, Value: "high"})
	if req2["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high, got %+v", req2)
	}
	kwargs2, ok := req2["chat_template_kwargs"].(map[string]interface{})
	if !ok || kwargs2["reasoning_effort"] != "high" {
		t.Fatalf("expected chat_template_kwargs.reasoning_effort=high, got %+v", req2)
	}

	// Empty / auto -> nothing added
	req3 := map[string]interface{}{}
	applyThinkingSetting(req3, ThinkingSetting{Mode: ThinkingModeToggle, Value: ""})
	if len(req3) != 0 {
		t.Fatalf("expected empty req for default thinking, got %+v", req3)
	}
}
