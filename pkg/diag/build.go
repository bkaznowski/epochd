package diag

import (
	"runtime/debug"
	"strings"
)

const modulePath = "github.com/bkaznowski/epochd"

// Version describes the epochd build this program contains, for a bug report: the
// module version when it was built from a tagged release, otherwise the commit it was
// built from (with "+dirty" for uncommitted changes). A program that uses
// pkg/faketime as a library gets the version of the dependency it was built with.
// It returns "unknown" when the build carries no information, as under `go run` of a
// file or in a stripped binary.
func Version() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	version := bi.Main.Version
	if bi.Main.Path != modulePath {
		version = ""
		for _, d := range bi.Deps {
			if d.Path == modulePath || strings.HasPrefix(d.Path, modulePath+"/") {
				version = d.Version
				if d.Replace != nil && d.Replace.Version != "" {
					version = d.Replace.Version
				} else if d.Replace != nil {
					version += " (replaced by a local copy)"
				}
				break
			}
		}
	}
	var rev, dirty string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "+dirty"
			}
		}
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	switch {
	case version != "" && version != "(devel)":
		return version
	case rev != "":
		return "devel " + rev + dirty
	case version != "":
		return version
	}
	return "unknown"
}
