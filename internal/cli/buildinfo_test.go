package cli

import "testing"

// TestBuildVersion: the stamp is "v{Version} - {Commit}[-dirty][ [nightly]]",
// with the commit part omitted when Commit is empty.
func TestBuildVersion(t *testing.T) {
	version, commit, dirty, nightly := Version, Commit, Dirty, Nightly
	t.Cleanup(func() {
		Version, Commit, Dirty, Nightly = version, commit, dirty, nightly
	})

	Version = "0.3.0"

	cases := map[string]struct {
		commit  string
		dirty   string
		nightly string
		want    string
	}{
		"plain":          {want: "v0.3.0"},
		"commit":         {commit: "abc1234", want: "v0.3.0 - abc1234"},
		"commit dirty":   {commit: "abc1234", dirty: "1", want: "v0.3.0 - abc1234-dirty"},
		"commit nightly": {commit: "abc1234", nightly: "1", want: "v0.3.0 - abc1234 [nightly]"},
		"commit dirty nightly": {
			commit:  "abc1234",
			dirty:   "1",
			nightly: "1",
			want:    "v0.3.0 - abc1234-dirty [nightly]",
		},
		"nightly without commit": {nightly: "1", want: "v0.3.0 [nightly]"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			Commit, Dirty, Nightly = tc.commit, tc.dirty, tc.nightly
			if got := BuildVersion(); got != tc.want {
				t.Errorf("BuildVersion() = %q, want %q", got, tc.want)
			}
		})
	}
}
