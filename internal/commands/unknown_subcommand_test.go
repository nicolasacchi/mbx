package commands

import (
	"testing"
)

// A wrong word after a command group must not pass for a successful command.
func TestUnknownSubcommandIsAnError(t *testing.T) {
	root := rootCmd
	for _, group := range root.Commands() {
		if group.Runnable() || !group.HasSubCommands() {
			continue
		}
		root.SetArgs([]string{group.Name(), "nosuch"})
		t.Cleanup(func() { root.SetArgs(nil) })
		if err := Execute(); err == nil {
			t.Errorf("%s nosuch: no error", group.Name())
		}
	}
}
