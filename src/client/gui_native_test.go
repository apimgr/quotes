//go:build gui && (linux || darwin || windows)

package main

import (
	"testing"

	"github.com/spf13/cobra"
)

func TestGUIScreensMatchCLICommandOrder(t *testing.T) {
	commands := []*cobra.Command{randomCommand(), categoriesCommand(), quoteCommand(), listCommand()}
	want := []string{"Random quote", "Categories", "Quote by ID", "List quotes"}
	if len(guiCommandScreenNames) != len(commands) {
		t.Fatalf("GUI screen count=%d, CLI command count=%d", len(guiCommandScreenNames), len(commands))
	}
	for index, command := range commands {
		if guiCommandScreenNames[index] != want[index] {
			t.Errorf("GUI screen %d=%q, want %q for CLI command %q", index, guiCommandScreenNames[index], want[index], command.Name())
		}
	}
}
