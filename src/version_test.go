package main

import "testing"

func TestBuildDateFromEpoch(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "valid epoch", input: "1765112713", want: "2025-12-07T13:05:13Z"},
		{name: "unset epoch", input: "0", want: "N/A"},
		{name: "invalid epoch", input: "invalid", want: "N/A"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := buildDateFromEpoch(test.input); got != test.want {
				t.Fatalf("buildDateFromEpoch(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}
