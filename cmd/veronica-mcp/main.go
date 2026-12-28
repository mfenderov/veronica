package main

import (
	"fmt"
	"os"

	"github.com/mfenderov/veronica/internal/mcpapp"
	"github.com/mfenderov/veronica/internal/supervisor"
)

// Version is the current release version of veronica-mcp.
var Version = "0.1.0"

func main() {
	supervisor.MarkInheritedFDsCloseOnExec()
	if err := mcpapp.NewRootCmd(Version).Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
