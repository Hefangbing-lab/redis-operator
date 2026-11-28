package controller

import (
	"bytes"
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	redisclient "github.com/example/redis-operator/pkg/redis"
)

// ExecProber reads the replication state by running a command inside the
// master Pod through the API server.
//
// The plain TCP prober uses the cluster DNS, which only resolves inside the
// cluster network. When the operator runs outside of the cluster -- the usual
// "dev.ps1 run" workflow -- this prober is the fallback: the API server is
// reachable from everywhere and forwards the command into the Pod.
type ExecProber struct {
	// Clientset talks to the API server.
	Clientset kubernetes.Interface
	// Config is the rest configuration used for the streaming connection.
	Config *rest.Config
	// Timeout limits a single exec.
	//
	// It is not optional: a stream into a Pod that is being deleted never
	// finishes and never fails, and one stuck reconcile would block the only
	// worker of the controller forever.
	Timeout time.Duration
}

// DefaultExecTimeout is used when ExecProber.Timeout is not set.
const DefaultExecTimeout = 15 * time.Second

// Replication runs "redis-cli info replication" inside the given Pod and
// returns the parsed reply.
//
// The websocket executor is tried first, the SPDY one second. kubectl switched
// to websocket by default in v1.30 and the SPDY handshake does not always make
// it through every proxy, so the order matters.
func (p *ExecProber) Replication(ctx context.Context, namespace, pod string) (map[string]string, error) {
	if p == nil || p.Clientset == nil || p.Config == nil {
		return nil, fmt.Errorf("the exec prober is not configured")
	}

	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultExecTimeout
	}

	// Hard deadline: a stream into a Pod that is terminating neither returns
	// nor fails, and a blocked reconcile would take the controller down.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := p.Clientset.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: redisContainerName,
			Command:   []string{"redis-cli", "-p", "6379", "info", "replication"},
			Stdout:    true,
			Stderr:    true,
			Stdin:     false,
			TTY:       false,
		}, scheme.ParameterCodec)

	var stdout, stderr bytes.Buffer
	options := remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}

	// 1) websocket, the same transport kubectl uses since v1.30
	wsExecutor, wsErr := remotecommand.NewWebSocketExecutor(p.Config, "GET", req.URL().String())
	if wsErr == nil {
		err := wsExecutor.StreamWithContext(ctx, options)
		if err == nil {
			return redisclient.ParseInfo(stdout.String()), nil
		}
		// The command may already have answered before the stream broke.
		if stdout.Len() > 0 {
			return redisclient.ParseInfo(stdout.String()), nil
		}
	}

	// 2) SPDY, the legacy transport
	spdyExecutor, spdyErr := remotecommand.NewSPDYExecutor(p.Config, "POST", req.URL())
	if spdyErr == nil {
		stdout.Reset()
		stderr.Reset()

		err := spdyExecutor.StreamWithContext(ctx, options)
		if err == nil {
			return redisclient.ParseInfo(stdout.String()), nil
		}
		if stdout.Len() > 0 {
			return redisclient.ParseInfo(stdout.String()), nil
		}
	}

	if wsErr != nil && spdyErr != nil {
		return nil, fmt.Errorf("neither the websocket (%v) nor the spdy (%v) executor could be created", wsErr, spdyErr)
	}

	return nil, fmt.Errorf("exec into %s/%s failed: %s", namespace, pod, stderr.String())
}
