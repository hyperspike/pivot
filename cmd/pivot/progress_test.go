package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"hyperspike.io/pivot/internal/chart"
)

// Off a terminal, the board writes a line as each phase finishes, and the
// stopwatch records only the phases that succeed.
func TestBoardPlain(t *testing.T) {
	var out bytes.Buffer
	b := newBoard(&out, false)
	clock := time.Unix(0, 0)
	b.now = func() time.Time { return clock }
	b.start = clock
	go b.run()
	w := newStopwatch(zap.NewNop().Sugar())
	w.now, w.start, w.board = b.now, clock, b

	end := w.begin(chart.CertManager)
	clock = clock.Add(1500 * time.Millisecond)
	end(nil)
	if err := w.time("argo-cd", func() error {
		clock = clock.Add(time.Second)
		return errors.New("boom")
	}); err == nil {
		t.Fatal("time dropped the phase's error")
	}
	b.stop()

	got := out.String()
	for _, want := range []string{chart.CertManager, "1.5s", cross + " argo-cd", "done in 2.5s"} {
		if !strings.Contains(got, want) {
			t.Errorf("board output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b[J") {
		t.Errorf("redrew off a terminal:\n%q", got)
	}
	if len(w.phases) != 1 || w.phases[0].name != chart.CertManager {
		t.Errorf("phases = %v, want only cert-manager", w.phases)
	}
}

// With --progress, the log goes to the file, and only its warnings and
// errors to the board.
func TestProgressLogger(t *testing.T) {
	var out bytes.Buffer
	b := newBoard(&out, false)
	path := filepath.Join(t.TempDir(), "run.log")
	log, closeLog, err := progressLogger(path, b)
	if err != nil {
		t.Fatal(err)
	}
	log.Infow("applying", "kind", "Deployment")
	log.Warnw("chart pull failed", "chart", "argo-cd")
	closeLog()
	if strings.Contains(out.String(), "applying") || !strings.Contains(out.String(), "chart pull failed") {
		t.Errorf("board got:\n%s", out.String())
	}
	file := string(readFile(t, path))
	if !strings.Contains(file, "applying") || !strings.Contains(file, "chart pull failed") {
		t.Errorf("log file got:\n%s", file)
	}
}
