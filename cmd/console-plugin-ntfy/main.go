// Command console-plugin-ntfy is a Console notifier plugin that publishes events
// to an ntfy topic, served over gRPC (hashicorp/go-plugin). The host (console)
// launches it as a subprocess; it is not run directly.
//
// Config is read from the environment inherited from the host:
//
//	CONSOLE_NTFY_SERVER      base URL of the ntfy server (default https://ntfy.sh)
//	CONSOLE_NTFY_TOPIC       topic to publish to (required)
//	CONSOLE_NTFY_TOKEN_FILE  optional path to a file holding an access token
package main

import (
	"fmt"
	"os"

	"github.com/moosequest/console/internal/notify/ntfy"
	"github.com/moosequest/console/internal/plugin"
)

func main() {
	server := os.Getenv("CONSOLE_NTFY_SERVER")
	if server == "" {
		server = "https://ntfy.sh"
	}
	topic := os.Getenv("CONSOLE_NTFY_TOPIC")
	if topic == "" {
		fmt.Fprintln(os.Stderr, "console-plugin-ntfy: CONSOLE_NTFY_TOPIC is required")
		os.Exit(1)
	}
	var opts []ntfy.Option
	if path := os.Getenv("CONSOLE_NTFY_TOKEN_FILE"); path != "" {
		tok, err := ntfy.ReadTokenFile(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "console-plugin-ntfy:", err)
			os.Exit(1)
		}
		opts = append(opts, ntfy.WithToken(tok))
	}
	plugin.ServeNotifier(ntfy.New(server, topic, opts...))
}
