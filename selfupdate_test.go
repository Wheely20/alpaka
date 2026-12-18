package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestParseLlamaVersionOutput(t *testing.T) {
	cases := map[string]string{
		"version: 4712 (a1b2c3d4)\nbuilt with Apple clang 16.0.0": "b4712",
		"ggml_metal_init: loading\nversion: b5200 (deadbeef)":    "b5200",
		"Version: 999":                                            "b999",
		"no version info here":                                    "",
	}
	for in, want := range cases {
		if got := parseLlamaVersionOutput(in); got != want {
			t.Errorf("parseLlamaVersionOutput(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUpdateLlamaCppManagedAndExternal(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("LLAMA_CLI_PATH", "")
	t.Setenv("PATH", "") // prevent exec.LookPath from picking up a system llama-cli

	if err := initAlpakaDir(); err != nil {
		t.Fatalf("initAlpakaDir: %v", err)
	}

	origFetchTag := fetchLatestLlamaTag
	origInstall := installLlamaRelease
	t.Cleanup(func() {
		fetchLatestLlamaTag = origFetchTag
		installLlamaRelease = origInstall
	})

	var installedTags []string
	fetchLatestLlamaTag = func() (string, error) { return "b5000", nil }
	installLlamaRelease = func(tag string) error {
		installedTags = append(installedTags, tag)
		cfg, _ := loadConfig()
		if cfg == nil {
			cfg = &Config{}
		}
		cfg.LlamaVersion = tag
		return saveConfig(cfg)
	}

	// 1. Not installed yet -> skip cleanly
	if err := updateLlamaCpp(); err != nil {
		t.Fatalf("updateLlamaCpp (not installed): %v", err)
	}
	if len(installedTags) != 0 {
		t.Fatalf("expected no install when llama.cpp is absent, got %v", installedTags)
	}

	// 2. Managed binary exists with older version -> must update
	managedCli := filepath.Join(tmpHome, ".alpaka", "bin", llamaBinaryName("llama-cli"))
	if err := os.WriteFile(managedCli, []byte("fake"), 0755); err != nil {
		t.Fatalf("write fake llama-cli: %v", err)
	}
	if err := saveConfig(&Config{LlamaVersion: "b4000"}); err != nil {
		t.Fatalf("saveConfig: %v", err)
	}

	if err := updateLlamaCpp(); err != nil {
		t.Fatalf("updateLlamaCpp (outdated): %v", err)
	}
	if len(installedTags) != 1 || installedTags[0] != "b5000" {
		t.Fatalf("expected update to b5000, got %v", installedTags)
	}

	// 3. Managed binary already up to date -> no second install
	if err := updateLlamaCpp(); err != nil {
		t.Fatalf("updateLlamaCpp (up to date): %v", err)
	}
	if len(installedTags) != 1 {
		t.Fatalf("expected no reinstall when already up to date, got %v", installedTags)
	}

	// 4. External binary outside ~/.alpaka/bin -> must NOT overwrite
	extCli := filepath.Join(t.TempDir(), llamaBinaryName("llama-cli"))
	if err := os.WriteFile(extCli, []byte("external"), 0755); err != nil {
		t.Fatalf("write external llama-cli: %v", err)
	}
	t.Setenv("LLAMA_CLI_PATH", extCli)
	if err := updateLlamaCpp(); err != nil {
		t.Fatalf("updateLlamaCpp (external): %v", err)
	}
	if len(installedTags) != 1 {
		t.Fatalf("expected external binary not to be overwritten, got %v", installedTags)
	}
}

func TestPerformUpdateRunsLlamaIndependently(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("LLAMA_CLI_PATH", "")
	t.Setenv("PATH", "")

	if err := initAlpakaDir(); err != nil {
		t.Fatalf("initAlpakaDir: %v", err)
	}
	managedCli := filepath.Join(tmpHome, ".alpaka", "bin", llamaBinaryName("llama-cli"))
	if err := os.WriteFile(managedCli, []byte("fake"), 0755); err != nil {
		t.Fatalf("write fake llama-cli: %v", err)
	}
	if err := saveConfig(&Config{LlamaVersion: "b4100"}); err != nil {
		t.Fatalf("saveConfig: %v", err)
	}

	origAlpakaUpdater := alpakaSelfUpdater
	origFetchTag := fetchLatestLlamaTag
	origInstall := installLlamaRelease
	t.Cleanup(func() {
		alpakaSelfUpdater = origAlpakaUpdater
		fetchLatestLlamaTag = origFetchTag
		installLlamaRelease = origInstall
	})

	llamaUpdated := ""
	alpakaSelfUpdater = func() error { return errors.New("simulated alpaka update failure") }
	fetchLatestLlamaTag = func() (string, error) { return "b5123", nil }
	installLlamaRelease = func(tag string) error {
		llamaUpdated = tag
		return nil
	}

	err := performUpdate()
	if err == nil {
		t.Fatal("expected error from simulated alpaka update failure")
	}
	if llamaUpdated != "b5123" {
		t.Fatalf("expected llama.cpp to still update independently to b5123, got %q", llamaUpdated)
	}
}

func TestExtractTarGzSymlinkValidation(t *testing.T) {
	// 1. Valid relative symlink inside archive
	tmpDir := t.TempDir()
	goodArchive := filepath.Join(tmpDir, "good.tar.gz")
	destDir := filepath.Join(tmpDir, "out")

	f, err := os.Create(goodArchive)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)

	body := []byte("libcontent")
	_ = tw.WriteHeader(&tar.Header{Name: "libllama.0.dylib", Mode: 0644, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.WriteHeader(&tar.Header{Name: "libllama.dylib", Typeflag: tar.TypeSymlink, Linkname: "libllama.0.dylib"})
	tw.Close()
	gw.Close()
	f.Close()

	if err := extractTarGz(goodArchive, destDir); err != nil {
		t.Fatalf("extractTarGz valid symlink: %v", err)
	}
	target, err := os.Readlink(filepath.Join(destDir, "libllama.dylib"))
	if err != nil || target != "libllama.0.dylib" {
		t.Fatalf("symlink target = %q (err=%v), want libllama.0.dylib", target, err)
	}

	// 2. Escaping relative symlink must be rejected
	badArchive := filepath.Join(tmpDir, "bad.tar.gz")
	f2, err := os.Create(badArchive)
	if err != nil {
		t.Fatal(err)
	}
	gw2 := gzip.NewWriter(f2)
	tw2 := tar.NewWriter(gw2)
	_ = tw2.WriteHeader(&tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"})
	tw2.Close()
	gw2.Close()
	f2.Close()

	if err := extractTarGz(badArchive, filepath.Join(tmpDir, "badout")); err == nil {
		t.Fatal("expected escaping symlink to be rejected")
	}
}
