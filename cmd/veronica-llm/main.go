package main

import (
	"fmt"
	"os"

	"github.com/mfenderov/veronica/internal/llmcli"
)

// Version is the current release version of veronica-llm.
var Version = "0.1.0"

func main() {
	llmcli.ConfigureLogging(os.Stderr)
	if err := llmcli.NewRootCmd(Version).Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
