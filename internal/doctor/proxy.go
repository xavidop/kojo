package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/proxy"
)

// ProxyReplicas is the client of a remote kojo-proxy (*proxy.Client).
type ProxyReplicas interface {
	Report(ctx context.Context) (proxy.ReplicaReport, error)
}

// checkProxy checks every replica of a remote kojo-proxy: that it answers,
// that it signs with the same CA as the others, and that a replica taking
// sandbox traffic holds the policies this kōjō server remembers and owes no
// delete.
func checkProxy(ctx context.Context, p ProxyReplicas, add func(name, status, format string, a ...any)) {
	report, err := p.Report(ctx)
	if err != nil {
		add("kojo-proxy", Fail, "%v", err)
		return
	}
	if len(report.Replicas) == 1 {
		add("kojo-proxy", Warn, "one replica: while it restarts, sandboxes cannot reach the network for a few seconds. Run several (the Helm chart's proxy.replicaCount) and let kōjō find them (sandbox.proxy.admin_discovery: dns)")
	} else {
		add("kojo-proxy", OK, "%d replicas; this server remembers %d sandbox policies", len(report.Replicas), report.Remembered)
	}
	var ca, caFrom string
	for _, r := range report.Replicas {
		name := "kojo-proxy " + r.Address
		owed := ""
		if r.PendingDeletes > 0 {
			owed = fmt.Sprintf("; %d deleted sandbox(es) keep their policy there until it does", r.PendingDeletes)
		}
		if r.Err != nil {
			add(name, Fail, "does not answer: %v%s", r.Err, owed)
			continue
		}
		if r.Shared {
			add(name, Fail, "this address answers for more than one replica, so kōjō cannot keep each of them in line: point admin_url at a headless Service with admin_discovery: dns, or list every replica in admin_urls")
			continue
		}
		if ca == "" {
			ca, caFrom = r.CA, r.Address
		} else if r.CA != ca {
			add(name, Fail, "signs with another CA than %s: sandboxes trust one CA and reach any replica, so give every replica the same ca_cert_file and ca_key_file", caFrom)
			continue
		}
		var lacks []string
		if r.Missing > 0 {
			lacks = append(lacks, fmt.Sprintf("%d of the %d sandbox policies this server remembers", r.Missing, report.Remembered))
		}
		if r.PendingDeletes > 0 {
			lacks = append(lacks, fmt.Sprintf("%d delete(s)", r.PendingDeletes))
		}
		switch {
		case !r.Ready && len(lacks) > 0:
			add(name, Warn, "not ready yet, so it takes no sandbox traffic: it still lacks %s, which kōjō is sending", strings.Join(lacks, " and "))
		case !r.Ready:
			add(name, Warn, "not ready yet, so it takes no sandbox traffic: it waits for a kōjō server to send it the sandbox policies (sandbox.proxy.sync_timeout)")
		case len(lacks) > 0:
			add(name, Fail, "takes sandbox traffic but lacks %s: kōjō sends them every few seconds, so a failure that stays points at the server's log", strings.Join(lacks, " and "))
		default:
			add(name, OK, "instance %s, ready, holds %d sandbox policies, all %d of this server's among them", r.Instance, r.Policies, report.Remembered)
		}
	}
}
