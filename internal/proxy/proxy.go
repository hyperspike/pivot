package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"go.uber.org/zap"
	"hyperspike.io/pivot/internal/kubernetes"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/client-go/kubernetes/scheme"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	// @TODO: Remove this when port forwarding over websockets is implemented.
	// nolint:staticcheck
	"k8s.io/apimachinery/pkg/util/httpstream"
)

type Forwarder struct {
	ctx          context.Context
	Client       *restclient.RESTClient
	Config       *restclient.Config
	Ports        []string
	StopChannel  chan struct{}
	ReadyChannel chan struct{}
	*genericiooptions.IOStreams
	log *zap.SugaredLogger
	// fw is set before ForwardPorts listens, so it's there once
	// ReadyChannel is closed.
	fw *portforward.PortForwarder
}

// LocalPort returns the local port the forward listens on, once
// ReadyChannel is closed: the one asked for, or the one picked for a
// local port of 0.
func (f *Forwarder) LocalPort() (uint16, error) {
	if f.fw == nil {
		return 0, errors.New("not forwarding")
	}
	ports, err := f.fw.GetPorts()
	if err != nil {
		return 0, err
	}
	if len(ports) == 0 {
		return 0, errors.New("no port forwarded")
	}
	return ports[0].Local, nil
}

// wait sleeps for d, or until f's context is done.
func (f *Forwarder) wait(d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-f.ctx.Done():
		return f.ctx.Err()
	}
}

func (f *Forwarder) createDialer(url *url.URL) (httpstream.Dialer, error) {
	transport, upgrader, err := spdy.RoundTripperFor(f.Config)
	if err != nil {
		f.log.Errorw("Failed to create round tripper", "error", err)
		return nil, err
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, "POST", url)
	/*
		if !cmdutil.PortForwardWebsockets.IsDisabled() {
			tunnelingDialer, err := portforward.NewSPDYOverWebsocketDialer(url, f.Config)
			if err != nil {
				return nil, err
			}
			// First attempt tunneling (websocket) dialer, then fallback to spdy dialer.
			dialer = portforward.NewFallbackDialer(tunnelingDialer, dialer, func(err error) bool {
				return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
			})
		}
	*/
	return dialer, nil
}

func NewForwarder(ctx context.Context, log *zap.SugaredLogger, kubeContext string) (*Forwarder, error) {
	if ctx == nil {
		ctx = context.TODO()
	}
	log = log.Named("proxy").With("context", kubeContext)
	f := &Forwarder{
		ctx:          ctx,
		IOStreams:    &genericiooptions.IOStreams{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr},
		StopChannel:  make(chan struct{}, 1),
		ReadyChannel: make(chan struct{}),
		log:          log,
	}
	kubernetes.KubeContext = kubeContext
	rest, err := kubernetes.GetKubeConfig()
	if err != nil {
		f.log.Errorw("Failed to get kubeconfig", "error", err)
		return nil, err
	}
	rest.GroupVersion = &schema.GroupVersion{Group: "api", Version: "v1"}
	rest.NegotiatedSerializer = serializer.WithoutConversionCodecFactory{CodecFactory: scheme.Codecs}
	f.Config = rest
	f.Client, err = restclient.RESTClientFor(f.Config)
	if err != nil {
		f.log.Errorw("Failed to create REST client", "error", err)
		return nil, err
	}
	return f, nil
}

// ForwardPorts forwards port, by default 3000, to the pod name in namespace,
// once it's running. For the forge, name is K8s.ForgePod.
func (f *Forwarder) ForwardPorts(name, namespace, port string) error {
	if name == "" {
		return errors.New("no pod to forward a port to")
	}
	if namespace == "" {
		namespace = kubernetes.DefaultNamespace
	}
	if port == "" {
		port = "3000"
	}
	// GET /api/v1/namespaces/<namespace>/pods/<name>
	req := f.Client.Get().
		Resource("pods").
		Namespace(namespace).
		Name(name)
	tries := 0
	for {
		resp := req.Do(f.ctx)
		if resp.Error() != nil {
			tries = tries + 1
			if err := f.wait(5 * time.Second); err != nil {
				return fmt.Errorf("getting pod %s/%s: %w", namespace, name, err)
			}
			if tries > 60 {
				f.log.Errorw("Failed to get pod", "error", resp.Error())
				return resp.Error()
			}
			continue
		}
		pod := &corev1.Pod{}
		if err := resp.Into(pod); err != nil {
			f.log.Errorw("Failed to get pod", "error", err)
			return err
		}
		if pod.Status.Phase == corev1.PodRunning {
			break
		}
		tries = tries + 1
		if err := f.wait(5 * time.Second); err != nil {
			return fmt.Errorf("pod %s/%s is %s, not Running: %w", namespace, name, pod.Status.Phase, err)
		}
		if tries > 60 {
			f.log.Errorw("Pod not running", "pod", pod)
			return fmt.Errorf("pod %s/%s is %s, not Running", namespace, name, pod.Status.Phase)
		}
	}
	// POST /api/v1/namespaces/<namespace>/pods/<name>/portforward
	req = f.Client.Post().
		Resource("pods").
		Namespace(namespace).
		Name(name).
		SubResource("portforward")
	dialer, err := f.createDialer(req.URL())
	if err != nil {
		f.log.Errorw("Failed to create dialer", "error", err)
		return err
	}
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{port}, f.StopChannel, f.ReadyChannel, f.Out, f.ErrOut)
	if err != nil {
		f.log.Errorw("Failed to create port forwarder", "error", err)
		return err
	}
	f.fw = fw
	return fw.ForwardPorts()
}
