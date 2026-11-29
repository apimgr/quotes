package display

import (
	"os"
	"sync"
)

var emojiPreferenceMu sync.RWMutex
var emojiPreference *bool

// ColorEnabled applies a forced color setting before NO_COLOR and terminal detection.
func ColorEnabled(forceColor *bool) bool {
	if forceColor != nil {
		return *forceColor
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	env := DetectDisplayEnv()
	return env.IsTerminal && !env.IsDumbTerminal()
}

// SetEmojiPreference stores an optional explicit output.emoji setting for this process.
func SetEmojiPreference(enabled *bool) {
	emojiPreferenceMu.Lock()
	defer emojiPreferenceMu.Unlock()
	if enabled == nil {
		emojiPreference = nil
		return
	}
	value := *enabled
	emojiPreference = &value
}

// EmojiEnabled disables decorative emoji in dumb terminals, unless NO_COLOR or an explicit setting applies.
func EmojiEnabled() bool {
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	emojiPreferenceMu.RLock()
	preference := emojiPreference
	if preference != nil {
		enabled := *preference
		emojiPreferenceMu.RUnlock()
		return enabled
	}
	emojiPreferenceMu.RUnlock()
	return os.Getenv("NO_COLOR") == ""
}
