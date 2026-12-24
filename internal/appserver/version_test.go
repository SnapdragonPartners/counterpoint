package appserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/counterpoint/internal/appserver/apptest"
)

func TestMinimumCLIVersion(t *testing.T) {
	const rest = " (Mac OS 26.6.2; arm64) ghostty/1.3.1 (counterpoint; v0.3.0)"
	tests := []struct {
		userAgent string
		refused   bool
	}{
		{"counterpoint/0.162.1" + rest, true},
		{"counterpoint/0.168.9" + rest, true},
		{"counterpoint/0.169.0-alpha.2" + rest, true},
		{"counterpoint/0.169.0" + rest, false},
		{"counterpoint/0.169.1-alpha.2" + rest, false},
		{"counterpoint/0.180.0" + rest, false},
		{"counterpoint/1.0.0" + rest, false},
		{"counterpoint/0.169.0", false},
		// Not a release version: nothing is known, so nothing is refused.
		{"counterpoint/0.0.0" + rest, false},
		{"something else entirely", false},
		{"counterpoint/0.162" + rest, false},
	}
	for _, tt := range tests {
		t.Run(tt.userAgent, func(t *testing.T) {
			t.Setenv(apptest.ScenarioEnv, "normal")
			t.Setenv(apptest.UserAgentEnv, tt.userAgent)
			cl, err := Start(context.Background(), Options{
				Command: os.Args[0], Version: "test",
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if cl != nil {
				cl.Close()
			}
			if !tt.refused {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCLITooOld) {
				t.Fatalf("error = %v, want ErrCLITooOld", err)
			}
			if !strings.Contains(err.Error(), "0.169.0") || !strings.Contains(err.Error(), "codex update") {
				t.Errorf("error = %v, want the minimum and the remedy", err)
			}
		})
	}
}
