package docker

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

// resourceFlags turns a spec's resources into docker run flags. Quantities
// use the Kubernetes syntax the rest of kojo uses ("500m", "8Gi"). Disk is
// not enforced: Docker's default storage has no per-volume quota.
func resourceFlags(r sandbox.Resources) ([]string, error) {
	var flags []string
	if r.CPU != "" {
		cores, err := parseCPU(r.CPU)
		if err != nil {
			return nil, fmt.Errorf("docker: resources.cpu: %w", err)
		}
		flags = append(flags, "--cpus", strconv.FormatFloat(cores, 'f', 3, 64))
	}
	if r.Memory != "" {
		bytes, err := parseBytes(r.Memory)
		if err != nil {
			return nil, fmt.Errorf("docker: resources.memory: %w", err)
		}
		// No swap on top: memory-swap equal to memory disables it.
		flags = append(flags, "--memory", strconv.FormatInt(bytes, 10), "--memory-swap", strconv.FormatInt(bytes, 10))
	}
	return flags, nil
}

// parseCPU reads a CPU quantity: cores ("2", "0.5") or millicores ("500m").
func parseCPU(s string) (float64, error) {
	s = strings.TrimSpace(s)
	scale := 1.0
	if rest, ok := strings.CutSuffix(s, "m"); ok {
		s, scale = rest, 0.001
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid CPU quantity %q", s)
	}
	return v * scale, nil
}

// byteSuffixes are the Kubernetes memory suffixes, longest first.
var byteSuffixes = []struct {
	suffix string
	factor float64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
	{"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12},
}

// parseBytes reads a memory quantity: bytes, or a number with a binary
// (Ki, Mi, Gi, Ti) or decimal (k, M, G, T) suffix.
func parseBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	factor := 1.0
	for _, u := range byteSuffixes {
		if rest, ok := strings.CutSuffix(s, u.suffix); ok {
			s, factor = rest, u.factor
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid memory quantity %q", s)
	}
	bytes := int64(v * factor)
	// Docker refuses less than 6 MiB.
	if bytes < 6<<20 {
		return 0, fmt.Errorf("memory quantity %q is below Docker's 6Mi minimum", s)
	}
	return bytes, nil
}
