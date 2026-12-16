package daemon

import (
	"net/http"

	"github.com/fireharp/pace/internal/policy"
	"github.com/fireharp/pace/internal/proto"
)

type runNowReq struct {
	id     string
	result chan string
}

func (d *daemon) hRunNow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validJobID(id) {
		writeErr(w, http.StatusBadRequest, "invalid job id")
		return
	}
	if !decode(w, r, &struct{}{}) {
		return
	}
	req := runNowReq{id, make(chan string, 1)}
	select {
	case d.runNowCh <- req:
	case <-r.Context().Done():
		return
	case <-d.stopCh:
		pushErr(w, errStopping)
		return
	}
	if msg := <-req.result; msg != "" {
		writeErr(w, http.StatusConflict, msg)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// Only the policy loop reads the queue and confirms the admission.
func (d *daemon) runNow(id string) string {
	for _, j := range d.st.Jobs {
		if j.ID != id || j.State != policy.JobQueued {
			continue
		}
		d.runStepFor(true, id)
		for _, next := range d.st.Jobs {
			if next.ID != id {
				continue
			}
			switch {
			case next.State == policy.JobRunning:
				return ""
			case d.sampleStale:
				return "Waiting for a fresh machine sample"
			case d.st.Pressure.Level == proto.LevelCritical:
				return "Critical memory pressure"
			case next.EstimateBytes > d.snap.Load().status.HeadroomBytes:
				return "Insufficient memory headroom"
			default:
				return "Still queued: " + next.LastQueueReason
			}
		}
		break
	}
	return "Job is no longer queued"
}
