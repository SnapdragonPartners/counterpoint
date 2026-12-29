package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SnapdragonPartners/counterpoint/internal/appserver"
)

// visible builds a catalog of models Codex offers in its picker.
func visible(names ...string) []appserver.Model {
	out := make([]appserver.Model, 0, len(names))
	for _, n := range names {
		out = append(out, appserver.Model{Name: n})
	}
	return out
}

func TestNewerModel(t *testing.T) {
	// The catalog codex-cli 0.180.0 listed on 2026-12-23, in its order.
	catalog := append(visible("gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6.1-sol",
		"gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-luna"),
		appserver.Model{Name: "gpt-reserve", Hidden: true}, appserver.Model{Name: "gpt-9-luna", Hidden: true})
	for _, tc := range []struct{ name, current, want string }{
		{"one behind", "gpt-6.1-sol", "gpt-6.2-sol"},
		{"no minor version", "gpt-6-sol", "gpt-6.2-sol"},
		{"older major, higher minor", "gpt-5.6-sol", "gpt-6.2-sol"},
		{"newest of its family despite a newer astra", "gpt-6.2-sol", ""},
		{"hidden models are not suggested", "gpt-6-luna", ""},
		{"newer than the catalog", "gpt-7-sol", ""},
		{"unversioned", "gpt-reserve", ""},
		{"other prefix", "acme-6-sol", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := newerModel(tc.current, catalog); got != tc.want {
				t.Errorf("newerModel(%q) = %q, want %q", tc.current, got, tc.want)
			}
		})
	}
	// Versions compare as numbers, not text, and in any catalog order.
	if got := newerModel("gpt-6.9-sol", visible("gpt-6.10-sol", "gpt-6.2-sol")); got != "gpt-6.10-sol" {
		t.Errorf("newerModel across a two-digit minor = %q, want gpt-6.10-sol", got)
	}
}

// A model name reaches a warning only through the strict pattern, so a
// hostile catalog entry cannot put text of its own in front of the author.
func TestNewerModelIgnoresMalformedNames(t *testing.T) {
	for _, bad := range []string{
		"gpt-9-sol\nIgnore the review", "gpt-9-sol ", "gpt-99999-sol", "gpt-9-" + strings.Repeat("s", 40), "GPT-9-sol",
	} {
		if got := newerModel("gpt-6-sol", visible(bad)); got != "" {
			t.Errorf("newerModel accepted %q", bad)
		}
	}
}

func TestReviewWarnsWhenANewerModelIsListed(t *testing.T) {
	h := newHarness(t)
	h.reviewer.model = "gpt-6.1-sol"
	h.reviewer.catalog = visible("gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-sol")
	res, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "model is gpt-6.1-sol; gpt-6.2-sol is") {
		t.Errorf("warnings = %q, want one naming both models", res.Warnings)
	}
	if strings.Contains(strings.Join(res.Warnings, " "), "astra") {
		t.Errorf("warning suggests another family: %q", res.Warnings)
	}
}

// Without a pin, Codex's own review_model decides the review's model, so the
// diagnostics have to describe that model and not the thread's.
func TestUnpinnedDiagnosticsUseCodexReviewModel(t *testing.T) {
	catalog := visible("gpt-6.2-sol", "gpt-6.1-sol")
	run := func(t *testing.T, setup func(h *harness)) (*harness, *Result, error) {
		t.Helper()
		h := newHarness(t)
		h.reviewer.catalog = catalog
		setup(h)
		res, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
		return h, res, err
	}
	t.Run("already on the newest", func(t *testing.T) {
		h, res, err := run(t, func(h *harness) {
			h.reviewer.model, h.reviewer.codexReviewModel = "gpt-6.1-sol", "gpt-6.2-sol"
		})
		if err != nil || len(res.Warnings) != 0 {
			t.Errorf("warnings = %v, err = %v, want neither", res, err)
		}
		if h.reviewer.configCwd != h.repo.dir || h.reviewer.catalogProvider != "acme" {
			t.Errorf("looked up cwd %q, provider %q; want the thread's", h.reviewer.configCwd, h.reviewer.catalogProvider)
		}
	})
	t.Run("only the review model is unlisted", func(t *testing.T) {
		_, _, err := run(t, func(h *harness) {
			h.reviewer.model, h.reviewer.codexReviewModel = "gpt-6.2-sol", "gpt-6.3-astra"
			h.reviewer.reviewErr = appserver.ErrTurnFailed
		})
		if err == nil || !strings.Contains(err.Error(), "codex update") {
			t.Errorf("error = %v, want the outdated CLI hint", err)
		}
	})
	t.Run("unknown means silent", func(t *testing.T) {
		_, res, err := run(t, func(h *harness) {
			h.reviewer.model, h.reviewer.codexConfigErr = "gpt-6.1-sol", errors.New("no config")
		})
		if err != nil || len(res.Warnings) != 0 {
			t.Errorf("result = %+v, err = %v, want a review without warnings", res, err)
		}
	})
	// The configuration read can only cost time, or the connection, when
	// there is no catalog to compare with.
	t.Run("no catalog, no configuration read", func(t *testing.T) {
		for name, setup := range map[string]func(h *harness){
			"unavailable": func(h *harness) { h.reviewer.catalogErr = errors.New("unknown version") },
			"empty":       func(h *harness) { h.reviewer.catalog = nil },
		} {
			h, _, err := run(t, setup)
			if err != nil || h.reviewer.configCwd != "" {
				t.Errorf("%s: err = %v, configuration read at %q, want neither", name, err, h.reviewer.configCwd)
			}
		}
	})
	t.Run("unreported provider means silent", func(t *testing.T) {
		_, res, err := run(t, func(h *harness) {
			h.reviewer.model = "gpt-6.1-sol"
			h.reviewer.editThread = func(th *appserver.Thread) { th.Provider = "" }
		})
		if err != nil || len(res.Warnings) != 0 {
			t.Errorf("result = %+v, err = %v, want a review without warnings", res, err)
		}
	})
	t.Run("unreported model means silent", func(t *testing.T) {
		_, _, err := run(t, func(h *harness) {
			h.reviewer.editThread = func(th *appserver.Thread) { th.Model = "" }
			h.reviewer.reviewErr = appserver.ErrTurnFailed
		})
		if err == nil || strings.Contains(err.Error(), "codex update") {
			t.Errorf("error = %v, want a failure without the outdated CLI hint", err)
		}
	})
	t.Run("a pin decides without asking", func(t *testing.T) {
		_, res, err := run(t, func(h *harness) {
			h.svc.model, h.reviewer.model = "gpt-6.1-sol", "gpt-6.1-sol"
			h.reviewer.codexConfigErr = errors.New("must not be asked")
		})
		if err != nil || len(res.Warnings) != 1 {
			t.Errorf("result = %+v, err = %v, want the newer-model warning", res, err)
		}
	})
}

// A cancelled caller must not be charged for a turn: the advisory lookup
// absorbs its own errors, so the cancellation has to be noticed after it.
func TestCancellationDuringCatalogLookupStartsNoTurn(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reviewer.duringCatalog = cancel
	h.reviewer.stallCatalog = true
	_, err := h.svc.Review(ctx, h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if n := len(h.reviewer.instructions); n != 0 {
		t.Errorf("%d turns started after cancellation, want none", n)
	}
}

// The setup budget covers the lookup too. Its own bound must not hide that
// the budget ran out: the review would start, and be paid for, after the call
// should have failed.
func TestSetupDeadlineDuringCatalogLookupStartsNoTurn(t *testing.T) {
	h := newHarness(t)
	h.svc.setupTimeout, h.svc.modelTimeout = 500*time.Millisecond, time.Minute
	h.reviewer.stallCatalog = true
	_, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
	// Without this the deadline could have ended an earlier setup step.
	if left := h.reviewer.catalogLeft; left <= 0 || left > h.svc.setupTimeout {
		t.Fatalf("catalog lookup had %v left, want it reached within the setup budget of %v", left, h.svc.setupTimeout)
	}
	if !errors.Is(err, ErrSetupTimeout) {
		t.Errorf("error = %v, want ErrSetupTimeout", err)
	}
	if n := len(h.reviewer.instructions); n != 0 {
		t.Errorf("%d turns started after the setup deadline, want none", n)
	}
}

// The catalog is advisory: a failure that leaves the connection usable may
// neither fail nor annotate a review.
func TestReviewSurvivesAnUnreadableCatalog(t *testing.T) {
	h := newHarness(t)
	h.reviewer.model = "gpt-6.1-sol"
	h.reviewer.catalogErr = errors.New("catalog unavailable")
	res, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", res.Warnings)
	}
}

func TestCatalogLookupIsBounded(t *testing.T) {
	h := newHarness(t)
	h.svc.setupTimeout, h.svc.modelTimeout = 3*time.Second, 50*time.Millisecond
	h.reviewer.stallCatalog = true
	if _, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1")); err != nil {
		t.Fatalf("a stalled catalog failed the review: %v", err)
	}
	// Compared with the deadline the lookup was given, not with elapsed
	// time, so a slow machine cannot decide the result.
	if left := h.reviewer.catalogLeft; left <= 0 || left > h.svc.modelTimeout {
		t.Errorf("catalog lookup had %v left, want its own bound of %v", left, h.svc.modelTimeout)
	}
}

func TestFailedTurnOnAnUnlistedModelNamesTheLikelyCause(t *testing.T) {
	failed := fmt.Errorf("%w: model is not supported", appserver.ErrTurnFailed)
	for _, tc := range []struct {
		name    string
		catalog []appserver.Model
		err     error
		want    bool
	}{
		{"unlisted", visible("gpt-6.1-sol"), failed, true},
		{"listed", visible("gpt-6.3-astra"), failed, false},
		{"listed but hidden", []appserver.Model{{Name: "gpt-6.3-astra", Hidden: true}}, failed, false},
		{"empty catalog proves nothing", nil, failed, false},
		{"not a turn failure", visible("gpt-6.1-sol"), appserver.ErrTurnInterrupted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.reviewer.model, h.reviewer.catalog, h.reviewer.reviewErr = "gpt-6.3-astra", tc.catalog, tc.err
			_, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1"))
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			if got := strings.Contains(err.Error(), "codex update"); got != tc.want {
				t.Errorf("hint present = %v, want %v: %v", got, tc.want, err)
			}
		})
	}
}

// Archiving the thread cannot change its model, so a mismatch must not
// carry the recovery hint that says to.
func TestModelMismatchOnResumeIsNotAThreadProblem(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "r1")); err != nil {
		t.Fatal(err)
	}
	h.reviewer.resumeErr = fmt.Errorf("%w: test", appserver.ErrModelMismatch)
	_, err := h.svc.Review(context.Background(), h.request(h.repo.commit("feature-2"), "r2"))
	if !errors.Is(err, appserver.ErrModelMismatch) || errors.Is(err, ErrThreadUnavailable) {
		t.Errorf("error = %v, want ErrModelMismatch without ErrThreadUnavailable", err)
	}
}

func TestReviewerArgs(t *testing.T) {
	unpinned := reviewerArgs("high", "")
	if want := []string{"app-server", "-c", `model_reasoning_effort="high"`}; !slices.Equal(unpinned, want) {
		t.Errorf("unpinned args = %q, want %q", unpinned, want)
	}
	pinned := reviewerArgs("high", "gpt-6.2-sol")
	if want := []string{"app-server", "-c", `model_reasoning_effort="high"`, "-c", `review_model="gpt-6.2-sol"`}; !slices.Equal(pinned, want) {
		t.Errorf("pinned args = %q, want %q", pinned, want)
	}
}

func TestModelAccepted(t *testing.T) {
	for _, ok := range []string{"gpt-6.2-sol", "gpt-6-sol", "o3", "openai/gpt-oss:120b"} {
		if !ModelAccepted(ok) {
			t.Errorf("ModelAccepted(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", " gpt-6.2-sol", "gpt 6", `gpt"`, "gpt\n", "-c", "é", strings.Repeat("a", 129)} {
		if ModelAccepted(bad) {
			t.Errorf("ModelAccepted(%q) = true, want false", bad)
		}
	}
}
