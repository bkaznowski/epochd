//go:build linux

package main

import (
	"context"
	"log/slog"

	"github.com/bkaznowski/epochd/pkg/diag"
)

// logDiagnostics logs what the agent's environment would stop it from doing, once, at
// startup, so that "injection fails" in a pod's logs comes with the reason next to it.
// Only the checks that read the system run: the agent starts nothing here. Problems are
// logged at their own level and everything else at debug, which LOG_LEVEL=debug shows.
// `faketimectl doctor` in the same container runs the live probes as well.
func logDiagnostics(log *slog.Logger) {
	for _, c := range diag.Run(diag.Options{NoProbe: true}).Checks {
		level := slog.LevelDebug
		switch c.Status {
		case diag.Warn:
			level = slog.LevelWarn
		case diag.Fail:
			level = slog.LevelError
		}
		attrs := []any{"check", c.Name, "status", string(c.Status), "detail", c.Detail}
		if c.Hint != "" && level != slog.LevelDebug {
			attrs = append(attrs, "hint", c.Hint)
		}
		log.Log(context.Background(), level, "diagnostic", attrs...)
	}
}
