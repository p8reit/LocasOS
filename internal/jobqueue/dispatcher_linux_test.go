package jobqueue

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTestDispatcher(t *testing.T, dir string) *Dispatcher {
	t.Helper()
	d, err := OpenDispatcher(dir, policy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func freshCapacity() Snapshot {
	s := snapshot()
	s.ObservedAt = time.Now()
	return s
}

func submitWork(t *testing.T, d *Dispatcher, work Work) Job {
	t.Helper()
	job, err := d.Submit(request(), work)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestDispatcherHoldsSlotThroughCancellation(t *testing.T) {
	d := openTestDispatcher(t, filepath.Join(t.TempDir(), "queue"))
	started, cancelled, quiesce := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := submitWork(t, d, func(ctx context.Context) Status {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-quiesce
		return Failed
	})
	if j, err := d.RunNext(context.Background(), snapshot()); err != nil || j.ID != "" {
		t.Fatalf("admitted using stale telemetry: %+v, %v", j, err)
	}

	type result struct {
		job Job
		err error
	}
	done := make(chan result, 1)
	exited := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	release := sync.OnceFunc(func() { close(quiesce) })
	go func() {
		defer close(exited)
		job, err := d.RunNext(ctx, freshCapacity())
		done <- result{job, err}
	}()
	defer func() {
		cancel()
		release()
		<-exited
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not start")
	}
	second := submitWork(t, d, func(context.Context) Status { return Succeeded })
	if j, err := d.Cancel(first.ID); err != nil || j.Status != Cancelled {
		t.Fatalf("cancel: %+v, %v", j, err)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not receive cancellation")
	}
	if _, err := d.RunNext(context.Background(), freshCapacity()); !errors.Is(err, ErrExecutorBusy) {
		t.Fatalf("released slot before quiescence: %v", err)
	}
	if err := d.Close(); !errors.Is(err, ErrExecutorBusy) {
		t.Fatalf("closed during execution: %v", err)
	}
	// Unblock and collect the callback before testing the next admission.
	release()
	got := <-done
	if got.err != nil || got.job.Status != Cancelled || got.job.ID != first.ID {
		t.Fatalf("first: %+v, %v", got.job, got.err)
	}
	if j, err := d.RunNext(context.Background(), freshCapacity()); err != nil || j.ID != second.ID || j.Status != Succeeded {
		t.Fatalf("second: %+v, %v", j, err)
	}
}

func TestDispatcherDoesNotReplayOrReleaseUncertainWork(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	d := openTestDispatcher(t, dir)
	first := submitWork(t, d, func(context.Context) Status { return Interrupted })
	second := submitWork(t, d, func(context.Context) Status {
		t.Error("dispatched work after an uncertain execution")
		return Failed
	})
	if _, err := d.RunNext(context.Background(), freshCapacity()); !errors.Is(err, ErrUnfenced) {
		t.Fatalf("uncertain execution: %v", err)
	}
	if _, err := d.RunNext(context.Background(), freshCapacity()); !errors.Is(err, ErrUnfenced) {
		t.Fatalf("uncertain slot released: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestDispatcher(t, dir)
	if _, err := reopened.RunNext(context.Background(), freshCapacity()); !errors.Is(err, ErrUnfenced) {
		t.Fatalf("restart released uncertain slot: %v", err)
	}
	for id, status := range map[string]Status{first.ID: Interrupted, second.ID: Queued} {
		if j, err := reopened.store.Get(id); err != nil || j.Status != status {
			t.Fatalf("restart: %+v, %v; want %s", j, err, status)
		}
	}
}

func TestDispatcherRunDeadline(t *testing.T) {
	d := openTestDispatcher(t, filepath.Join(t.TempDir(), "queue"))
	req := request()
	req.RunTimeout = 100 * time.Millisecond
	deadline, quiesce := make(chan struct{}), make(chan struct{})
	job, err := d.Submit(req, func(ctx context.Context) Status {
		<-ctx.Done()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("context ended with %v", ctx.Err())
		}
		close(deadline)
		<-quiesce
		return Failed
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	release := sync.OnceFunc(func() { close(quiesce) })
	go func() {
		defer close(done)
		finished, err := d.RunNext(ctx, freshCapacity())
		if err != nil || finished.ID != job.ID || finished.Status != TimedOut {
			t.Errorf("timeout: %+v, %v", finished, err)
		}
	}()
	defer func() {
		cancel()
		release()
		<-done
	}()
	select {
	case <-deadline:
	case <-time.After(5 * time.Second):
		t.Fatal("run deadline was not delivered")
	}
	if _, err := d.RunNext(context.Background(), freshCapacity()); !errors.Is(err, ErrExecutorBusy) {
		t.Fatalf("released expired execution before quiescence: %v", err)
	}
	if persisted, err := d.store.Get(job.ID); err != nil || persisted.Status != TimedOut {
		t.Fatalf("timeout not persisted while executor busy: %+v, %v", persisted, err)
	}
}

func TestDispatcherPreservesUnexpiredQueueWithoutPayload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	d := openTestDispatcher(t, dir)
	old := submitWork(t, d, func(context.Context) Status {
		t.Error("replayed a payload after reopen")
		return Failed
	})
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestDispatcher(t, dir)
	next := submitWork(t, reopened, func(context.Context) Status { return Succeeded })
	if j, err := reopened.RunNext(context.Background(), freshCapacity()); err != nil || j.ID != "" {
		t.Fatalf("skipped recovered FIFO head: %+v, %v", j, err)
	}
	if _, err := reopened.Cancel(old.ID); err != nil {
		t.Fatal(err)
	}
	if j, err := reopened.RunNext(context.Background(), freshCapacity()); err != nil || j.ID != next.ID || j.Status != Succeeded {
		t.Fatalf("new payload: %+v, %v", j, err)
	}
}
