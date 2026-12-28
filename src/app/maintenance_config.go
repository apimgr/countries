package app

import (
	"fmt"
	"os"

	"github.com/apimgr/countries/src/config"
)

func maintenanceConfigCommand(args []string, configPath string, command config.CommandOptions) error {
	if len(args) != 1 || args[0] != "show" {
		fmt.Fprintln(os.Stderr, "Usage: countries --maintenance config show")
		os.Exit(2)
	}
	output, err := config.ConfigWithSources(configPath, command)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to show configuration: %v\n", err)
		os.Exit(78)
	}
	if _, err := fmt.Fprint(os.Stdout, output); err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot write configuration to standard output: %v\n", err)
		os.Exit(74)
	}
	return nil
}
