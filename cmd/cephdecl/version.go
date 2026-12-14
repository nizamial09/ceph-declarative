package main

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/ceph/go-ceph/rados"
)

// Build metadata, injected at link time via -ldflags (see the Makefile `build` target and
// the RPM spec `%build` section). Safe defaults keep `go build`/`go run` self-describing.
var (
	commit    = "unknown"
	buildDate = "unknown"
)

// runVersion prints machine-consumable build and runtime version information. Like the
// other machine payloads, it goes to stdout (stderr is reserved for human/log output).
func runVersion() {
	fmt.Print(formatVersion(version, commit, buildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH, libradosVersion()))
}

// libradosVersion reports the runtime librados version linked into the binary.
func libradosVersion() string {
	major, minor, extra := rados.Version()
	return fmt.Sprintf("%d.%d.%d", major, minor, extra)
}

// formatVersion renders the version report. It is a pure function of its inputs so it can
// be unit-tested without CGO or a live librados.
func formatVersion(version, commit, buildDate, goVersion, goos, goarch, librados string) string {
	return fmt.Sprintf(
		"cephdecl %s\n"+
			"  commit:    %s\n"+
			"  built:     %s\n"+
			"  go:        %s\n"+
			"  platform:  %s/%s\n"+
			"  librados:  %s\n",
		version, commit, buildDate, goVersion, goos, goarch, librados,
	)
}

// normalizeRPMVersion converts a SemVer-ish tag into an RPM-compatible Version string: it
// strips a leading "v", turns the first "-" (the pre-release separator) into "~" so RPM
// orders pre-releases before the final release, and replaces any further "-" with "." since
// an RPM Version field may not contain "-". It is the tested source of truth for the
// identical derivation performed by the Makefile's RPM_VERSION variable; keep them in sync.
func normalizeRPMVersion(raw string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexByte(trimmed, '-'); idx >= 0 {
		preRelease := strings.ReplaceAll(trimmed[idx+1:], "-", ".")
		trimmed = trimmed[:idx] + "~" + preRelease
	}
	return trimmed
}
