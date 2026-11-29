package terminal

import (
	"os"

	"golang.org/x/term"
)

// SizeMode describes the layout density supported by the current terminal.
type SizeMode int

const (
	// SizeModeMicro applies below 40 columns or 10 rows.
	SizeModeMicro SizeMode = iota
	// SizeModeMinimal applies below 60 columns or 16 rows.
	SizeModeMinimal
	// SizeModeCompact applies below 80 columns or 24 rows.
	SizeModeCompact
	// SizeModeStandard applies below 120 columns or 40 rows.
	SizeModeStandard
	// SizeModeWide applies below 200 columns or 60 rows.
	SizeModeWide
	// SizeModeUltrawide applies below 400 columns or 80 rows.
	SizeModeUltrawide
	// SizeModeMassive applies at 400 or more columns and 80 or more rows.
	SizeModeMassive
)

// TerminalSize holds the detected terminal dimensions and layout mode.
type TerminalSize struct {
	Cols int
	Rows int
	Mode SizeMode
}

// GetTerminalSize reads the terminal dimensions and supplies standard fallbacks.
func GetTerminalSize() TerminalSize {
	cols, rows, _ := term.GetSize(int(os.Stdout.Fd()))
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return TerminalSize{Cols: cols, Rows: rows, Mode: calculateMode(cols, rows)}
}

// CalculateMode selects a layout mode for the supplied terminal dimensions.
func CalculateMode(cols, rows int) SizeMode { return calculateMode(cols, rows) }

func calculateMode(cols, rows int) SizeMode {
	switch {
	case cols < 40 || rows < 10:
		return SizeModeMicro
	case cols < 60 || rows < 16:
		return SizeModeMinimal
	case cols < 80 || rows < 24:
		return SizeModeCompact
	case cols < 120 || rows < 40:
		return SizeModeStandard
	case cols < 200 || rows < 60:
		return SizeModeWide
	case cols < 400 || rows < 80:
		return SizeModeUltrawide
	default:
		return SizeModeMassive
	}
}

// ShowASCIIArt reports whether there is enough space for decorative text art.
func (mode SizeMode) ShowASCIIArt() bool { return mode >= SizeModeStandard }

// ShowBorders reports whether bordered panels fit the current layout.
func (mode SizeMode) ShowBorders() bool { return mode >= SizeModeCompact }

// ShowSidebar reports whether a sidebar fits the current layout.
func (mode SizeMode) ShowSidebar() bool { return mode >= SizeModeWide }

// ShowIcons reports whether icons fit the current layout.
func (mode SizeMode) ShowIcons() bool { return mode >= SizeModeMinimal }

// MaxTableColumns returns the practical column limit for the layout mode.
func (mode SizeMode) MaxTableColumns() int {
	switch mode {
	case SizeModeMicro:
		return 2
	case SizeModeMinimal:
		return 3
	case SizeModeCompact:
		return 4
	case SizeModeStandard:
		return 6
	default:
		return 10
	}
}
