package version

import "testing"

func TestString(t *testing.T) {
	tests := []struct {
		name string
		v    Version
		want string
	}{
		{"short hash", Version{Revision: "abc1234"}, "abc1234"},
		{"long hash is abbreviated", Version{Revision: "56705db0123456789abcdef"}, "56705db"},
		{"dirty", Version{Revision: "56705db0123456789abcdef", Dirty: true}, "56705db-dirty"},
		{"tagged", Version{Tag: "v0.2.3", Revision: "56705db0123456789abcdef"}, "v0.2.3"},
		{"tagged and dirty", Version{Tag: "v0.2.3", Revision: "56705db", Dirty: true}, "v0.2.3-dirty"},
		{"no revision", Version{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.v.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReleaseTag(t *testing.T) {
	for in, want := range map[string]string{
		"v0.2.3":                               "v0.2.3",
		"v0.2.3+dirty":                         "v0.2.3",
		"v1.0.0-rc.1":                          "v1.0.0-rc.1",
		"v0.2.4-0.20261210212500-1c28bae314f2": "",
		"v0.0.0-20261210212500-1c28bae314f2+dirty":  "",
		"v1.0.0-rc.1.0.20261210212500-1c28bae314f2": "",
		"(devel)": "",
		"":        "",
	} {
		if got := releaseTag(in); got != want {
			t.Errorf("releaseTag(%q) = %q, want %q", in, got, want)
		}
	}
}
