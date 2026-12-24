package appserver

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

// ErrCLITooOld means the installed Codex CLI predates protocol behavior
// Counterpoint depends on.
var ErrCLITooOld = errors.New("the installed Codex CLI is too old for Counterpoint")

// cliVersion is a release version of the Codex CLI.
type cliVersion struct {
	major, minor, patch int
	prerelease          string // with its leading hyphen, or ""
}

// minCLIVersion is the first release whose model/list honors modelProvider.
// Earlier ones ignore the parameter without saying so and answer with the
// default provider's catalog.
func minCLIVersion() cliVersion { return cliVersion{major: 0, minor: 169, patch: 0} }

// userAgentVersion matches the "<originator>/<version> (<os>...)" string the
// app-server reports at initialize, which is where its version appears.
var userAgentVersion = regexp.MustCompile(`^[^/]*/(\d{1,6})\.(\d{1,6})\.(\d{1,6})(-[0-9A-Za-z.-]{1,64})?(?: |$)`)

// parseCLIVersion reads the CLI's version from its user agent. ok is false
// for an unrecognized string and for 0.0.0, which source builds report.
func parseCLIVersion(userAgent string) (v cliVersion, ok bool) {
	m := userAgentVersion.FindStringSubmatch(userAgent)
	if m == nil {
		return cliVersion{}, false
	}
	// The pattern admits only short digit runs, so these cannot fail.
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	v.prerelease = m[4]
	return v, v.major != 0 || v.minor != 0 || v.patch != 0
}

// before reports whether v precedes w, a full release. A prerelease of w
// precedes it.
func (v cliVersion) before(w cliVersion) bool {
	if v.major != w.major {
		return v.major < w.major
	}
	if v.minor != w.minor {
		return v.minor < w.minor
	}
	if v.patch != w.patch {
		return v.patch < w.patch
	}
	return v.prerelease != ""
}

func (v cliVersion) String() string {
	return fmt.Sprintf("%d.%d.%d%s", v.major, v.minor, v.patch, v.prerelease)
}
