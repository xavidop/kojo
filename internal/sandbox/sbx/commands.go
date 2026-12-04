package sbx

import (
	"sort"
	"strings"
)

// This file is the only place that knows sbx's command lines. Each function
// returns the arguments of one documented command (docs.docker.com/reference/
// cli/sbx, v0.55.0).

// noInput is sbx's global flag that makes a command fail instead of asking.
const noInput = "--no-input"

// versionArgs: `sbx version`.
func versionArgs() []string { return []string{"version"} }

// listArgs: `sbx ls -q` prints one sandbox name per line.
func listArgs() []string { return []string{noInput, "ls", "-q"} }

// createArgs: `sbx create --name ID KIT_DIR` builds the kit in kitDir and
// creates a mountless sandbox from it (no workspace path follows the kit).
func createArgs(id, kitDir string) []string {
	return []string{noInput, "create", "--name", id, "--no-progress", kitDir}
}

// removeArgs: `sbx rm --force ID` stops and deletes the sandbox, its rules and
// its sandbox-scoped secrets without asking.
func removeArgs(id string) []string { return []string{noInput, "rm", "--force", id} }

// execOptions are the per-command settings of `sbx exec`.
type execOptions struct {
	Dir   string
	Env   map[string]string
	Stdin bool
}

// execArgs: `sbx exec [-i] [-w DIR] [-e K=V] ID -- ARGV`. The exit status is
// the command's; sbx itself exits 125 when it could not run it.
func execArgs(id string, o execOptions, argv []string) []string {
	args := []string{noInput, "exec", "--no-progress"}
	if o.Stdin {
		args = append(args, "-i")
	}
	if o.Dir != "" {
		args = append(args, "-w", o.Dir)
	}
	keys := make([]string, 0, len(o.Env))
	for k := range o.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", k+"="+o.Env[k])
	}
	args = append(args, id, "--")
	return append(args, argv...)
}

// secretSetArgs: `sbx secret set SERVICE --sandbox ID --force`, with the value
// on stdin so it is in no command line. --no-input is left out on purpose:
// the documented non-interactive form is the bare command with a piped value.
func secretSetArgs(id, service string) []string {
	return []string{"secret", "set", service, "--sandbox", id, "--force"}
}

// secretRemoveArgs: `sbx secret rm SERVICE --sandbox ID -f`.
func secretRemoveArgs(id, service string) []string {
	return []string{noInput, "secret", "rm", service, "--sandbox", id, "-f"}
}

// policyAllowArgs: `sbx policy allow network --sandbox ID HOSTS` adds allow
// rules scoped to one sandbox.
func policyAllowArgs(id string, hosts []string) []string {
	return []string{noInput, "policy", "allow", "network", "--sandbox", id, strings.Join(hosts, ",")}
}

// policyDenyArgs: `sbx policy deny network --sandbox ID HOSTS` adds deny rules
// scoped to one sandbox. A deny wins over the kit's allow.
func policyDenyArgs(id string, hosts []string) []string {
	return []string{noInput, "policy", "deny", "network", "--sandbox", id, strings.Join(hosts, ",")}
}

// policyRemoveArgs: `sbx policy rm network --sandbox ID --resource HOSTS
// --force` removes the sandbox-scoped rules for hosts.
func policyRemoveArgs(id string, hosts []string) []string {
	return []string{noInput, "policy", "rm", "network", "--sandbox", id, "--resource", strings.Join(hosts, ","), "--force"}
}

// policyDenyHTTPArgs: `sbx policy deny network --sandbox ID --method M
// [--path GLOB] HOST` adds one HTTP deny rule scoped to one sandbox. Without
// --path the rule covers every path (sbx's default "/**"). sbx prints the new
// rule's ID (addedRuleID).
func policyDenyHTTPArgs(id, host string, r httpRule) []string {
	args := []string{noInput, "policy", "deny", "network", "--sandbox", id, "--method", strings.Join(r.Methods, ",")}
	if r.Path != "" {
		args = append(args, "--path", r.Path)
	}
	return append(args, host)
}

// policyRemoveRuleArgs: `sbx policy rm network --sandbox ID --id RULE_ID
// --force` removes one sandbox-scoped rule by its ID.
func policyRemoveRuleArgs(id, ruleID string) []string {
	return []string{noInput, "policy", "rm", "network", "--sandbox", id, "--id", ruleID, "--force"}
}

// Repositories sbx tags the image of a built source kit under (seen with
// v0.55.0). The build tags it sbx-kit-src:<kit name>-<hash>; creating a
// sandbox from it adds sandbox-kit-assembled:<hash>, a second name for the
// same image.
const (
	kitTemplateRepo       = "sbx-kit-src"
	assembledTemplateRepo = "sandbox-kit-assembled"
)

// templateListArgs: `sbx template ls --json` prints an array of objects with
// "id", "repository" and "tag".
func templateListArgs() []string { return []string{noInput, "template", "ls", "--json"} }

// templateRemoveArgs: `sbx template rm --force REF` deletes one template
// image from sbx's image store.
func templateRemoveArgs(ref string) []string {
	return []string{noInput, "template", "rm", "--force", ref}
}

// policyCheckArgs: `sbx policy check network TARGET` asks the daemon whether
// the global policy allows a host. It exits 1 and prints "Denied" when not.
func policyCheckArgs(target string) []string {
	return []string{noInput, "policy", "check", "network", target}
}
