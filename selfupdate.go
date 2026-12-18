package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/schollz/progressbar/v3"
)

var (
	llamaVersionRegex = regexp.MustCompile(`(?i)\bversion:\s*b?(\d+)\b`)

	// Package-level hooks for unit testing
	fetchLatestAlpakaVersion = getLatestAlpakaVersion
	fetchLatestLlamaTag      = getLatestLlamaTag
	installLlamaRelease      = installLlamaCpp
	alpakaSelfUpdater        = updateAlpakaBinary
)

func llamaBinaryName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func getLatestAlpakaVersion() (string, error) {
	url := "https://api.github.com/repos/Wheely20/alpaka/releases/latest"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Alpaka-CLI")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub API Error: %s", resp.Status)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return "", err
	}
	return release.TagName, nil
}

// performUpdate checks and updates both Alpaka and llama.cpp independently.
func performUpdate() error {
	alpakaErr := alpakaSelfUpdater()
	if alpakaErr != nil {
		fmt.Printf("⚠️  Alpaka update: %v\n", alpakaErr)
	}

	fmt.Println()
	llamaErr := updateLlamaCpp()
	if llamaErr != nil {
		fmt.Printf("⚠️  llama.cpp update: %v\n", llamaErr)
	}

	return errors.Join(alpakaErr, llamaErr)
}

func updateAlpakaBinary() error {
	// 1. OS & Architektur ermitteln
	osName := runtime.GOOS
	arch := runtime.GOARCH

	filename := fmt.Sprintf("alpaka-%s-%s", osName, arch)
	if osName == "windows" {
		filename += ".exe"
	}

	// 2. Herausfinden, wo die ausführbare Alpaka-Datei aktuell liegt
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("Couldn't find path to executable: %w", err)
	}

	// Symlinks auflösen
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("Couldn't resolve symlinks: %w", err)
	}

	// Package-Manager Exceptions:
	// MacPorts installiert nach /opt/local/bin
	if strings.HasPrefix(exePath, "/opt/local/bin") {
		fmt.Println("Alpaka was installed via MacPorts. Use 'sudo port upgrade alpaka' to update Alpaka.")
		return nil
	}

	// System-Paketmanager (APT, DNF, Pacman) installieren meistens nach /usr/bin
	if strings.HasPrefix(exePath, "/usr/bin") {
		fmt.Println("Alpaka was installed via a system package manager. Please use that to update Alpaka.")
		return nil
	}

	fmt.Println("Checking for Alpaka updates...")

	// Version-Check
	latestVersion, err := fetchLatestAlpakaVersion()
	if err != nil {
		return fmt.Errorf("Couldn't query latest version: %w", err)
	}

	if latestVersion == "v"+version {
		fmt.Printf("Alpaka is already up to date (%s).\n", version)
		return nil
	}

	fmt.Printf("🔄 New Alpaka update found! Updating from %s to %s...\n", version, latestVersion)

	// 3. Temporäre Datei für den Download neben der echten Datei erstellen
	tempPath := exePath + ".new"
	out, err := os.Create(tempPath)
	if err != nil {
		return fmt.Errorf("Couldn't create temporary file (missing admin/sudo privileges?): %w", err)
	}

	// URL zum neuesten GitHub-Release
	url := fmt.Sprintf("https://github.com/Wheely20/alpaka/releases/latest/download/%s", filename)

	client := &http.Client{}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "Alpaka-CLI")

	// 4. Herunterladen
	resp, err := client.Do(req)
	if err != nil {
		out.Close()
		os.Remove(tempPath)
		return fmt.Errorf("Download failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		out.Close()
		os.Remove(tempPath)
		return fmt.Errorf("No update found. Status: %s", resp.Status)
	}

	// Ladebalken
	bar := progressbar.DefaultBytes(
		resp.ContentLength,
		"⬇️ Downloading Update",
	)

	_, err = io.Copy(io.MultiWriter(out, bar), resp.Body)
	if err != nil {
		out.Close()
		os.Remove(tempPath)
		return fmt.Errorf("Error saving file: %w", err)
	}

	// Datei schließen
	out.Close()

	// 5. Rechte setzen
	if osName != "windows" {
		if err := os.Chmod(tempPath, 0755); err != nil {
			return fmt.Errorf("Couldn't set file permissions: %w", err)
		}
	}

	// 6. Austausch der alten Datei gegen die neue
	oldPath := exePath + ".old"

	// Alte .old-Datei von vorherigen Updates löschen
	os.Remove(oldPath)

	// Laufende Datei in .old umbenennen
	if err := os.Rename(exePath, oldPath); err != nil {
		os.Remove(tempPath)
		return fmt.Errorf("Error renaming current file: %w", err)
	}

	// Neue Datei an die Stelle der alten setzen
	if err := os.Rename(tempPath, exePath); err != nil {
		// Rollback: Alte Datei wiederherstellen
		os.Rename(oldPath, exePath)
		return fmt.Errorf("Error replacing file: %w", err)
	}

	fmt.Println("✅ Alpaka was successfully updated to the latest version!")
	return nil
}

// isManagedLlamaPath reports whether llamaPath resides inside ~/.alpaka/bin.
func isManagedLlamaPath(llamaPath string) bool {
	alpakaDir, err := getAlpakaDir()
	if err != nil {
		return false
	}
	managedBin := filepath.Clean(filepath.Join(alpakaDir, "bin"))
	cleanPath := filepath.Clean(llamaPath)
	return strings.HasPrefix(cleanPath, managedBin+string(os.PathSeparator))
}

// parseLlamaVersionOutput extracts the llama.cpp release tag (e.g. "b5123")
// from `llama-cli --version` or `llama-server --version` output.
func parseLlamaVersionOutput(output string) string {
	matches := llamaVersionRegex.FindStringSubmatch(output)
	if len(matches) == 2 {
		return "b" + matches[1]
	}
	return ""
}

func probeLlamaBinaryVersion(llamaPath string) string {
	candidates := []string{
		llamaPath,
		filepath.Join(filepath.Dir(llamaPath), llamaBinaryName("llama-server")),
	}
	for _, bin := range candidates {
		if _, err := os.Stat(bin); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
		cancel()
		if v := parseLlamaVersionOutput(string(out)); v != "" {
			return v
		}
		if err != nil {
			continue
		}
	}
	return ""
}

func detectInstalledLlamaVersion(llamaPath string, cfg *Config) string {
	if isManagedLlamaPath(llamaPath) && cfg != nil && strings.TrimSpace(cfg.LlamaVersion) != "" {
		return strings.TrimSpace(cfg.LlamaVersion)
	}
	return probeLlamaBinaryVersion(llamaPath)
}

func updateLlamaCpp() error {
	fmt.Println("🔍 Checking for llama.cpp updates...")

	llamaPath, err := getLlamaCliPath()
	if err != nil {
		return fmt.Errorf("Could not determine llama.cpp path: %w", err)
	}

	if _, err := os.Stat(llamaPath); os.IsNotExist(err) {
		fmt.Println("llama.cpp is not installed yet (it will be downloaded automatically on first run).")
		return nil
	}

	latestTag, err := fetchLatestLlamaTag()
	if err != nil {
		return fmt.Errorf("Could not query latest llama.cpp release: %w", err)
	}
	latestTag = strings.TrimSpace(latestTag)

	cfg, _ := loadConfig()
	installedVersion := detectInstalledLlamaVersion(llamaPath, cfg)

	if installedVersion != "" && strings.EqualFold(installedVersion, latestTag) {
		// Persist detected version for managed installs if not recorded yet
		if isManagedLlamaPath(llamaPath) && cfg != nil && cfg.LlamaVersion != latestTag {
			cfg.LlamaVersion = latestTag
			_ = saveConfig(cfg)
		}
		fmt.Printf("✨ llama.cpp is already up to date (%s).\n", latestTag)
		return nil
	}

	if !isManagedLlamaPath(llamaPath) {
		if installedVersion != "" {
			fmt.Printf("⚠️  llama.cpp update available (%s → %s), but '%s' is managed externally. Please update it via your package manager.\n", installedVersion, latestTag, llamaPath)
		} else {
			fmt.Printf("⚠️  Latest llama.cpp is %s, but '%s' is managed externally. Please update it via your package manager.\n", latestTag, llamaPath)
		}
		return nil
	}

	if installedVersion != "" {
		fmt.Printf("New llama.cpp update found! Updating from %s to %s...\n", installedVersion, latestTag)
	} else {
		fmt.Printf("Updating llama.cpp to %s...\n", latestTag)
	}

	if err := installLlamaRelease(latestTag); err != nil {
		return err
	}

	fmt.Printf("✅ llama.cpp was successfully updated to %s!\n", latestTag)
	return nil
}

// installLlamaCpp downloads and installs the given llama.cpp release tag into ~/.alpaka/bin
// using a staging directory and atomic directory swap, then records LlamaVersion in config.json.
func installLlamaCpp(tag string) error {
	if err := initAlpakaDir(); err != nil {
		return fmt.Errorf("Could not create Alpaka directories: %w", err)
	}

	alpakaDir, err := getAlpakaDir()
	if err != nil {
		return err
	}

	downloadURL, err := getLlamaDownloadURL(tag)
	if err != nil {
		return fmt.Errorf("Could not determine download URL: %w", err)
	}

	stagingDir, err := os.MkdirTemp(alpakaDir, "llama-install-*")
	if err != nil {
		return fmt.Errorf("Could not create temporary staging directory: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	archivePath := filepath.Join(stagingDir, "llama.archive")
	if err := downloadFile(downloadURL, archivePath); err != nil {
		return fmt.Errorf("Download failed: %w", err)
	}

	extractDir := filepath.Join(stagingDir, "extracted")
	if err := os.MkdirAll(extractDir, 0755); err != nil {
		return fmt.Errorf("Could not create extraction directory: %w", err)
	}

	if runtime.GOOS == "windows" {
		err = extractZip(archivePath, extractDir)
	} else {
		err = extractTarGz(archivePath, extractDir)
	}
	if err != nil {
		return fmt.Errorf("Could not extract archive: %w", err)
	}

	cliName := llamaBinaryName("llama-cli")
	serverName := llamaBinaryName("llama-server")

	// Locate the directory containing llama-cli (may be extractDir itself or a versioned subfolder)
	var sourceBinDir string
	err = filepath.Walk(extractDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() && info.Name() == cliName {
			sourceBinDir = filepath.Dir(path)
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("Could not locate %s after extraction: %w", cliName, err)
	}
	if sourceBinDir == "" {
		return fmt.Errorf("Could not find %s in downloaded archive", cliName)
	}

	if runtime.GOOS != "windows" {
		for _, name := range []string{cliName, serverName} {
			p := filepath.Join(sourceBinDir, name)
			if _, statErr := os.Stat(p); statErr == nil {
				if err := os.Chmod(p, 0755); err != nil {
					return fmt.Errorf("Could not make %s executable: %w", name, err)
				}
			}
		}
	}

	binDir := filepath.Join(alpakaDir, "bin")
	oldBinDir := filepath.Join(alpakaDir, "bin.old")
	_ = os.RemoveAll(oldBinDir)

	hadExistingBin := false
	if _, statErr := os.Stat(binDir); statErr == nil {
		if err := os.Rename(binDir, oldBinDir); err != nil {
			return fmt.Errorf("Could not back up existing bin directory: %w", err)
		}
		hadExistingBin = true
	}

	if err := os.Rename(sourceBinDir, binDir); err != nil {
		if hadExistingBin {
			_ = os.Rename(oldBinDir, binDir)
		}
		return fmt.Errorf("Could not install new llama.cpp binaries: %w", err)
	}

	if hadExistingBin {
		_ = os.RemoveAll(oldBinDir)
	}

	cfg, err := loadConfig()
	if err != nil || cfg == nil {
		cfg = &Config{}
	}
	cfg.LlamaVersion = tag
	if err := saveConfig(cfg); err != nil {
		fmt.Printf("Warning: could not save llama.cpp version to config: %v\n", err)
	}

	return nil
}
