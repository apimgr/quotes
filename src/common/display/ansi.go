package display

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// CanUseANSI reports whether cursor and styling sequences are supported.
func CanUseANSI(env *DisplayEnv) bool {
	return env != nil && !env.IsDumbTerminal() && os.Getenv("NO_COLOR") == "" && env.IsTerminal
}

// Spinner is the output contract shared by terminal and plain-text spinners.
type Spinner interface {
	Start() error
	Update(string)
	Stop() error
}

type textSpinner struct {
	message string
	writer  *os.File
}

func (spinner *textSpinner) Start() error {
	_, err := fmt.Fprintf(spinner.writer, "Processing... %s\n", spinner.message)
	return err
}
func (spinner *textSpinner) Update(message string) { spinner.message = message }
func (spinner *textSpinner) Stop() error {
	_, err := fmt.Fprintf(spinner.writer, "Done. %s\n", spinner.message)
	return err
}

type ansiSpinner struct {
	message string
	writer  *os.File
	mu      sync.Mutex
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (spinner *ansiSpinner) Start() error {
	if _, err := fmt.Fprint(spinner.writer, "⠋ ", spinner.message); err != nil {
		return err
	}
	spinner.stop, spinner.done = make(chan struct{}), make(chan struct{})
	go spinner.animate()
	return nil
}

func (spinner *ansiSpinner) animate() {
	defer close(spinner.done)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	for index := 0; ; index++ {
		select {
		case <-spinner.stop:
			return
		case <-ticker.C:
			spinner.mu.Lock()
			_, err := fmt.Fprintf(spinner.writer, "\r\x1b[K%s %s", frames[index%len(frames)], spinner.message)
			spinner.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (spinner *ansiSpinner) Update(message string) {
	spinner.mu.Lock()
	spinner.message = message
	spinner.mu.Unlock()
}
func (spinner *ansiSpinner) Stop() error {
	if spinner.stop == nil || spinner.done == nil {
		return errors.New("spinner has not been started")
	}
	spinner.once.Do(func() { close(spinner.stop) })
	<-spinner.done
	spinner.mu.Lock()
	_, err := fmt.Fprintf(spinner.writer, "\r\x1b[KDone. %s\n", spinner.message)
	spinner.mu.Unlock()
	return err
}

// NewSpinner creates a spinner that avoids control sequences on dumb output.
func NewSpinner(env *DisplayEnv, message string) Spinner {
	if !CanUseANSI(env) {
		return &textSpinner{message: message, writer: os.Stderr}
	}
	return &ansiSpinner{message: message, writer: os.Stderr}
}

// ShowProgress renders progress as plain text or as a terminal progress bar.
func ShowProgress(env *DisplayEnv, percent int) error {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	if !CanUseANSI(env) {
		_, err := fmt.Fprintf(os.Stderr, "%d%% complete\n", percent)
		return err
	}
	if percent == 100 {
		_, err := fmt.Fprintf(os.Stderr, "\r[%-50s] %d%%\n", strings.Repeat("=", percent/2), percent)
		return err
	}
	_, err := fmt.Fprintf(os.Stderr, "\r[%-50s] %d%%", strings.Repeat("=", percent/2), percent)
	return err
}
