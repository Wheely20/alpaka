package main

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"alpaka/tools"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var toolCmd = &cobra.Command{
	Use:   "tool",
	Short: "Manages native MCP tools (interactive TUI when run without subcommand)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
			return startToolManagerTUI()
		}
		return cmd.Help()
	},
}

var toolListCmd = &cobra.Command{
	Use:   "list",
	Short: "Shows all available native MCP tools",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		fmt.Println("Native MCP-Tools:")
		for toolName := range tools.Registry {
			// ANSI Farbcode: 32m = Grün, 31m = Rot, 0m = Reset
			status := "\033[32m[ON]\033[0m "
			if !cfg.IsToolActive(toolName) {
				status = "\033[31m[OFF]\033[0m"
			}
			fmt.Printf("  %s %s\n", status, toolName)
		}
		return nil
	},
}

var toolDisableCmd = &cobra.Command{
	Use:   "disable [name]",
	Short: "Deactivates a native MCP tool",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		toolName := args[0]

		// Check if the tool exists
		if _, exists := tools.Registry[toolName]; !exists {
			return fmt.Errorf("Tool '%s' does not exist", toolName)
		}

		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		if !cfg.IsToolActive(toolName) {
			fmt.Printf("The tool '%s' is already disabled.\n", toolName)
			return nil
		}

		// Remove the tool from the enabled list
		var newEnabled []string
		for _, t := range cfg.EnabledTools {
			if t != toolName {
				newEnabled = append(newEnabled, t)
			}
		}
		cfg.EnabledTools = newEnabled

		if err := saveConfig(cfg); err != nil {
			return fmt.Errorf("Error saving configuration: %w", err)
		}

		fmt.Printf("Tool '%s' has been disabled.\n", toolName)
		return nil
	},
}

var toolEnableCmd = &cobra.Command{
	Use:   "enable [name]",
	Short: "Activates a native MCP tool (tools are disabled by default)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		toolName := args[0]

		// Check if the tool exists
		if _, exists := tools.Registry[toolName]; !exists {
			return fmt.Errorf("Tool '%s' does not exist", toolName)
		}

		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		if cfg.IsToolActive(toolName) {
			fmt.Printf("The tool '%s' is already active.\n", toolName)
			return nil
		}

		// Add the tool to the enabled list
		cfg.EnabledTools = append(cfg.EnabledTools, toolName)

		if err := saveConfig(cfg); err != nil {
			return fmt.Errorf("Error saving configuration: %w", err)
		}

		fmt.Printf("Tool '%s' has been enabled.\n", toolName)
		return nil
	},
}

// validateConfirmPattern validates a confirmation pattern (<server>__<tool> or <server>__*).
func validateConfirmPattern(pattern string) (string, error) {
	if strings.ContainsAny(pattern, " \t\n\r") {
		return "", fmt.Errorf("invalid confirmation pattern '%s', expected <server>%s<tool> or <server>%s*", pattern, toolNameSeparator, toolNameSeparator)
	}
	parts := strings.SplitN(pattern, toolNameSeparator, 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid confirmation pattern '%s', expected <server>%s<tool> or <server>%s*", pattern, toolNameSeparator, toolNameSeparator)
	}
	return parts[0], nil
}

// addConfirmPattern adds pattern to cfg.ConfirmTools if not already present.
func addConfirmPattern(cfg *Config, pattern string) bool {
	if slices.Contains(cfg.ConfirmTools, pattern) {
		return false
	}
	cfg.ConfirmTools = append(cfg.ConfirmTools, pattern)
	return true
}

// removeConfirmPattern removes pattern from cfg.ConfirmTools if present.
func removeConfirmPattern(cfg *Config, pattern string) bool {
	var updated []string
	removed := false
	for _, entry := range cfg.ConfirmTools {
		if entry == pattern {
			removed = true
			continue
		}
		updated = append(updated, entry)
	}
	if removed {
		cfg.ConfirmTools = updated
	}
	return removed
}

var toolConfirmCmd = &cobra.Command{
	Use:   "confirm",
	Short: "Manages tool confirmation rules",
}

var toolConfirmListCmd = &cobra.Command{
	Use:   "list",
	Short: "Lists all tools and patterns requiring confirmation",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		var builtIn []string
		for name, def := range tools.Registry {
			if def.NeedsConfirmation {
				builtIn = append(builtIn, internalServerName+toolNameSeparator+name)
			}
		}
		sort.Strings(builtIn)

		configured := slices.Clone(cfg.ConfirmTools)
		sort.Strings(configured)

		if len(builtIn) == 0 && len(configured) == 0 {
			fmt.Println("No confirmation rules configured.")
			return nil
		}

		fmt.Println("Tools requiring confirmation:")
		for _, name := range builtIn {
			fmt.Printf("  %s [built-in]\n", name)
		}
		for _, pattern := range configured {
			fmt.Printf("  %s\n", pattern)
		}
		return nil
	},
}

var toolConfirmAddCmd = &cobra.Command{
	Use:   "add [pattern]",
	Short: "Requires confirmation before running a tool (<server>__<tool> or <server>__*)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pattern := args[0]
		serverName, err := validateConfirmPattern(pattern)
		if err != nil {
			return err
		}

		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		if serverName != internalServerName {
			if _, ok := cfg.MCPServers[serverName]; !ok {
				fmt.Printf("Warning: MCP server '%s' is not configured.\n", serverName)
			}
		}

		if !addConfirmPattern(cfg, pattern) {
			fmt.Printf("Confirmation rule '%s' already exists.\n", pattern)
			return nil
		}

		if err := saveConfig(cfg); err != nil {
			return fmt.Errorf("Error saving configuration: %w", err)
		}

		fmt.Printf("Confirmation rule '%s' added.\n", pattern)
		return nil
	},
}

var toolConfirmRemoveCmd = &cobra.Command{
	Use:   "remove [pattern]",
	Short: "Removes a tool confirmation rule",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pattern := args[0]
		cfg, err := loadConfig()
		if err != nil {
			return fmt.Errorf("Could not load configuration: %w", err)
		}

		if !removeConfirmPattern(cfg, pattern) {
			fmt.Printf("Confirmation rule '%s' not found.\n", pattern)
			return nil
		}

		if err := saveConfig(cfg); err != nil {
			return fmt.Errorf("Error saving configuration: %w", err)
		}

		fmt.Printf("Confirmation rule '%s' removed.\n", pattern)
		return nil
	},
}

func init() {
	// Add commands
	toolConfirmCmd.AddCommand(toolConfirmListCmd, toolConfirmAddCmd, toolConfirmRemoveCmd)
	toolCmd.AddCommand(toolListCmd)
	toolCmd.AddCommand(toolEnableCmd)
	toolCmd.AddCommand(toolDisableCmd)
	toolCmd.AddCommand(toolConfirmCmd)
}
