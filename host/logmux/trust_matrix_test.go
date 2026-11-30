package logmux

import (
	"testing"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
)

type oneJob struct{ job *host.Job }

func (o oneJob) GetJob(string) *host.ActiveJob { return &host.ActiveJob{Job: o.job} }

// TestSinkSystemJobUsesNetpolicy: the log mux treats a job as a system job
// (system sinks receive its lines) exactly when netpolicy.Classify says it
// is one. The step-1 characterisation differed in one row: a slugbuilder
// carrying the system marker counted as system; its lines are the tenant's
// build output.
func TestSinkSystemJobUsesNetpolicy(t *testing.T) {
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		sm := &SinkManager{state: oneJob{tc.Job}}
		m := message{Message: &rfc5424.Message{Header: rfc5424.Header{ProcID: []byte("web.job1")}}}
		want := netpolicy.Classify(tc.Job).System
		if _, got := sm.jobMeta(m); got != want {
			t.Errorf("%s: system = %v, want %v", tc.Name, got, want)
		}
	}
}
