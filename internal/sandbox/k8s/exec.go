package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/xavidop/kojo/internal/sandbox"
)

// ExecTarget names the container a command runs in.
type ExecTarget struct {
	Namespace string
	Pod       string
	Container string
}

// Executor runs a command in a container. The driver only reaches the pod
// exec subresource through it, so tests swap in a fake.
type Executor interface {
	// Exec waits for argv and returns its exit code. An error means the
	// command could not be run or ctx ended; a non-zero exit code is not an
	// error. A pod that does not exist yields an error wrapping
	// sandbox.ErrNotFound.
	Exec(ctx context.Context, target ExecTarget, argv []string, stdin io.Reader, stdout, stderr io.Writer) (exitCode int, err error)
}

// podExecutor runs commands through the pod exec subresource: WebSocket
// first, SPDY when the API server or a proxy in front of it refuses the
// upgrade.
type podExecutor struct {
	config *rest.Config
	client kubernetes.Interface
}

// NewPodExecutor returns the Executor that uses the pod exec subresource of
// the cluster config points at.
func NewPodExecutor(config *rest.Config, client kubernetes.Interface) Executor {
	return &podExecutor{config: config, client: client}
}

// Exec streams one command through the exec subresource and returns its exit
// code.
func (e *podExecutor) Exec(ctx context.Context, target ExecTarget, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	req := e.client.CoreV1().RESTClient().Post().
		Resource("pods").
		Namespace(target.Namespace).
		Name(target.Pod).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: target.Container,
			Command:   argv,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	ws, err := remotecommand.NewWebSocketExecutor(e.config, "GET", req.URL().String())
	if err != nil {
		return -1, fmt.Errorf("k8s: exec: %w", err)
	}
	spdy, err := remotecommand.NewSPDYExecutor(e.config, "POST", req.URL())
	if err != nil {
		return -1, fmt.Errorf("k8s: exec: %w", err)
	}
	executor, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return -1, fmt.Errorf("k8s: exec: %w", err)
	}

	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr})
	if err == nil {
		return 0, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return -1, ctxErr
	}
	var exit utilexec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		return exit.ExitStatus(), nil
	}
	if apierrors.IsNotFound(err) {
		return -1, fmt.Errorf("%w: pod %s/%s: %w", sandbox.ErrNotFound, target.Namespace, target.Pod, err)
	}
	return -1, fmt.Errorf("k8s: exec in pod %s/%s: %w", target.Namespace, target.Pod, err)
}

// execMarker is the environment variable that tags every process of one Exec.
const execMarker = "KOJO_EXEC_ID"

// execScript changes to the directory in $1 and replaces itself with the
// command that follows. 126 is the shell's "cannot execute".
const execScript = `cd "$1" || exit 126; shift; exec "$@"`

// killScript kills every process whose environment carries the marker value
// in $1. A pod exec that is cut off leaves its process running, so this is
// what makes a timeout final.
const killScript = `for p in /proc/[0-9]*; do
  if tr '\0' '\n' <"$p/environ" 2>/dev/null | grep -qx "` + execMarker + `=$1"; then
    kill -KILL "${p#/proc/}" 2>/dev/null
  fi
done
exit 0`

// copyInScript extracts the tar stream on stdin into the directory $1.
const copyInScript = `mkdir -p "$1" && tar -xf - -C "$1"`

// wrap builds the argv that runs argv in dir with env: `env` sets the
// variables, the shell changes directory and execs the command. The pod exec
// API has neither a working directory nor an environment of its own.
func wrap(dir string, env []string, argv []string) []string {
	out := append([]string{"env"}, env...)
	out = append(out, "sh", "-c", execScript, "kojo-exec", dir)
	return append(out, argv...)
}
