package proxy

import (
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	// nolint:staticcheck
	"k8s.io/apimachinery/pkg/util/httpstream"
)

type failingDialer struct{ calls int }

func (d *failingDialer) Dial(...string) (httpstream.Connection, string, error) {
	d.calls++
	return nil, "", errors.New("no pod")
}

// A forward that never came up is an error at once, not reconnected.
func TestForwardNeverReady(t *testing.T) {
	f := &Forwarder{
		IOStreams:    &genericiooptions.IOStreams{},
		StopChannel:  make(chan struct{}),
		ReadyChannel: make(chan struct{}),
		log:          zap.NewNop().Sugar(),
	}
	d := &failingDialer{}
	start := time.Now()
	if err := f.forward(d, "0:3000"); err == nil {
		t.Fatal("no error")
	}
	if d.calls != 1 || time.Since(start) >= reconnectDelay {
		t.Errorf("dialed %d times in %s; want once, without waiting", d.calls, time.Since(start))
	}
}
