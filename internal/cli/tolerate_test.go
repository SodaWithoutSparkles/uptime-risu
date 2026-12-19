package cli

import "testing"

// TestTolerateRendersThePolicyDefault pins the null-able budget rendering: an
// omitted key is unlimited for every policy except `any`, whose policy default
// is 0 since spec decision 3. An explicit value is printed as written.
func TestTolerateRendersThePolicyDefault(t *testing.T) {
	zero := 0
	two := 2
	cases := []struct {
		name   string
		policy string
		value  *int
		want   string
	}{
		{"any omitted", "any", nil, "0 (default for any)"},
		{"all omitted", "all", nil, "unlimited (default)"},
		{"quorum omitted", "quorum", nil, "unlimited (default)"},
		{"weighted omitted", "weighted", nil, "unlimited (default)"},
		{"any explicit zero", "any", &zero, "0"},
		{"all explicit zero", "all", &zero, "0"},
		{"explicit value", "any", &two, "2"},
	}
	for _, tc := range cases {
		if got := tolerate(tc.policy, tc.value); got != tc.want {
			t.Errorf("%s: tolerate(%q, %v) = %q, want %q", tc.name, tc.policy, tc.value, got, tc.want)
		}
	}
}
