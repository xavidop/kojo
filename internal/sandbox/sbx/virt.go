package sbx

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// HardwareVirtualization reports why this host cannot run sbx's microVMs, or
// nil when it can. Linux needs a usable /dev/kvm (KVM turned on and the user
// in the kvm group); macOS needs Apple silicon. Windows is not checked: the
// Windows Hypervisor Platform has no cheap probe, so a missing one shows up
// when the first sandbox is created.
func HardwareVirtualization() error {
	switch runtime.GOOS {
	case "linux":
		f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("/dev/kvm is not usable (turn on KVM or nested virtualization, and add the user to the kvm group): %w", err)
		}
		return f.Close()
	case "darwin":
		if runtime.GOARCH != "arm64" {
			return errors.New("sbx runs on Apple silicon only")
		}
		return nil
	default:
		return nil
	}
}
