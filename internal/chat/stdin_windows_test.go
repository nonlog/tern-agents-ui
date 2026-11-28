//go:build windows

package chat

import "testing"

func TestNeedsMoreEscapeBytes(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"hello", false},
		{"\x1b", true},
		{"\x1b]", true},
		{"\x1b]877;tsp", true},
		{"\x1b]877;tsp;e;{\"ev\":\"ack\",\"sf\":\"s1\"", true},
		{"\x1b]877;tsp;e;{\"ev\":\"ack\",\"sf\":\"s1\",\"s\":152}\x07", false},
		{"\x1b]877;tsp;e;{\"ev\":\"ack\"}\x1b\\", false},
		{"\x1b_tsp;e;{}", true},
		{"\x1b_tsp;e;{}\x1b\\", false},
		{"\x1b[A", false},
	}
	for _, tc := range cases {
		if got := needsMoreEscapeBytes([]byte(tc.in)); got != tc.want {
			t.Errorf("needsMoreEscapeBytes(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
