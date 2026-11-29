package terminal

import "testing"

func TestCalculateMode(t *testing.T) {
	tests := []struct {
		cols, rows int
		want       SizeMode
	}{
		{39, 24, SizeModeMicro}, {80, 9, SizeModeMicro},
		{59, 24, SizeModeMinimal}, {80, 15, SizeModeMinimal},
		{79, 24, SizeModeCompact}, {100, 23, SizeModeCompact},
		{80, 24, SizeModeStandard}, {120, 39, SizeModeStandard},
		{120, 40, SizeModeWide}, {200, 59, SizeModeWide},
		{200, 60, SizeModeUltrawide}, {400, 79, SizeModeUltrawide},
		{400, 80, SizeModeMassive},
	}
	for _, test := range tests {
		if got := calculateMode(test.cols, test.rows); got != test.want {
			t.Errorf("calculateMode(%d, %d) = %v, want %v", test.cols, test.rows, got, test.want)
		}
	}
}

func TestSizeModeCapabilitiesAndFallbackSize(t *testing.T) {
	if !SizeModeStandard.ShowASCIIArt() || SizeModeCompact.ShowASCIIArt() {
		t.Fatal("ASCII art capability does not follow the standard breakpoint")
	}
	if !SizeModeCompact.ShowBorders() || SizeModeMinimal.ShowBorders() {
		t.Fatal("border capability does not follow the compact breakpoint")
	}
	if !SizeModeWide.ShowSidebar() || SizeModeStandard.ShowSidebar() {
		t.Fatal("sidebar capability does not follow the wide breakpoint")
	}
	if !SizeModeMinimal.ShowIcons() || SizeModeMicro.ShowIcons() {
		t.Fatal("icon capability does not follow the minimal breakpoint")
	}
	if got := SizeModeMicro.MaxTableColumns(); got != 2 {
		t.Fatalf("micro table columns = %d, want 2", got)
	}
	if got := SizeModeStandard.MaxTableColumns(); got != 6 {
		t.Fatalf("standard table columns = %d, want 6", got)
	}
	if got := GetTerminalSize(); got.Cols < 1 || got.Rows < 1 {
		t.Fatalf("terminal fallback size = %#v", got)
	}
}
