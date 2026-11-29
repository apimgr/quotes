package format

import (
	"testing"
	"time"
)

func TestCount(t *testing.T) {
	if got := Count(12847, "en"); got != "12,847" {
		t.Fatalf("Count() = %q, want %q", got, "12,847")
	}
}

func TestDuration(t *testing.T) {
	tests := []struct {
		name  string
		value time.Duration
		want  string
	}{
		{name: "seconds", value: 45 * time.Second, want: "45 seconds"},
		{name: "two units", value: 2*time.Minute + 5*time.Second, want: "2 minutes 5 seconds"},
		{name: "hours", value: 90 * time.Minute, want: "1 hour 30 minutes"},
		{name: "days", value: 76 * time.Hour, want: "3 days 4 hours"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Duration(test.value, "en"); got != test.want {
				t.Fatalf("Duration() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSize(t *testing.T) {
	tests := []struct {
		name  string
		value int64
		want  string
	}{
		{name: "singular byte", value: 1, want: "1 byte"},
		{name: "bytes", value: 512, want: "512 bytes"},
		{name: "decimal unit", value: 1536, want: "1.5 kilobytes"},
		{name: "decimal plural", value: 2560, want: "2.5 kilobytes"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := Size(test.value, "en"); got != test.want {
				t.Fatalf("Size() = %q, want %q", got, test.want)
			}
		})
	}
}
