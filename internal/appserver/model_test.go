package appserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/counterpoint/internal/appserver/apptest"
)

func pinnedClient(t *testing.T, scenario, statePath, model string) *Client {
	t.Helper()
	t.Setenv(apptest.ScenarioEnv, scenario)
	t.Setenv(apptest.StateEnv, statePath)
	cl, err := Start(context.Background(), Options{
		Command: os.Args[0], Model: model, Version: "test",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("Start(%s): %v", scenario, err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// A resumed thread keeps its stored model unless the request names one, so
// the pin must be sent on resume as well as on start.
func TestPinnedModelIsRequestedOnStartAndResume(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "threads")
	first := pinnedClient(t, "normal", statePath, "")
	stored, err := first.StartThread(context.Background(), "/work/tree", Sandbox{})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Provider != "fake" {
		t.Errorf("provider = %q, want the reported one", stored.Provider)
	}
	if stored.Model != "fake-model" {
		t.Fatalf("unpinned thread model = %q, want the server's choice", stored.Model)
	}
	first.Close()

	cl := pinnedClient(t, "normal", statePath, "gpt-6.2-sol")
	resumed, err := cl.ResumeThread(context.Background(), stored.ID, "/work/tree", Sandbox{})
	if err != nil {
		t.Fatalf("ResumeThread: %v", err)
	}
	started, err := cl.StartThread(context.Background(), "/work/tree", Sandbox{})
	if err != nil {
		t.Fatalf("StartThread: %v", err)
	}
	if resumed.Model != "gpt-6.2-sol" || started.Model != "gpt-6.2-sol" {
		t.Errorf("models = %q resumed, %q started, want the pinned model", resumed.Model, started.Model)
	}
	events, err := os.ReadFile(statePath + ".events")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, line := range strings.Split(string(events), "\n") {
		if m, ok := strings.CutPrefix(line, "model:"); ok {
			sent = append(sent, m)
		}
	}
	if want := []string{"", "gpt-6.2-sol", "gpt-6.2-sol"}; !slices.Equal(sent, want) {
		t.Errorf("model parameters sent = %q, want %q", sent, want)
	}
}

func TestThreadOnAnotherModelIsRefused(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "threads")
	first := pinnedClient(t, "normal", statePath, "")
	stored, err := first.StartThread(context.Background(), "/work/tree", Sandbox{})
	if err != nil {
		t.Fatal(err)
	}
	first.Close()

	cl := pinnedClient(t, "ignore-model", statePath, "gpt-6.2-sol")
	if _, err := cl.StartThread(context.Background(), "/work/tree", Sandbox{}); !errors.Is(err, ErrModelMismatch) {
		t.Errorf("StartThread error = %v, want ErrModelMismatch", err)
	}
	if _, err := cl.ResumeThread(context.Background(), stored.ID, "/work/tree", Sandbox{}); !errors.Is(err, ErrModelMismatch) {
		t.Errorf("ResumeThread error = %v, want ErrModelMismatch", err)
	}
}

func TestModelsReadsEveryPage(t *testing.T) {
	// An empty cursor continues the catalog: only null or an absent one ends it.
	for _, scenario := range []string{"normal", "models-empty-cursor"} {
		t.Run(scenario, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "threads")
			cl := pinnedClient(t, scenario, statePath, "")
			got, err := cl.Models(context.Background(), "acme")
			if err != nil {
				t.Fatal(err)
			}
			want := []Model{{Name: "fake-model"}, {Name: "fake-hidden", Hidden: true}, {Name: "fake-last"}}
			if !slices.Equal(got, want) {
				t.Errorf("Models = %+v, want %+v", got, want)
			}
			// Every page has to come from the thread's provider.
			if events, _ := os.ReadFile(statePath + ".events"); strings.Count(string(events), "catalog:acme\n") != 2 {
				t.Errorf("provider not sent for both pages:\n%s", events)
			}
		})
	}
}

func TestModelsFailures(t *testing.T) {
	cl := pinnedClient(t, "models-endless", "", "")
	if _, err := cl.Models(context.Background(), ""); !errors.Is(err, ErrIncompatible) {
		t.Errorf("endless catalog error = %v, want ErrIncompatible", err)
	}
	// The first page is good; the second lacks its entries or their fields.
	for _, scenario := range []string{"models-partial", "models-unnamed", "models-no-hidden"} {
		cl = pinnedClient(t, scenario, "", "")
		if got, err := cl.Models(context.Background(), ""); !errors.Is(err, ErrIncompatible) {
			t.Errorf("%s = %v, %v, want ErrIncompatible", scenario, got, err)
		}
	}
	// A build of unknown version may answer for another provider.
	t.Setenv(apptest.UserAgentEnv, "counterpoint/0.0.0 (fake)")
	cl = pinnedClient(t, "normal", "", "")
	if got, err := cl.Models(context.Background(), ""); !errors.Is(err, ErrIncompatible) {
		t.Errorf("catalog of an unknown version = %v, %v, want ErrIncompatible", got, err)
	}
	t.Setenv(apptest.UserAgentEnv, "")
	cl = pinnedClient(t, "models-error", "", "")
	var refused *ServerError
	if _, err := cl.Models(context.Background(), ""); !errors.As(err, &refused) {
		t.Errorf("refused catalog error = %v, want the server's error", err)
	}
}

func TestConfiguredReviewModel(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "threads")
	t.Setenv(apptest.ScenarioEnv, "normal")
	t.Setenv(apptest.StateEnv, statePath)
	read := func(args ...string) (string, error) {
		cl, err := Start(context.Background(), Options{
			Command: os.Args[0], Args: append(DefaultArgs(), args...), Version: "test",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		return cl.ConfiguredReviewModel(context.Background(), "/work/tree")
	}
	if got, err := read(); got != "" || err != nil {
		t.Errorf("unset review_model = %q, %v, want empty", got, err)
	}
	if got, err := read("-c", `review_model="gpt-6.2-sol"`); got != "gpt-6.2-sol" || err != nil {
		t.Errorf("review_model = %q, %v, want gpt-6.2-sol", got, err)
	}
	// Project configuration depends on the directory.
	if events, _ := os.ReadFile(statePath + ".events"); !strings.Contains(string(events), "config-cwd:/work/tree\n") {
		t.Errorf("cwd not sent:\n%s", events)
	}
	t.Setenv(apptest.ScenarioEnv, "config-shape")
	if _, err := read(); !errors.Is(err, ErrIncompatible) {
		t.Errorf("missing config error = %v, want ErrIncompatible", err)
	}
}
