// Package version exposes the VCS state the go toolchain stamps into
// binaries built from a repository checkout (see "go help buildvcs").
package version

import (
	"regexp"
	"runtime/debug"
	"strings"
)

// pseudoVersion matches the versions Go generates for untagged commits.
var pseudoVersion = regexp.MustCompile(`[.-]\d{14}-[0-9a-f]{12}$`)

// Version describes the VCS state the binary was built from.
type Version struct {
	Tag      string // release tag; empty when the commit is untagged
	Revision string // full commit hash
	Dirty    bool   // working tree had uncommitted changes
}

// Get returns the VCS metadata embedded in the running binary. The second
// return value is false when there is none, e.g. the binary was built via
// go run (which never stamps), outside a repository, or with
// -buildvcs=false.
func Get() (Version, bool) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return Version{}, false
	}
	v := Version{Tag: releaseTag(bi.Main.Version)}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			v.Revision = s.Value
		case "vcs.modified":
			v.Dirty = s.Value == "true"
		}
	}
	if v.Revision == "" {
		return Version{}, false
	}
	return v, true
}

// releaseTag returns the tag in a stamped module version, or "" if there is
// none.
func releaseTag(modVersion string) string {
	tag := strings.TrimSuffix(modVersion, "+dirty")
	if !strings.HasPrefix(tag, "v") || pseudoVersion.MatchString(tag) {
		return ""
	}
	return tag
}

// String returns a compact display form: the release tag if there is one,
// otherwise the abbreviated commit hash, suffixed "-dirty" when the build captured uncommitted changes.
func (v Version) String() string {
	rev := v.Revision
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if v.Tag != "" {
		rev = v.Tag
	}
	if v.Dirty {
		return rev + "-dirty"
	}
	return rev
}
