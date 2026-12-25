package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/term"
)

// board shows pivot run's phases as they start and finish, for --progress:
// on a terminal one line each, redrawn in place, with how long it has been
// running; otherwise a line as each finishes. The log goes to a file, and
// only its errors and warnings to the board, above the phases.
type board struct {
	out   io.Writer
	tty   bool
	now   func() time.Time
	start time.Time

	mu    sync.Mutex
	rows  []*row
	drawn int
	frame int
	done  chan struct{}
	quit  chan struct{}
}

// row is one phase on the board.
type row struct {
	name   string
	began  time.Time
	took   time.Duration
	done   bool
	failed bool
}

// newBoard returns a board writing to out, a terminal if tty.
func newBoard(out io.Writer, tty bool) *board {
	return &board{out: out, tty: tty, now: time.Now, start: time.Now(),
		done: make(chan struct{}), quit: make(chan struct{})}
}

// run redraws the board until stop, on a terminal.
func (b *board) run() {
	defer close(b.done)
	if !b.tty {
		<-b.quit
		return
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-b.quit:
			return
		case <-t.C:
			b.mu.Lock()
			b.frame++
			b.redraw()
			b.mu.Unlock()
		}
	}
}

// stop stops redrawing, and writes the board a last time with the total.
func (b *board) stop() {
	close(b.quit)
	<-b.done
	b.mu.Lock()
	defer b.mu.Unlock()
	b.redraw()
	b.drawn = 0
	_, _ = fmt.Fprintf(b.out, "%s pivot run done in %s\n", tick, b.now().Sub(b.start).Round(100*time.Millisecond))
}

// begin shows the phase name as running.
func (b *board) begin(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rows = append(b.rows, &row{name: name, began: b.now()})
	b.redraw()
}

// end shows the phase name as done, or failed if err isn't nil.
func (b *board) end(name string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.rows {
		if r.name == name && !r.done {
			r.done, r.failed, r.took = true, err != nil, b.now().Sub(r.began)
			if !b.tty {
				_, _ = fmt.Fprintln(b.out, b.line(r))
			}
			break
		}
	}
	b.redraw()
}

// Write writes p above the board: the log's warnings and errors.
func (b *board) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clear()
	n, err := b.out.Write(p)
	b.redraw()
	return n, err
}

// Sync is for zapcore.WriteSyncer.
func (b *board) Sync() error { return nil }

const (
	tick  = "\x1b[32m✔\x1b[0m"
	cross = "\x1b[31m✘\x1b[0m"
)

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// line is r as the board shows it.
func (b *board) line(r *row) string {
	switch {
	case r.failed:
		return fmt.Sprintf("  %s %-28s %8s", cross, r.name, r.took.Round(100*time.Millisecond))
	case r.done:
		return fmt.Sprintf("  %s %-28s %8s", tick, r.name, r.took.Round(100*time.Millisecond))
	}
	return fmt.Sprintf("  \x1b[33m%s\x1b[0m %-28s %7.0fs", spinner[b.frame%len(spinner)], r.name,
		b.now().Sub(r.began).Seconds())
}

// clear erases the board drawn last, on a terminal. b.mu is held.
func (b *board) clear() {
	if b.tty && b.drawn > 0 {
		_, _ = fmt.Fprintf(b.out, "\x1b[%dA\x1b[J", b.drawn)
		b.drawn = 0
	}
}

// redraw draws the board again, on a terminal. b.mu is held.
func (b *board) redraw() {
	if !b.tty {
		return
	}
	b.clear()
	var s strings.Builder
	fmt.Fprintf(&s, "\x1b[1mpivot run\x1b[0m %s\n", b.now().Sub(b.start).Round(time.Second))
	for _, r := range b.rows {
		s.WriteString(b.line(r))
		s.WriteByte('\n')
	}
	_, _ = io.WriteString(b.out, s.String())
	b.drawn = len(b.rows) + 1
}

// progressLogger returns a logger that writes everything to the file at
// path, and its warnings and errors to b, and a func that closes the file.
// It appends: the log of a run that failed is what tells why.
func progressLogger(path string, b *board) (*zap.SugaredLogger, func(), error) {
	f, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	file := zapcore.NewCore(zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()),
		zapcore.AddSync(f), zapcore.DebugLevel)
	termConfig := zap.NewDevelopmentEncoderConfig()
	termConfig.EncodeLevel = zapcore.CapitalColorLevelEncoder
	termConfig.TimeKey, termConfig.CallerKey, termConfig.StacktraceKey = "", "", ""
	terminal := zapcore.NewCore(zapcore.NewConsoleEncoder(termConfig), b, zapcore.WarnLevel)
	log := zap.New(zapcore.NewTee(file, terminal), zap.AddCaller())
	return log.Sugar(), func() { _ = log.Sync(); _ = f.Close() }, nil
}

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd())) //nolint:gosec // a file descriptor fits in an int
}
