package k8s

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/xavidop/kojo/internal/sandbox"
)

// isolationOf maps a RuntimeClass handler to an isolation level: the Kata
// handlers (kata, kata-qemu, kata-clh, kata-fc, ...) are microVMs, runsc and
// gvisor are gVisor, and everything else is a container on the node's kernel.
func isolationOf(handler string) sandbox.Isolation {
	h := strings.ToLower(handler)
	switch {
	case strings.HasPrefix(h, "kata"):
		return sandbox.IsolationMicroVM
	case h == "runsc" || strings.Contains(h, "gvisor"):
		return sandbox.IsolationGVisor
	default:
		return sandbox.IsolationContainer
	}
}

// errInsecureRuntime is why a sandbox may not run in a plain container. The
// cluster as configured is not a usable backend, hence ErrUnavailable.
var errInsecureRuntime = fmt.Errorf("%w: k8s: refusing to run sandboxes in plain containers", sandbox.ErrUnavailable)

// isolation reads the configured RuntimeClass and returns how it isolates. A
// plain container runtime is an error unless the driver runs in dev mode and
// the RuntimeClass is labelled kojo.dev/insecure-dev=true; the isolation level
// is returned either way, so Health can report it.
func (d *Driver) isolation(ctx context.Context) (sandbox.Isolation, error) {
	if d.runtimeClass == "" {
		return sandbox.IsolationContainer, fmt.Errorf("%w: no RuntimeClass is configured (set sandbox.k8s.runtime_class to a Kata or gVisor RuntimeClass)", errInsecureRuntime)
	}
	rc, err := d.kube.NodeV1().RuntimeClasses().Get(ctx, d.runtimeClass, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: RuntimeClass %q does not exist in the cluster", sandbox.ErrUnavailable, d.runtimeClass)
	}
	if err != nil {
		return "", fmt.Errorf("%w: read RuntimeClass %q: %w", sandbox.ErrUnavailable, d.runtimeClass, err)
	}
	iso := isolationOf(rc.Handler)
	if iso != sandbox.IsolationContainer {
		return iso, nil
	}
	switch {
	case !d.dev:
		return iso, fmt.Errorf("%w: RuntimeClass %q (handler %q) shares the node's kernel; use Kata or gVisor", errInsecureRuntime, rc.Name, rc.Handler)
	case rc.Labels[LabelInsecureDev] != "true":
		return iso, fmt.Errorf("%w: RuntimeClass %q (handler %q) is not labelled %s=true", errInsecureRuntime, rc.Name, rc.Handler, LabelInsecureDev)
	}
	return iso, nil
}

// checkDocker refuses a session that needs its own Docker daemon on anything
// but a microVM: gVisor cannot run one, and a privileged container on the
// node's kernel is no sandbox. The error wraps sandbox.ErrUnavailable: handing
// out a sandbox without Docker would only fail later and less clearly.
func checkDocker(iso sandbox.Isolation, runtimeClass string) error {
	switch iso {
	case sandbox.IsolationMicroVM:
		return nil
	case sandbox.IsolationGVisor:
		return fmt.Errorf("%w: k8s: the skill needs its own Docker daemon, which gVisor (RuntimeClass %q) cannot run; use a Kata RuntimeClass or set needs_docker: false", sandbox.ErrUnavailable, runtimeClass)
	default:
		return fmt.Errorf("%w: k8s: the skill needs its own Docker daemon, which takes a Kata RuntimeClass (%q is a plain container runtime)", sandbox.ErrUnavailable, runtimeClass)
	}
}
