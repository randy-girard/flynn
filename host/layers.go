package main

import (
	"sync"
	"sync/atomic"
	"time"
)

// layerReportEvery is how often a job that starts says that it waits for image layers. It
// is well below ct.ScaleStartingStuckTimeout, which starts again with each report. A job
// with its layers in place starts sooner than this and reports nothing.
var layerReportEvery = 5 * time.Second

// layerWork counts the layers that this host fetches, or puts together for a job. The
// volume manager knows when it unpacks one (Manager.ImportingLayer).
type layerWork struct{ n atomic.Int32 }

// begin counts one more until the func that it returns is called.
func (w *layerWork) begin() func() {
	w.n.Add(1)
	return sync.OnceFunc(func() { w.n.Add(-1) })
}

// reportLayers says in the state of the job when it waits for image layers, until the func
// that it returns is called. The layers can be those of another job: the volume manager
// unpacks one at a time, and every other job on the host needs it to start. A start that
// hangs while the host works on no layer says nothing, so a deploy finds it (CORE-101).
func (l *LibcontainerBackend) reportLayers(jobID string) func() {
	done := make(chan struct{})
	tick := time.NewTicker(layerReportEvery)
	go func() {
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if l.layerWork.n.Load() > 0 || l.VolManager.ImportingLayer() {
					l.State.SetLayersAt(jobID, time.Now().UTC())
				}
			}
		}
	}()
	return func() { close(done) }
}
