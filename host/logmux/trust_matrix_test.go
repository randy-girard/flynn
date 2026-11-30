package logmux

import (
	"testing"

	host "github.com/randy-girard/flynn/host/types"
	"github.com/randy-girard/flynn/pkg/netpolicy/trusttest"
	"github.com/randy-girard/flynn/pkg/syslog/rfc5424"
)

type oneJob struct{ job *host.Job }

func (o oneJob) GetJob(string) *host.ActiveJob { return &host.ActiveJob{Job: o.job} }

// TestSinkSystemJobCharacterisation pins which shared job shapes the log
// mux treats as system jobs (system sinks receive their lines). Written
// before CORE-13's refactor.
func TestSinkSystemJobCharacterisation(t *testing.T) {
	want := map[string]bool{
		"image builder (builder/build.go)":                           true,
		"app named builder on the system partition, no system meta":  true,
		"system app web (controller)":                                true,
		"system partition, nil metadata":                             true,
		"system postgres engine":                                     true,
		"datastore plugin one-off (maintenance)":                     true,
		"datastore plugin web API":                                   true,
		"slugbuilder carrying the system marker (no producer today)": true,
	}
	for _, tc := range trusttest.Cases() {
		if tc.Job == nil {
			continue
		}
		sm := &SinkManager{state: oneJob{tc.Job}}
		m := message{Message: &rfc5424.Message{Header: rfc5424.Header{ProcID: []byte("web.job1")}}}
		if _, got := sm.jobMeta(m); got != want[tc.Name] {
			t.Errorf("%s: system = %v, want %v", tc.Name, got, want[tc.Name])
		}
	}
}
