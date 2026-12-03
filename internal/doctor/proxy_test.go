package doctor_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/doctor"
	"github.com/xavidop/kojo/internal/proxy"
)

type replicas struct {
	report proxy.ReplicaReport
	err    error
}

func (r replicas) Report(context.Context) (proxy.ReplicaReport, error) { return r.report, r.err }

func detail(r *doctor.Report, name string) string {
	for _, c := range r.Checks {
		if c.Name == name {
			return c.Detail
		}
	}
	return ""
}

func TestDoctorProxyReplicas(t *testing.T) {
	ctx := context.Background()
	healthy := func(addr string) proxy.ReplicaStatus {
		return proxy.ReplicaStatus{Address: addr, Instance: "i-" + addr, Ready: true, Synced: true, Policies: 3, CA: "ca1"}
	}

	r := doctor.Run(ctx, doctor.Deps{})
	assert.Equal(t, "(missing)", status(r, "kojo-proxy"), "no remote proxy, no check")

	r = doctor.Run(ctx, doctor.Deps{Proxy: replicas{err: errors.New("proxy: resolve the kojo-proxy replicas at kojo-proxy-admin: no such host")}})
	assert.Equal(t, doctor.Fail, status(r, "kojo-proxy"))
	assert.Contains(t, detail(r, "kojo-proxy"), "no such host")

	r = doctor.Run(ctx, doctor.Deps{Proxy: replicas{report: proxy.ReplicaReport{Remembered: 2, Replicas: []proxy.ReplicaStatus{healthy("10.0.0.1:3129")}}}})
	assert.Equal(t, doctor.Warn, status(r, "kojo-proxy"), "one replica is a single point of failure")
	assert.Equal(t, doctor.OK, status(r, "kojo-proxy 10.0.0.1:3129"))

	lagging := healthy("10.0.0.2:3129")
	lagging.Missing, lagging.PendingDeletes = 1, 2
	starting := healthy("10.0.0.3:3129")
	starting.Ready, starting.Synced, starting.Missing = false, false, 2
	waiting := healthy("10.0.0.4:3129")
	waiting.Ready, waiting.Synced = false, false
	otherCA := healthy("10.0.0.5:3129")
	otherCA.CA = "ca2"
	down := proxy.ReplicaStatus{Address: "10.0.0.6:3129", Err: errors.New("connection refused"), PendingDeletes: 1}
	shared := healthy("10.0.0.7:3129")
	shared.Shared = true
	r = doctor.Run(ctx, doctor.Deps{Proxy: replicas{report: proxy.ReplicaReport{Remembered: 2, Replicas: []proxy.ReplicaStatus{
		healthy("10.0.0.1:3129"), lagging, starting, waiting, otherCA, down, shared}}}})
	assert.False(t, r.OK)
	assert.Equal(t, doctor.OK, status(r, "kojo-proxy"))
	assert.Equal(t, doctor.OK, status(r, "kojo-proxy 10.0.0.1:3129"))
	assert.Equal(t, doctor.Fail, status(r, "kojo-proxy 10.0.0.2:3129"), "a ready replica that lacks policies or deletes serves the wrong answers")
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.2:3129"), "1 of the 2")
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.2:3129"), "2 delete(s)")
	assert.Equal(t, doctor.Warn, status(r, "kojo-proxy 10.0.0.3:3129"), "a replica that is not ready takes no traffic yet")
	assert.Equal(t, doctor.Warn, status(r, "kojo-proxy 10.0.0.4:3129"))
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.4:3129"), "sync_timeout")
	assert.Equal(t, doctor.Fail, status(r, "kojo-proxy 10.0.0.5:3129"))
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.5:3129"), "ca_cert_file")
	assert.Equal(t, doctor.Fail, status(r, "kojo-proxy 10.0.0.6:3129"))
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.6:3129"), "1 deleted sandbox(es)")
	assert.Equal(t, doctor.Fail, status(r, "kojo-proxy 10.0.0.7:3129"))
	assert.Contains(t, detail(r, "kojo-proxy 10.0.0.7:3129"), "admin_discovery: dns")
}
