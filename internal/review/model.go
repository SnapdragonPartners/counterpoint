package review

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/SnapdragonPartners/counterpoint/internal/appserver"
)

// modelCheckTimeout bounds the catalog lookup. It is advisory, so it gets a
// small share of the setup budget and a review never waits long for it.
const modelCheckTimeout = 10 * time.Second

// modelName is what configuration may name as the review model. Whether the
// model exists is the app-server's to say; this only keeps a typo such as a
// stray space or quote from getting that far.
var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// ModelAccepted reports whether s is shaped like a model name.
func ModelAccepted(s string) bool {
	return modelName.MatchString(s)
}

// versionedModel matches names such as gpt-6-sol and gpt-6.2-sol: a prefix,
// a major and optional minor version, and a family. The bounds also make a
// matched name safe to quote in a warning.
var versionedModel = regexp.MustCompile(`^([a-z]{1,16})-([0-9]{1,4})(?:\.([0-9]{1,4}))?-([a-z]{1,32})$`)

// modelVersion is a parsed versionedModel name.
type modelVersion struct {
	line         string // prefix and family: what must match to be comparable
	major, minor int
}

func parseModel(name string) (modelVersion, bool) {
	m := versionedModel.FindStringSubmatch(name)
	if m == nil {
		return modelVersion{}, false
	}
	major, _ := strconv.Atoi(m[2]) // the pattern admits only short digit runs
	minor, _ := strconv.Atoi(m[3]) // an absent minor is zero
	return modelVersion{line: m[1] + "-" + m[4], major: major, minor: minor}, true
}

func (v modelVersion) newerThan(o modelVersion) bool {
	if v.major != o.major {
		return v.major > o.major
	}
	return v.minor > o.minor
}

// newerModel returns the newest visible catalog model of current's own
// family that is newer than current, or "". Families are never compared
// with each other: they differ in price and purpose, not in age. A name
// that does not parse yields no claim.
func newerModel(current string, catalog []appserver.Model) string {
	best, ok := parseModel(current)
	if !ok {
		return ""
	}
	name := ""
	for _, m := range catalog {
		v, ok := parseModel(m.Name)
		if ok && !m.Hidden && v.line == best.line && v.newerThan(best) {
			best, name = v, m.Name
		}
	}
	return name
}

// checkModel compares the review's model with the catalog. It queues a
// warning when a newer model of the same family is listed, and reports
// whether the catalog was read and does not list the model at all. Its
// failures do not fail a review while the connection stays usable; a response
// over the message bound closes it. It says nothing when the review's model is
// not known.
func (s *Service) checkModel(ctx context.Context, reviewer Reviewer, thread appserver.Thread, cwd string) (unlisted bool) {
	ctx, cancel := context.WithTimeout(ctx, s.modelTimeout)
	defer cancel()
	model := thread.Model
	if thread.Provider == "" {
		s.log.Warn("model catalog not checked: the thread reports no model provider", "request", RequestIDFrom(ctx), "model", model)
		return false
	}
	// The catalog comes first: without one, which includes every CLI of
	// unknown version, nothing else needs to be asked.
	catalog, err := reviewer.Models(ctx, thread.Provider)
	if err != nil {
		s.log.Warn("model catalog not checked", "request", RequestIDFrom(ctx), "model", model, "error", err)
		return false
	}
	if len(catalog) == 0 {
		return false
	}
	// A pin sets Codex's review_model as well as the thread's model, so
	// only an unpinned review can be on a model the thread does not report.
	if s.model == "" {
		configured, err := reviewer.ConfiguredReviewModel(ctx, cwd)
		if err != nil {
			s.log.Warn("review model not established", "request", RequestIDFrom(ctx), "thread_model", model, "error", err)
			return false
		}
		if configured != "" {
			model = configured
		}
	}
	if model == "" {
		s.log.Warn("review model not established: the thread reports none", "request", RequestIDFrom(ctx))
		return false
	}
	if newer := newerModel(model, catalog); newer != "" {
		reviewer.AddWarning(fmt.Sprintf("this review's model is %s; %s is the newest model of that family this Codex CLI lists. "+
			"Set review_model in the Counterpoint configuration file to change it", model, newer))
	}
	for _, m := range catalog {
		if m.Name == model {
			return false
		}
	}
	return true
}

// unlistedModelHint explains a failed turn on a model the CLI does not list.
// The app-server's own message blames the account, but the usual cause is a
// CLI older than the model.
const unlistedModelHint = "this Codex CLI does not list the model in use, so the CLI may be too old for it: " +
	"run `codex update`, or set review_model in the Counterpoint configuration file to a listed model"
