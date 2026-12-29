package version

import "testing"

// TestParseAndCompare 验证版本号归一化、合法性与点分三段比较语义。
func TestParseAndCompare(t *testing.T) {
	cases := []struct {
		raw   string
		valid bool
	}{
		{"1", true}, {"1.2", true}, {"1.2.3", true}, {" v1.2.3 ", true}, {"01.02.03", true},
		{"", false}, {"1.2.3.4", false}, {"1..2", false}, {"1.a", false}, {"-1.0.0", false}, {"v", false},
	}
	for _, tc := range cases {
		if got := Valid(tc.raw); got != tc.valid {
			t.Fatalf("Valid(%q)=%v want %v", tc.raw, got, tc.valid)
		}
	}
	if Normalize(" v1.2.3 ") != "1.2.3" {
		t.Fatalf("normalize unexpected: %q", Normalize(" v1.2.3 "))
	}
	compares := []struct {
		a, b string
		want int
	}{
		{"1.2.3", "1.2.3", 0}, {"1.2", "1.2.0", 0}, {"1.2.10", "1.2.9", 1},
		{"1.9.9", "2.0.0", -1}, {"", "1.0.0", -1}, {"bad", "0.0.1", -1},
	}
	for _, tc := range compares {
		if got := Compare(tc.a, tc.b); got != tc.want {
			t.Fatalf("Compare(%q,%q)=%d want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
