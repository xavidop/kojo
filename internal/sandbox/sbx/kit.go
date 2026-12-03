package sbx

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/xavidop/kojo/internal/sandbox"
)

// Images used when a skill's kit names none. They are Docker's shell
// templates: a development environment with the `agent` user sbx expects, the
// second one with Docker Engine.
const (
	DefaultImage       = "docker.io/sbx/shell-image:latest"
	DefaultDockerImage = "docker.io/sbx/shell-docker-image:latest"
)

// Capability types of the v3 kit format the generated kits use.
const (
	capSBX           = "com.docker.sandbox/sbx@1"
	capLongRunning   = "com.docker.sandbox/long-running@1"
	capResources     = "com.docker.sandbox/resources@1"
	capDockerd       = "com.docker.sandbox/dockerd@1"
	capPrivileged    = "com.docker.sandbox/privileged@1"
	capNetworkPolicy = "com.docker.sandbox/network-policy@1"
	capCredential    = "com.docker.sandbox/credential@1"
)

// Kit is the v3 workload kit generated for one skill: a descriptor and the
// Dockerfile sbx builds it from. It holds names and hosts only, never a
// secret.
type Kit struct {
	// Name is the directory name and the stem of both files. It ends in a
	// hash of the content, so a kit directory is never rewritten with
	// different content while a sandbox is being built from it.
	Name string
	// Descriptor is <Name>.yaml.
	Descriptor []byte
	// Dockerfile is <Name>.dockerfile.
	Dockerfile []byte
	// Allow is the runtime egress allowlist the descriptor declares: the
	// policy's hosts plus every credential host.
	Allow []string
	// Services are the credential routes the descriptor declares.
	Services []Service
}

// Service is one credential@1 entry: the header sbx's proxy sets on requests
// to one host. sbx keys the stored secret on Name.
type Service struct {
	// Name is the sbx service identifier, kojo-<credential>-<host>.
	Name string `json:"name"`
	// Credential is the kōjō credential name the route belongs to.
	Credential string `json:"credential"`
	Host       string `json:"host"`
	Header     string `json:"header"`
}

// descriptor is the subset of the v3 kit descriptor kōjō writes.
type descriptor struct {
	SchemaVersion string       `yaml:"schemaVersion"`
	Kind          string       `yaml:"kind"`
	DisplayName   string       `yaml:"displayName"`
	Description   string       `yaml:"description"`
	Capabilities  []capability `yaml:"capabilities"`
}

type capability struct {
	Type        string `yaml:"type"`
	Optional    bool   `yaml:"optional,omitempty"`
	Description string `yaml:"description,omitempty"`
	Config      any    `yaml:"config,omitempty"`
}

type resourcesConfig struct {
	CPU    int    `yaml:"cpu,omitempty"`
	Memory string `yaml:"memory,omitempty"`
}

type networkPolicyConfig struct {
	Runtime networkPhase `yaml:"runtime"`
}

type networkPhase struct {
	Allow []string `yaml:"allow"`
}

type credentialConfig struct {
	Service string       `yaml:"service"`
	Phase   string       `yaml:"phase"`
	APIKey  apiKeyConfig `yaml:"apiKey"`
}

type apiKeyConfig struct {
	ProxyManaged bool         `yaml:"proxyManaged"`
	Inject       []injectRule `yaml:"inject"`
}

type injectRule struct {
	Domain string `yaml:"domain"`
	Header string `yaml:"header"`
	Format string `yaml:"format"`
}

// GenerateKit builds the kit for spec. creds are the resolved credentials of
// spec.Policy: only their names, hosts and header names are used. Each
// credential and host becomes one sbx service whose stored secret is the full
// header value, so the kit works for Bearer, Basic and bare API keys alike.
func GenerateKit(spec sandbox.SandboxSpec, creds []sandbox.HostCredential) (Kit, error) {
	skill := slug(spec.Skill)
	if skill == "" {
		skill = "default"
	}
	workspace, err := workspacePath(spec)
	if err != nil {
		return Kit{}, err
	}
	image := spec.Image
	if image == "" {
		image = DefaultImage
		if spec.NeedsDocker {
			image = DefaultDockerImage
		}
	}
	if strings.ContainsAny(image, " \t\r\n") {
		return Kit{}, fmt.Errorf("sbx: invalid image %q", image)
	}

	services, err := kitServices(creds)
	if err != nil {
		return Kit{}, err
	}
	allow, err := kitAllow(spec.Policy.EgressAllow, services)
	if err != nil {
		return Kit{}, err
	}

	caps := []capability{
		{Type: capSBX},
		// kōjō runs many commands in one sandbox and expects what one
		// started (a compose stack, a dev server) to be there for the next.
		{Type: capLongRunning, Description: "Keeps background processes alive between kojo commands"},
	}
	res, err := kitResources(spec.Resources)
	if err != nil {
		return Kit{}, err
	}
	if res != (resourcesConfig{}) {
		caps = append(caps, capability{Type: capResources, Config: res})
	}
	if spec.NeedsDocker {
		caps = append(caps,
			capability{Type: capDockerd, Optional: true, Description: "Builds and runs containers with the in-sandbox engine"},
			capability{Type: capPrivileged, Description: "Runs the in-sandbox Docker engine on sbx releases without dockerd@1"},
		)
	}
	if len(allow) > 0 {
		caps = append(caps, capability{Type: capNetworkPolicy, Config: networkPolicyConfig{Runtime: networkPhase{Allow: allow}}})
	}
	for _, s := range services {
		caps = append(caps, capability{
			Type:        capCredential,
			Description: fmt.Sprintf("kojo credential %q on %s", s.Credential, s.Host),
			Config: credentialConfig{
				Service: s.Name,
				Phase:   "runtime",
				APIKey: apiKeyConfig{
					ProxyManaged: true,
					// No env name: the route is inject-only, so sbx puts
					// nothing about it in the sandbox. "%s" makes the
					// stored secret the whole header value.
					Inject: []injectRule{{Domain: s.Host, Header: s.Header, Format: "%s"}},
				},
			},
		})
	}

	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(descriptor{
		SchemaVersion: "3",
		Kind:          "workload",
		DisplayName:   "kojo " + skill,
		Description:   fmt.Sprintf("Sandbox of the kojo skill %q.", skill),
		Capabilities:  caps,
	}); err != nil {
		return Kit{}, fmt.Errorf("sbx: encode kit: %w", err)
	}
	if err := enc.Close(); err != nil {
		return Kit{}, fmt.Errorf("sbx: encode kit: %w", err)
	}
	desc := append([]byte("# syntax=docker/sandbox-kit:3\n# Generated by kojo. Do not edit: it is written again for every sandbox.\n"), body.Bytes()...)

	var df strings.Builder
	df.WriteString("# syntax=docker/dockerfile:1\n")
	df.WriteString("# Generated by kojo. Do not edit: it is written again for every sandbox.\n")
	fmt.Fprintf(&df, "FROM %s\n", image)
	df.WriteString("USER root\n")
	// sbx runs everything as `agent`. An image without that user would fail
	// at the chown below with "invalid user"; this says what is missing.
	df.WriteString("RUN id agent >/dev/null 2>&1 || { echo \"kojo: this image has no 'agent' user, which Docker Sandboxes needs (uid 1000)\" >&2; exit 1; }\n")
	fmt.Fprintf(&df, "RUN mkdir -p %s && chown agent %s\n", workspace, workspace)
	if spec.NeedsDocker {
		// sbx releases without dockerd@1 start the engine for this label.
		df.WriteString("LABEL com.docker.sandboxes.start-docker=\"true\"\n")
	}
	df.WriteString("USER agent\n")
	fmt.Fprintf(&df, "WORKDIR %s\n", workspace)
	// sbx keeps the VM running itself; this is only what `sbx run` attaches
	// a person to.
	df.WriteString("ENTRYPOINT [\"bash\"]\nCMD [\"-l\"]\n")
	dockerfile := []byte(df.String())

	sum := sha256.New()
	sum.Write(desc)
	sum.Write([]byte{0})
	sum.Write(dockerfile)
	name := "kojo-" + skill + "-" + hex.EncodeToString(sum.Sum(nil))[:10]

	return Kit{Name: name, Descriptor: desc, Dockerfile: dockerfile, Allow: allow, Services: services}, nil
}

// Write stores the kit under kitsDir and returns its directory, which is the
// reference `sbx create` takes. A kit that is already there is left alone:
// the name carries the content hash.
func (k Kit) Write(kitsDir string) (string, error) {
	dir := filepath.Join(kitsDir, k.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("sbx: create kit directory: %w", err)
	}
	files := map[string][]byte{
		k.Name + ".yaml":       k.Descriptor,
		k.Name + ".dockerfile": k.Dockerfile,
	}
	for name, data := range files {
		if err := writeFileAtomic(filepath.Join(dir, name), data, 0o644); err != nil {
			return "", fmt.Errorf("sbx: write kit: %w", err)
		}
	}
	return dir, nil
}

// kitServices turns resolved credentials into sbx services, one per
// credential and host.
func kitServices(creds []sandbox.HostCredential) ([]Service, error) {
	var out []Service
	seen := map[string]bool{}
	for _, c := range creds {
		if c.Name == "" || c.Host == "" {
			return nil, errors.New("sbx: a credential needs a name and a host")
		}
		if err := validHost(c.Host); err != nil {
			return nil, fmt.Errorf("sbx: credential %q: %w", c.Name, err)
		}
		if strings.Contains(c.Host, "*") {
			// sbx requires an inject domain to be an exact host.
			return nil, fmt.Errorf("sbx: credential %q: host %q must not be a wildcard", c.Name, c.Host)
		}
		header := c.Header
		if header == "" {
			header = "Authorization"
		}
		if !headerName.MatchString(header) {
			return nil, fmt.Errorf("sbx: credential %q: invalid header name %q", c.Name, header)
		}
		name := serviceName(c.Name, c.Host)
		if seen[name] {
			return nil, fmt.Errorf("sbx: credential %q is resolved twice for host %s", c.Name, c.Host)
		}
		seen[name] = true
		out = append(out, Service{Name: name, Credential: c.Name, Host: c.Host, Header: header})
	}
	slices.SortFunc(out, func(a, b Service) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// kitAllow is the runtime allowlist: the policy's hosts and every credential
// host (sbx rejects a kit whose inject domain is not allowed). Sorted, without
// duplicates.
func kitAllow(hosts []string, services []Service) ([]string, error) {
	set := map[string]bool{}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if err := validHost(h); err != nil {
			return nil, fmt.Errorf("sbx: egress allowlist: %w", err)
		}
		set[h] = true
	}
	for _, s := range services {
		set[s.Host] = true
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	slices.Sort(out)
	return out, nil
}

// kitResources converts Kubernetes quantities to the kit's units: whole CPU
// cores (rounded up) and mebibytes.
func kitResources(r sandbox.Resources) (resourcesConfig, error) {
	var out resourcesConfig
	if r.CPU != "" {
		q, err := resource.ParseQuantity(r.CPU)
		if err != nil {
			return out, fmt.Errorf("sbx: cpu %q: %w", r.CPU, err)
		}
		out.CPU = max(int(math.Ceil(float64(q.MilliValue())/1000)), 1)
	}
	if r.Memory != "" {
		q, err := resource.ParseQuantity(r.Memory)
		if err != nil {
			return out, fmt.Errorf("sbx: memory %q: %w", r.Memory, err)
		}
		const mib = 1 << 20
		// sbx refuses less than 512 MiB.
		out.Memory = fmt.Sprintf("%dm", max((q.Value()+mib-1)/mib, 512))
	}
	return out, nil
}

var (
	hostPattern   = regexp.MustCompile(`^(\*\.)?[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	headerName    = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`)
	workspaceSafe = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// validHost accepts a hostname, an optional "*." prefix and an optional port.
// Anything else, including a bare "*", is refused: kōjō's egress is an
// allowlist of named hosts.
func validHost(h string) error {
	if !hostPattern.MatchString(h) {
		return fmt.Errorf("invalid host %q (want a hostname, optionally with a \"*.\" prefix)", h)
	}
	return nil
}

// workspacePath returns the workspace mount point of spec. It ends up in a
// Dockerfile RUN line, so only plain path characters are accepted.
func workspacePath(spec sandbox.SandboxSpec) (string, error) {
	p := spec.Workspace.Path
	if p == "" {
		p = sandbox.WorkspacePath
	}
	p = filepath.ToSlash(filepath.Clean(p))
	if !workspaceSafe.MatchString(p) {
		return "", fmt.Errorf("sbx: invalid workspace path %q (want an absolute path of letters, digits, '.', '_' and '-')", spec.Workspace.Path)
	}
	return p, nil
}

// serviceName is the sbx service identifier of one credential on one host.
func serviceName(credential, host string) string {
	return "kojo-" + slug(credential) + "-" + slug(host)
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slug lowercases s and replaces every run of other characters with a hyphen,
// which is what sbx accepts in kit, service and directory names.
func slug(s string) string {
	return strings.Trim(notSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// writeFileAtomic writes data to path through a temporary file in the same
// directory, so a reader never sees half a file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
