package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func writeGGUFString(buf *bytes.Buffer, s string) {
	_ = binary.Write(buf, binary.LittleEndian, uint64(len(s)))
	buf.WriteString(s)
}

func buildTestGGUF(t *testing.T, kvs []struct {
	key     string
	valType uint32
	write   func(*bytes.Buffer)
}) string {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("GGUF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(3))         // version 3
	_ = binary.Write(&buf, binary.LittleEndian, uint64(0))         // tensor count
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(kvs)))  // kv count
	for _, kv := range kvs {
		writeGGUFString(&buf, kv.key)
		_ = binary.Write(&buf, binary.LittleEndian, kv.valType)
		kv.write(&buf)
	}
	p := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(p, buf.Bytes(), 0644); err != nil {
		t.Fatalf("write test gguf: %v", err)
	}
	return p
}

func TestReadGGUFMetadataThinkingModel(t *testing.T) {
	path := buildTestGGUF(t, []struct {
		key     string
		valType uint32
		write   func(*bytes.Buffer)
	}{
		{"general.architecture", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "qwen3") }},
		{"general.name", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "Qwen3.5-4B") }},
		{"general.size_label", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "4B") }},
		{"qwen3.context_length", ggufTypeUint32, func(b *bytes.Buffer) { _ = binary.Write(b, binary.LittleEndian, uint32(32768)) }},
		// Include an array to verify skipGGUFValue handles arrays cleanly
		{"tokenizer.ggml.scores", ggufTypeArray, func(b *bytes.Buffer) {
			_ = binary.Write(b, binary.LittleEndian, ggufTypeFloat32)
			_ = binary.Write(b, binary.LittleEndian, uint64(3))
			_ = binary.Write(b, binary.LittleEndian, float32(1.0))
			_ = binary.Write(b, binary.LittleEndian, float32(2.0))
			_ = binary.Write(b, binary.LittleEndian, float32(3.0))
		}},
		{"tokenizer.chat_template", ggufTypeString, func(b *bytes.Buffer) {
			writeGGUFString(b, `{% if enable_thinking %}<think>{% endif %}`)
		}},
	})

	meta, err := readGGUFMetadata(path)
	if err != nil {
		t.Fatalf("readGGUFMetadata: %v", err)
	}
	if meta.Name != "Qwen3.5-4B" || meta.Architecture != "qwen3" || meta.SizeLabel != "4B" || meta.ContextLength != 32768 {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if !meta.SupportsThinking || meta.ThinkingMode != ThinkingModeToggle {
		t.Fatalf("expected ThinkingModeToggle, got SupportsThinking=%v Mode=%q Options=%v", meta.SupportsThinking, meta.ThinkingMode, meta.ThinkingOptions)
	}
	if len(meta.ThinkingOptions) != 2 || meta.ThinkingOptions[0] != "off" || meta.ThinkingOptions[1] != "on" {
		t.Fatalf("unexpected toggle options: %v", meta.ThinkingOptions)
	}
}

func TestReadGGUFMetadataLevelsAndAlwaysModels(t *testing.T) {
	// Levels model (reasoning_effort)
	levelsPath := buildTestGGUF(t, []struct {
		key     string
		valType uint32
		write   func(*bytes.Buffer)
	}{
		{"general.architecture", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "gpt-oss") }},
		{"general.name", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "gpt-oss-20b") }},
		{"tokenizer.chat_template", ggufTypeString, func(b *bytes.Buffer) {
			writeGGUFString(b, `Reasoning: {{ reasoning_effort }}`)
		}},
	})
	metaLevels, err := readGGUFMetadata(levelsPath)
	if err != nil {
		t.Fatalf("readGGUFMetadata levels: %v", err)
	}
	if metaLevels.ThinkingMode != ThinkingModeLevels || len(metaLevels.ThinkingOptions) != 3 {
		t.Fatalf("expected ThinkingModeLevels with 3 options, got %+v", metaLevels)
	}

	// Fixed/always model (<think> without enable_thinking/reasoning_effort)
	alwaysPath := buildTestGGUF(t, []struct {
		key     string
		valType uint32
		write   func(*bytes.Buffer)
	}{
		{"general.name", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "DeepSeek-R1") }},
		{"tokenizer.chat_template", ggufTypeString, func(b *bytes.Buffer) {
			writeGGUFString(b, `<think>{{ content }}</think>`)
		}},
	})
	metaAlways, err := readGGUFMetadata(alwaysPath)
	if err != nil {
		t.Fatalf("readGGUFMetadata always: %v", err)
	}
	if metaAlways.ThinkingMode != ThinkingModeAlways || !metaAlways.SupportsThinking {
		t.Fatalf("expected ThinkingModeAlways, got %+v", metaAlways)
	}

	// validateThinkingFlag checks
	if got, err := validateThinkingFlag(metaLevels, "HIGH"); err != nil || got != "high" {
		t.Errorf("validateThinkingFlag(levels, HIGH) = (%q, %v)", got, err)
	}
	if _, err := validateThinkingFlag(metaLevels, "off"); err == nil {
		t.Error("expected 'off' to be rejected for levels-only model")
	}
	if _, err := validateThinkingFlag(GGUFMetadata{ThinkingMode: ThinkingModeNone}, "on"); err == nil {
		t.Error("expected 'on' to be rejected for non-thinking model")
	}
}

func TestReadGGUFMetadataNonThinkingModel(t *testing.T) {
	path := buildTestGGUF(t, []struct {
		key     string
		valType uint32
		write   func(*bytes.Buffer)
	}{
		{"general.architecture", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "llama") }},
		{"general.name", ggufTypeString, func(b *bytes.Buffer) { writeGGUFString(b, "Llama-3.2-3B-Instruct") }},
		{"llama.context_length", ggufTypeUint32, func(b *bytes.Buffer) { _ = binary.Write(b, binary.LittleEndian, uint32(131072)) }},
		{"tokenizer.chat_template", ggufTypeString, func(b *bytes.Buffer) {
			writeGGUFString(b, `{% for message in messages %}{{ message.content }}{% endfor %}`)
		}},
	})

	meta, err := readGGUFMetadata(path)
	if err != nil {
		t.Fatalf("readGGUFMetadata: %v", err)
	}
	if meta.SupportsThinking {
		t.Fatal("expected SupportsThinking=false for plain Llama instruct template")
	}
	if meta.ContextLength != 131072 {
		t.Errorf("ContextLength = %d, want 131072", meta.ContextLength)
	}
}
