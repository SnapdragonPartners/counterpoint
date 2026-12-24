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
	cl := pinnedClient(t, "normal", "", "")
	got, err := cl.Models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{{Name: "fake-model"}, {Name: "fake-hidden", Hidden: true}, {Name: "fake-last"}}
	if !slices.Equal(got, want) {
		t.Errorf("Models = %+v, want %+v", got, want)
	}
}

func TestModelsFailures(t *testing.T) {
	cl := pinnedClient(t, "models-endless", "", "")
	if _, err := cl.Models(context.Background()); !errors.Is(err, ErrIncompatible) {
		t.Errorf("endless catalog error = %v, want ErrIncompatible", err)
	}
	cl = pinnedClient(t, "models-error", "", "")
	var refused *ServerError
	if _, err := cl.Models(context.Background()); !errors.As(err, &refused) {
		t.Errorf("refused catalog error = %v, want the server's error", err)
	}
}
