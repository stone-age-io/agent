package agent

import (
	"log"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stone-age-io/agent/internal/health"
	"github.com/stone-age-io/agent/internal/tasks"
)

// An agent whose every collection fails has a MetricsCount of 0, which used to
// read as "nothing collected yet".
func TestCheckTaskMetrics(t *testing.T) {
	for _, tc := range []struct {
		ok, failed int64
		want       health.State
	}{
		{0, 0, health.StateSkipped},
		{0, 3, health.StateWarn},
		{2, 3, health.StateWarn},
		{2, 2, health.StateOK},
		{10, 0, health.StateOK},
	} {
		got := checkTaskMetrics(&tasks.TaskHealthMetrics{MetricsCount: tc.ok, MetricsFailures: tc.failed})
		if got.State != tc.want {
			t.Errorf("%d collected, %d failed: state = %q, want %q", tc.ok, tc.failed, got.State, tc.want)
		}
	}
}

// Whatever logging.level is, a log.Printf line reaches the agent's log.
func TestStandardLogReachesTheAgentLog(t *testing.T) {
	for _, level := range []zapcore.Level{zapcore.DebugLevel, zapcore.InfoLevel, zapcore.WarnLevel, zapcore.ErrorLevel} {
		core, logs := observer.New(level)
		restore, err := redirectStdLog(zap.New(core))
		if err != nil {
			t.Fatal(err)
		}
		log.Printf("edge: sync %q not syncing", "twin")
		restore()

		if got := logs.FilterMessage(`edge: sync "twin" not syncing`).Len(); got != 1 {
			t.Errorf("logging.level %s: %d lines reached the log, want 1", level, got)
		}
	}
}
