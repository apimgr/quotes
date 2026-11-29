package display

import "testing"

func TestColorEnabledForceOverridesEnvironment(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "dumb")
	force := true
	if !ColorEnabled(&force) {
		t.Fatal("forced color was disabled by terminal environment")
	}
	force = false
	if ColorEnabled(&force) {
		t.Fatal("forced color off was ignored")
	}
}

func TestEmojiEnabledPrecedence(t *testing.T) {
	t.Setenv("TERM", "xterm")
	t.Setenv("NO_COLOR", "1")
	SetEmojiPreference(nil)
	t.Cleanup(func() { SetEmojiPreference(nil) })
	if EmojiEnabled() {
		t.Fatal("NO_COLOR did not disable emoji")
	}
	enabled := true
	SetEmojiPreference(&enabled)
	if !EmojiEnabled() {
		t.Fatal("explicit emoji setting did not override NO_COLOR")
	}
	t.Setenv("TERM", "dumb")
	if EmojiEnabled() {
		t.Fatal("TERM=dumb did not disable emoji")
	}
}
