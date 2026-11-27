package jobqueue

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrExecutorBusy = errors.New("compute executor still active")
	ErrUnfenced     = errors.New("compute executor quiescence is unconfirmed")
)

// Work holds a process-local payload. Succeeded and Failed assert that the
// executor is quiescent, including work it started outside this process.
// Any other return value leaves dispatch fenced. Returning from an HTTP
// client call, including after context cancellation, is insufficient proof.
type Work func(context.Context) Status

type pendingWork struct {
	run      Work
	deadline time.Time
}

// Dispatcher exclusively owns its store. Callers drive RunNext with trusted
// capacity observations. No request bodies or results are written to SQLite.
type Dispatcher struct {
	mu       sync.Mutex
	store    *Store
	policy   Policy
	pending  map[string]pendingWork
	activeID string
	cancel   context.CancelFunc
	fenced   bool
	closed   bool
}

func OpenDispatcher(dir string, policy Policy) (*Dispatcher, error) {
	if err := policy.validate(); err != nil {
		return nil, err
	}
	store, err := Open(dir)
	if err != nil {
		return nil, err
	}
	jobs, err := store.List(MaxRetainedJobs)
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	d := &Dispatcher{store: store, policy: policy, pending: make(map[string]pendingWork)}
	for _, job := range jobs {
		// The store converts previous running jobs to interrupted on open.
		// A cancelled or timed-out run also lacks durable quiescence evidence.
		if !job.StartedAt.IsZero() && job.Status != Succeeded && job.Status != Failed {
			d.fenced = true
			break
		}
	}
	return d, nil
}

func (d *Dispatcher) Submit(req Request, work Work) (Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return Job{}, ErrClosed
	}
	if d.fenced && d.activeID == "" {
		return Job{}, ErrUnfenced
	}
	if work == nil {
		return Job{}, ErrInvalid
	}
	job, err := d.store.Enqueue(req, time.Now())
	if err != nil {
		return Job{}, err
	}
	d.pending[job.ID] = pendingWork{run: work, deadline: job.QueueDeadline}
	return job, nil
}

func (d *Dispatcher) Cancel(id string) (Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.activeID != "" && id == d.activeID {
		d.cancel()
	}
	job, err := d.store.Cancel(id, time.Now())
	if err != nil {
		return Job{}, err
	}
	delete(d.pending, id)
	return job, nil
}

// RunNext performs at most one admission and executes synchronously. An
// executing callback retains the slot even after cancellation or deadline.
// On restart, rows without a process-local payload age out in FIFO order.
func (d *Dispatcher) RunNext(ctx context.Context, snapshot Snapshot) (Job, error) {
	d.mu.Lock()
	job, work, runCtx, err := d.admit(ctx, snapshot)
	d.mu.Unlock()
	if err != nil || work == nil {
		return Job{}, err
	}

	// If the callback panics or exits the goroutine, record uncertainty before
	// unwinding. The original panic still propagates to its caller.
	outcome := Interrupted
	defer func() {
		if outcome != Succeeded && outcome != Failed {
			d.mu.Lock()
			d.release()
			d.mu.Unlock()
		}
	}()
	if runCtx.Err() == nil {
		outcome = work(runCtx)
	} else {
		outcome = Failed
	}
	if outcome != Succeeded && outcome != Failed {
		return Job{}, ErrUnfenced
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.release()
	finished, err := d.store.Finish(job.ID, outcome, time.Now())
	if errors.Is(err, ErrTransition) {
		// Cancel may have persisted a terminal state while work unwound.
		finished, err = d.store.Get(job.ID)
	}
	if err == nil {
		d.fenced = false
	}
	return finished, err
}

// admit runs with mu held and preemptively fences the reservation until a
// definitive completion is recorded.
func (d *Dispatcher) admit(ctx context.Context, snapshot Snapshot) (Job, Work, context.Context, error) {
	if d.closed {
		return Job{}, nil, nil, ErrClosed
	}
	now := time.Now()
	for id, pending := range d.pending {
		if !now.Before(pending.deadline) {
			delete(d.pending, id)
		}
	}
	if d.activeID != "" {
		_, err := d.store.Expire(now)
		return Job{}, nil, nil, errors.Join(ErrExecutorBusy, err)
	}
	if d.fenced {
		_, err := d.store.Expire(now)
		return Job{}, nil, nil, errors.Join(ErrUnfenced, err)
	}
	if err := ctx.Err(); err != nil {
		return Job{}, nil, nil, err
	}
	// Inspect the current head before reserving it. Expired rows are skipped
	// by Admit too, using this same timestamp.
	head, err := d.store.queuedHead(now)
	if err != nil {
		return Job{}, nil, nil, err
	}
	work, exists := d.pending[head.ID]
	if !exists {
		_, err = d.store.Expire(now)
		return Job{}, nil, nil, err
	}
	job, admitted, err := d.store.Admit(snapshot, d.policy, now)
	if err != nil || !admitted {
		return Job{}, nil, nil, err
	}
	delete(d.pending, job.ID)
	runCtx, cancel := context.WithDeadline(ctx, job.RunDeadline)
	d.activeID, d.cancel, d.fenced = job.ID, cancel, true
	return job, work.run, runCtx, nil
}

func (d *Dispatcher) release() {
	d.cancel()
	d.cancel = nil
	d.activeID = ""
}

func (d *Dispatcher) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.activeID != "" {
		return ErrExecutorBusy
	}
	d.closed = true
	clear(d.pending)
	return d.store.Close()
}
