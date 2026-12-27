package lease

import (
	"cmp"
	"slices"
	"time"
)

// WorkerRun is a loop's most recent tick activity in this process.
type WorkerRun struct {
	Name         string
	Running      bool
	LastStarted  time.Time
	LastFinished time.Time
}

func (r *Runner) registerWorker(name string) {
	r.workerMu.Lock()
	defer r.workerMu.Unlock()
	if r.workers == nil {
		r.workers = make(map[string]WorkerRun)
	}
	if _, ok := r.workers[name]; !ok {
		r.workers[name] = WorkerRun{Name: name}
	}
}

func (r *Runner) updateWorkerRun(name string, at time.Time, running bool) {
	r.workerMu.Lock()
	defer r.workerMu.Unlock()
	worker, ok := r.workers[name]
	if !ok {
		return
	}
	worker.Running = running
	if running {
		worker.LastStarted = at
	} else {
		worker.LastFinished = at
	}
	r.workers[name] = worker
}

// WorkerRuns returns a process-local snapshot of registered loops, ordered
// by loop name. A loop that has never ticked has zero timestamps.
func (r *Runner) WorkerRuns() []WorkerRun {
	r.workerMu.RLock()
	out := make([]WorkerRun, 0, len(r.workers))
	for _, worker := range r.workers {
		out = append(out, worker)
	}
	r.workerMu.RUnlock()
	slices.SortFunc(out, func(a, b WorkerRun) int { return cmp.Compare(a.Name, b.Name) })
	return out
}
