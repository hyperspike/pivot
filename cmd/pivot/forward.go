package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"go.uber.org/zap"
	"k8s.io/cli-runtime/pkg/genericiooptions"

	"hyperspike.io/pivot/internal/kubernetes"
	"hyperspike.io/pivot/internal/proxy"
)

// forgeConn is a port-forward to the forge's pod, made by forwardForge.
type forgeConn struct {
	// host is the forward's local end, localhost:<port>.
	host string
	// ca is the pivot CA, the only one client trusts.
	ca     []byte
	client *http.Client
}

// forwardForge forwards a local port to the forge's pod, without pivot
// proxy, and waits until the forge is healthy. Call stop when done with it.
func forwardForge(ctx context.Context, log *zap.SugaredLogger, k8s *kubernetes.K8s,
	kubeContext string) (conn *forgeConn, stop func(), err error) {
	ca, err := k8s.CA()
	if err != nil {
		return nil, nil, fmt.Errorf("reading the pivot CA: %w", err)
	}
	client, err := caClient(ca)
	if err != nil {
		return nil, nil, err
	}
	if _, err := k8s.FindForge(); err != nil {
		return nil, nil, fmt.Errorf("finding the forge: %w", err)
	}
	// ForwardPorts waits minutes for a pod that isn't Running; this
	// bounds that wait, and only that: the forward stops with the stop
	// channel.
	readyCtx, cancel := context.WithTimeout(ctx, forwardReadyTimeout)
	forwarder, err := proxy.NewForwarder(readyCtx, log, kubeContext)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	// Not client-go's "Forwarding from" and "Handling connection" lines,
	// which would land in the report.
	forwarder.IOStreams = &genericiooptions.IOStreams{Out: io.Discard, ErrOut: os.Stderr}
	forwardErr := make(chan error, 1)
	// Local port 0, which the forward picks itself, not 3000, which pivot
	// proxy may be holding.
	go func() { forwardErr <- forwarder.ForwardPorts(k8s.ForgePod(), k8s.Namespace(), ":3000") }()
	stop = func() {
		close(forwarder.StopChannel)
		cancel()
	}
	fail := func(err error) (*forgeConn, func(), error) {
		stop()
		return nil, nil, fmt.Errorf("forwarding a port to the forge: %w", err)
	}
	select {
	case err := <-forwardErr:
		if err == nil {
			err = errors.New("it ended before it was ready")
		}
		return fail(err)
	case <-forwarder.ReadyChannel:
	case <-readyCtx.Done():
		return fail(readyCtx.Err())
	}
	port, err := forwarder.LocalPort()
	if err != nil {
		return fail(err)
	}
	host := fmt.Sprintf("localhost:%d", port)
	if err := waitHealthy(client, "https://"+host+"/api/healthz"); err != nil {
		stop()
		return nil, nil, fmt.Errorf("the forge isn't healthy: %w", err)
	}
	return &forgeConn{host: host, ca: ca, client: client}, stop, nil
}
