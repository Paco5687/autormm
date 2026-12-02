//go:build !windows

package agent

import "os"

// defaultBrowseDir is where the file browser opens when the viewer has not
// asked for a path. Off Windows the agent runs as the account whose files are
// interesting, so its own home is the right place.
func defaultBrowseDir() (string, error) {
	return os.UserHomeDir()
}
