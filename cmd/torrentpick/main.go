// Command torrentpick indexes multiple .torrent files, provides a unified live
// split-pane TUI and AI-agent CLI for selective downloads, and manages a local
// Unix-socket BitTorrent daemon with persistent piece-level resume.
package main

import (
	"os"

	"github.com/wjkoh/torrentpick/internal/cli"
)

// version is injected at build time via -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	os.Exit(cli.Run(os.Args[1:], version, os.Stdin, os.Stdout, os.Stderr))
}
