package main

import (
	"fmt"
	"os"

	"github.com/mfenderov/veronica/internal/mcpapp"
	"github.com/mfenderov/veronica/internal/supervisor"
)

// Version is the current release version of Veronica.
var Version = "0.1.0"

func main() {
	supervisor.MarkInheritedFDsCloseOnExec()
	rootCmd := mcpapp.NewRootCmd(Version)
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
