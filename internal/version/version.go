// Package version provides the single source of truth for ghosthand build metadata.
package version

import "runtime/debug"

// Version is the semantic version of ghosthand (0.x.y during 0.x evolution). Version, Commit, and
// BuildDate are variables only so that release builds can set them at link time via -ldflags -X.
var (
	Version   = "0.10.0-dev"
	Commit    = ""
	BuildDate = ""
)

// ResolvedCommit returns the link-time Commit, falling back to Go VCS build info or "unknown".
func ResolvedCommit() string {
	if Commit != "" {
		return Commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		var rev string
		var modified bool
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if modified {
				return rev + "-dirty"
			}
			return rev
		}
	}
	return "unknown"
}

// ResolvedBuildDate returns the link-time BuildDate, falling back to Go VCS commit time if present.
func ResolvedBuildDate() string {
	if BuildDate != "" {
		return BuildDate
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.time" && s.Value != "" {
				return s.Value
			}
		}
	}
	return ""
}
