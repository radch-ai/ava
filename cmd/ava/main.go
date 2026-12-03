// Command ava runs the ava server and its maintenance commands.
package main

import (
	"errors"
	"os"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/radch-ai/ava/utils"
)

// Version is set at build time via -ldflags `-X main.Version=<tag>`.
var Version = "dev"

func main() {
	// Setup logging first (reads log level from env).
	logger := utils.SetupLogger("ava", "AVA")
	if err := newRootCmd(logger).Execute(); err != nil {
		os.Exit(1)
	}
}

// newRootCmd builds the command tree. The binary always requires a command:
// a root without RunE would print help and exit 0, which is not "requires a
// command".
func newRootCmd(logger zerolog.Logger) *cobra.Command {
	root := &cobra.Command{
		Use:   "ava",
		Short: "Personal superagent: control plane, gateway and web client",
		Long: "ava is a personal superagent.\n\n" +
			"It serves the API under /api and the gateway at /ws. `ava web` also serves\n" +
			"the web client from the same origin. Configuration is environment-only\n" +
			"(AVA_*, see .env.example).",
		RunE: func(*cobra.Command, []string) error {
			return errors.New("ava requires a command")
		},
	}
	// Keep the help surface to the commands this binary actually provides.
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(
		newServeCmd(logger),
		newWebCmd(logger),
		newRotateMasterCmd(logger),
		newRotateKeysCmd(logger),
	)
	return root
}
