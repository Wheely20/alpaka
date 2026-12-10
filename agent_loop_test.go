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
