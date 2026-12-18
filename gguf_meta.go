package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strings"
)

// ThinkingMode describes how a model supports thinking / reasoning control.
type ThinkingMode string

const (
	ThinkingModeNone   ThinkingMode = "none"
	ThinkingModeToggle ThinkingMode = "toggle" // off / on (enable_thinking)
	ThinkingModeLevels ThinkingMode = "levels" // low / medium / high (reasoning_effort)
	ThinkingModeAlways ThinkingMode = "always" // fixed thinking (cannot be toggled via template)
)

// GGUFMetadata holds selected header fields read directly from a .gguf file
// without loading model weights.
type GGUFMetadata struct {
	Name             string
	Architecture     string
	SizeLabel        string
	ContextLength    int
	ChatTemplate     string
	ThinkingMode     ThinkingMode
	ThinkingOptions  []string
	SupportsThinking bool
}

const (
	ggufMagic = "GGUF"

	// GGUF metadata value types (per GGUF v2/v3 specification)
	ggufTypeUint8   uint32 = 0
	ggufTypeInt8    uint32 = 1
	ggufTypeUint16  uint32 = 2
	ggufTypeInt16   uint32 = 3
	ggufTypeUint32  uint32 = 4
	ggufTypeInt32   uint32 = 5
	ggufTypeFloat32 uint32 = 6
	ggufTypeBool    uint32 = 7
	ggufTypeString  uint32 = 8
	ggufTypeArray   uint32 = 9
	ggufTypeUint64  uint32 = 10
	ggufTypeInt64   uint32 = 11
	ggufTypeFloat64 uint32 = 12

	maxGGUFKVCount   = 100000
	maxGGUFStringLen = 2 * 1024 * 1024 // 2 MiB guard against malformed files
)

// readGGUFMetadata parses key-value metadata from the header of a GGUF file.
func readGGUFMetadata(path string) (GGUFMetadata, error) {
	f, err := os.Open(path)
	if err != nil {
		return GGUFMetadata{}, err
	}
	defer f.Close()

	return parseGGUFMetadata(bufio.NewReaderSize(f, 64*1024))
}

func parseGGUFMetadata(r io.Reader) (GGUFMetadata, error) {
	var magic [4]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return GGUFMetadata{}, fmt.Errorf("read GGUF magic: %w", err)
	}
	if string(magic[:]) != ggufMagic {
		return GGUFMetadata{}, fmt.Errorf("not a GGUF file (magic %q)", string(magic[:]))
	}

	var version uint32
	if err := binary.Read(r, binary.LittleEndian, &version); err != nil {
		return GGUFMetadata{}, fmt.Errorf("read GGUF version: %w", err)
	}
	if version < 2 || version > 3 {
		return GGUFMetadata{}, fmt.Errorf("unsupported GGUF version %d", version)
	}

	var tensorCount uint64
	if err := binary.Read(r, binary.LittleEndian, &tensorCount); err != nil {
		return GGUFMetadata{}, fmt.Errorf("read tensor count: %w", err)
	}
	var kvCount uint64
	if err := binary.Read(r, binary.LittleEndian, &kvCount); err != nil {
		return GGUFMetadata{}, fmt.Errorf("read metadata kv count: %w", err)
	}
	if kvCount > maxGGUFKVCount {
		return GGUFMetadata{}, fmt.Errorf("excessive GGUF metadata entries: %d", kvCount)
	}

	var meta GGUFMetadata
	ctxByArch := make(map[string]int)

	for i := uint64(0); i < kvCount; i++ {
		key, err := readGGUFString(r)
		if err != nil {
			return meta, fmt.Errorf("read kv[%d] key: %w", i, err)
		}
		var valType uint32
		if err := binary.Read(r, binary.LittleEndian, &valType); err != nil {
			return meta, fmt.Errorf("read kv[%d] (%s) type: %w", i, key, err)
		}

		switch {
		case key == "general.name" && valType == ggufTypeString:
			v, err := readGGUFString(r)
			if err != nil {
				return meta, err
			}
			meta.Name = v
		case key == "general.architecture" && valType == ggufTypeString:
			v, err := readGGUFString(r)
			if err != nil {
				return meta, err
			}
			meta.Architecture = v
		case key == "general.size_label" && valType == ggufTypeString:
			v, err := readGGUFString(r)
			if err != nil {
				return meta, err
			}
			meta.SizeLabel = v
		case key == "tokenizer.chat_template" && valType == ggufTypeString:
			v, err := readGGUFString(r)
			if err != nil {
				return meta, err
			}
			meta.ChatTemplate = v
		case strings.HasSuffix(key, ".context_length") && isGGUFIntType(valType):
			n, err := readGGUFInt(r, valType)
			if err != nil {
				return meta, err
			}
			arch := strings.TrimSuffix(key, ".context_length")
			ctxByArch[arch] = n
		default:
			if err := skipGGUFValue(r, valType); err != nil {
				return meta, fmt.Errorf("skip kv[%d] (%s): %w", i, key, err)
			}
		}
	}

	if meta.Architecture != "" {
		if n, ok := ctxByArch[meta.Architecture]; ok {
			meta.ContextLength = n
		}
	}
	if meta.ContextLength == 0 {
		for _, n := range ctxByArch {
			meta.ContextLength = n
			break
		}
	}

	meta.ThinkingMode, meta.ThinkingOptions = detectThinkingCapability(meta)
	meta.SupportsThinking = meta.ThinkingMode != ThinkingModeNone
	return meta, nil
}

// detectThinkingCapability inspects the embedded Jinja chat template (and known
// reasoning model names as fallback when no template is present) to determine
// which thinking control mode the model supports.
func detectThinkingCapability(meta GGUFMetadata) (ThinkingMode, []string) {
	if meta.ChatTemplate != "" {
		tpl := strings.ToLower(meta.ChatTemplate)
		if strings.Contains(tpl, "reasoning_effort") {
			return ThinkingModeLevels, []string{"low", "medium", "high"}
		}
		if strings.Contains(tpl, "enable_thinking") {
			return ThinkingModeToggle, []string{"off", "on"}
		}
		fixedMarkers := []string{
			"<think>",
			"</think>",
			"<|thought|>",
			"<thought>",
			"reasoning_content",
			"<|channel|>analysis",
		}
		for _, marker := range fixedMarkers {
			if strings.Contains(tpl, marker) {
				return ThinkingModeAlways, nil
			}
		}
		return ThinkingModeNone, nil
	}

	// Fallback if the GGUF has no embedded chat_template at all: check model name hints.
	name := strings.ToLower(meta.Name)
	if strings.Contains(name, "gpt-oss") {
		return ThinkingModeLevels, []string{"low", "medium", "high"}
	}
	for _, hint := range []string{"deepseek-r1", "qwq", "-thinking", "r1-distill"} {
		if strings.Contains(name, hint) {
			return ThinkingModeAlways, nil
		}
	}
	return ThinkingModeNone, nil
}

func defaultThinkingValue(mode ThinkingMode) string {
	switch mode {
	case ThinkingModeToggle:
		return "on"
	case ThinkingModeLevels:
		return "medium"
	case ThinkingModeAlways:
		return "on"
	default:
		return ""
	}
}

func readGGUFString(r io.Reader) (string, error) {
	var length uint64
	if err := binary.Read(r, binary.LittleEndian, &length); err != nil {
		return "", err
	}
	if length > maxGGUFStringLen {
		return "", fmt.Errorf("GGUF string length %d exceeds limit", length)
	}
	if length == 0 {
		return "", nil
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func isGGUFIntType(valType uint32) bool {
	switch valType {
	case ggufTypeUint8, ggufTypeInt8, ggufTypeUint16, ggufTypeInt16,
		ggufTypeUint32, ggufTypeInt32, ggufTypeUint64, ggufTypeInt64:
		return true
	default:
		return false
	}
}

func readGGUFInt(r io.Reader, valType uint32) (int, error) {
	switch valType {
	case ggufTypeUint8:
		var v uint8
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeInt8:
		var v int8
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeUint16:
		var v uint16
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeInt16:
		var v int16
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeUint32:
		var v uint32
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeInt32:
		var v int32
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeUint64:
		var v uint64
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	case ggufTypeInt64:
		var v int64
		err := binary.Read(r, binary.LittleEndian, &v)
		return int(v), err
	default:
		return 0, fmt.Errorf("not an integer GGUF type: %d", valType)
	}
}

func skipBytes(r io.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	_, err := io.CopyN(io.Discard, r, n)
	return err
}

func skipGGUFValue(r io.Reader, valType uint32) error {
	switch valType {
	case ggufTypeUint8, ggufTypeInt8, ggufTypeBool:
		return skipBytes(r, 1)
	case ggufTypeUint16, ggufTypeInt16:
		return skipBytes(r, 2)
	case ggufTypeUint32, ggufTypeInt32, ggufTypeFloat32:
		return skipBytes(r, 4)
	case ggufTypeUint64, ggufTypeInt64, ggufTypeFloat64:
		return skipBytes(r, 8)
	case ggufTypeString:
		var length uint64
		if err := binary.Read(r, binary.LittleEndian, &length); err != nil {
			return err
		}
		if length > 64*1024*1024 {
			return fmt.Errorf("GGUF string too large to skip: %d", length)
		}
		return skipBytes(r, int64(length))
	case ggufTypeArray:
		var elemType uint32
		if err := binary.Read(r, binary.LittleEndian, &elemType); err != nil {
			return err
		}
		var count uint64
		if err := binary.Read(r, binary.LittleEndian, &count); err != nil {
			return err
		}
		// Fast-path fixed-size element arrays (e.g. tokenizer token scores/types)
		if elemSize := fixedGGUFTypeSize(elemType); elemSize > 0 {
			return skipBytes(r, int64(count)*int64(elemSize))
		}
		for i := uint64(0); i < count; i++ {
			if err := skipGGUFValue(r, elemType); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown GGUF value type %d", valType)
	}
}

func fixedGGUFTypeSize(valType uint32) int {
	switch valType {
	case ggufTypeUint8, ggufTypeInt8, ggufTypeBool:
		return 1
	case ggufTypeUint16, ggufTypeInt16:
		return 2
	case ggufTypeUint32, ggufTypeInt32, ggufTypeFloat32:
		return 4
	case ggufTypeUint64, ggufTypeInt64, ggufTypeFloat64:
		return 8
	default:
		return 0
	}
}
