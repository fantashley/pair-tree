package cli

import "runtime/debug"

// version is set at link time by packaged builds
// (-X github.com/fantashley/pair-tree/internal/cli.version=...).
var version string

// buildVersion is what --version prints: the linked-in version, else the
// module version `go install` records, else "dev".
func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
