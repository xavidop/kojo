package docker

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/xavidop/kojo/internal/sandbox"
)

// request is a sandbox's CPU and memory, parsed. Zero means no limit.
type request struct {
	cpus   float64 // cores
	memory int64   // bytes
}

// parseRequest reads a spec's resources. Quantities use the Kubernetes syntax
// the rest of kojo uses ("500m", "8Gi"). Disk is not enforced: Docker's
// default storage has no per-volume quota.
func parseRequest(r sandbox.Resources) (request, error) {
	var req request
	if r.CPU != "" {
		cores, err := parseCPU(r.CPU)
		if err != nil {
			return request{}, fmt.Errorf("docker: resources.cpu: %w", err)
		}
		req.cpus = cores
	}
	if r.Memory != "" {
		bytes, err := parseBytes(r.Memory)
		if err != nil {
			return request{}, fmt.Errorf("docker: resources.memory: %w", err)
		}
		req.memory = bytes
	}
	return req, nil
}

// empty reports whether the request asks for neither CPU nor memory.
func (r request) empty() bool { return r.cpus == 0 && r.memory == 0 }

// flags turns a request into docker run flags.
func (r request) flags() []string {
	var flags []string
	if r.cpus > 0 {
		flags = append(flags, "--cpus", strconv.FormatFloat(r.cpus, 'f', 3, 64))
	}
	if r.memory > 0 {
		m := strconv.FormatInt(r.memory, 10)
		// No swap on top: memory-swap equal to memory disables it.
		flags = append(flags, "--memory", m, "--memory-swap", m)
	}
	return flags
}

// capacity is what the Docker daemon has.
type capacity struct {
	cpus   int   // NCPU
	memory int64 // MemTotal, bytes
}

// fit lowers a request to what the daemon has. Docker refuses --cpus above
// its CPU count ("range of CPUs is from 0.01 to 4.00, as there are only 4
// CPUs available"), and a memory limit above its memory bounds nothing.
// lowered describes each quantity it lowered, for the log.
func (r request) fit(c capacity) (request, []string) {
	var lowered []string
	if c.cpus > 0 && r.cpus > float64(c.cpus) {
		lowered = append(lowered, fmt.Sprintf("cpu %s -> %d (the Docker daemon has %d CPUs)", formatCPU(r.cpus), c.cpus, c.cpus))
		r.cpus = float64(c.cpus)
	}
	if c.memory > 0 && r.memory > c.memory {
		lowered = append(lowered, fmt.Sprintf("memory %s -> %s (the Docker daemon has %s)", formatBytes(r.memory), formatBytes(c.memory), formatBytes(c.memory)))
		r.memory = c.memory
	}
	return r, lowered
}

func formatCPU(cores float64) string { return strconv.FormatFloat(cores, 'f', -1, 64) }

// formatBytes writes a byte count in mebibytes or gibibytes, for the log.
func formatBytes(b int64) string {
	if b >= 1<<30 {
		return strconv.FormatFloat(float64(b)/(1<<30), 'f', 1, 64) + "Gi"
	}
	return strconv.FormatInt(b>>20, 10) + "Mi"
}

// daemonCapacity reads the daemon's CPUs and memory with docker info, once:
// they change only when the daemon is reconfigured, which restarts it.
func (d *Driver) daemonCapacity(ctx context.Context) (capacity, error) {
	d.capMu.Lock()
	defer d.capMu.Unlock()
	if d.capacity != nil {
		return *d.capacity, nil
	}
	out, err := d.cli.run(ctx, "info", "--format", "{{.NCPU}} {{.MemTotal}}")
	if err != nil {
		return capacity{}, fmt.Errorf("docker: read the daemon's CPUs and memory: %w", err)
	}
	c, err := parseCapacity(out)
	if err != nil {
		return capacity{}, err
	}
	d.capacity = &c
	return c, nil
}

// parseCapacity reads the output of docker info --format '{{.NCPU}}
// {{.MemTotal}}'.
func parseCapacity(out string) (capacity, error) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return capacity{}, fmt.Errorf("docker: unexpected docker info output %q", out)
	}
	cpus, err := strconv.Atoi(fields[0])
	if err != nil || cpus <= 0 {
		return capacity{}, fmt.Errorf("docker: unexpected CPU count %q from docker info", fields[0])
	}
	memory, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || memory <= 0 {
		return capacity{}, fmt.Errorf("docker: unexpected memory %q from docker info", fields[1])
	}
	return capacity{cpus: cpus, memory: memory}, nil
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
