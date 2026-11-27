package supervisor

import (
	"context"
	"sync"

	"github.com/swapos-dev/swapos/internal/job"
)

// jobLocks serialises everything that changes one job (ADR-0006, addendum). A
// Tick and a control operation run beside each other, killing and launching an
// agent takes seconds, and job.Store.Save replaces the whole row: whoever
// changes a job holds its lock and reads the job only after taking it.
//
// Nobody holds two job locks at once, so they cannot deadlock. Events are sent to
// the parent and the Notifier while the child's lock is held: neither may call an
// operation on that same job.
type jobLocks struct {
	mu sync.Mutex
	m  map[string]*jobLock
}

type jobLock struct {
	held chan struct{} // capacity 1: full while locked
	refs int           // holder and waiters; the entry is dropped at 0
}

func (l *jobLocks) ref(id string) *jobLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*jobLock{}
	}
	e := l.m[id]
	if e == nil {
		e = &jobLock{held: make(chan struct{}, 1)}
		l.m[id] = e
	}
	e.refs++
	return e
}

func (l *jobLocks) unref(id string, e *jobLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(l.m, id)
	}
}

func (l *jobLocks) unlocker(id string, e *jobLock) func() {
	return func() {
		<-e.held
		l.unref(id, e)
	}
}

// lock waits for the lock of job id, or for ctx to end.
func (l *jobLocks) lock(ctx context.Context, id string) (unlock func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e := l.ref(id)
	select {
	case e.held <- struct{}{}:
		return l.unlocker(id, e), nil
	case <-ctx.Done():
		l.unref(id, e)
		return nil, ctx.Err()
	}
}

// tryLock takes the lock of job id only if it is free.
func (l *jobLocks) tryLock(id string) (unlock func(), ok bool) {
	e := l.ref(id)
	select {
	case e.held <- struct{}{}:
		return l.unlocker(id, e), true
	default:
		l.unref(id, e)
		return nil, false
	}
}

// locked runs fn on job id as it is in the store once its lock is held.
func (s *Supervisor) locked(ctx context.Context, id string, fn func(j *job.Job) error) error {
	unlock, err := s.locks.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	return fn(j)
}
