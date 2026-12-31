package scanner

import (
	"sync"
	"sync/atomic"
)

// Walker visits directory trees with a fixed number of goroutines.
//
// All walks share one stack of directories. The newest work is done first,
// which keeps the stack small - a tree is walked depth first - and means that a
// folder that was just created is indexed at once, even while a scan of the
// whole disk is under way.
type Walker struct {
	visit func(dir string) []string

	mu     sync.Mutex
	more   sync.Cond // signalled when there is work, or no more to come
	stack  []task
	closed bool
	wg     sync.WaitGroup
}

type task struct {
	dir string
	job *Job
}

// Job is one walk.
type Job struct {
	tasks atomic.Int64 // directories not visited yet
	dirs  atomic.Int64
	done  chan struct{}
}

// Done is closed when the whole tree has been visited or the Walker was closed.
func (j *Job) Done() <-chan struct{} { return j.done }

// Dirs is the number of directories visited so far.
func (j *Job) Dirs() int { return int(j.dirs.Load()) }

// NewWalker starts a Walker. visit handles one directory and returns the full
// paths of those to visit next; it is called from several goroutines at once.
func NewWalker(workers int, visit func(dir string) []string) *Walker {
	w := &Walker{visit: visit}
	w.more.L = &w.mu
	for range workers {
		w.wg.Go(w.work)
	}
	return w
}

// Walk schedules a walk starting at the given directories and returns at once.
func (w *Walker) Walk(dirs ...string) *Job {
	j := &Job{done: make(chan struct{})}
	j.tasks.Store(1) // keeps the job open until everything is pushed
	w.push(j, dirs)
	j.finish()
	return j
}

func (j *Job) finish() {
	if j.tasks.Add(-1) == 0 {
		close(j.done)
	}
}

func (w *Walker) push(j *Job, dirs []string) {
	if len(dirs) == 0 {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	j.tasks.Add(int64(len(dirs)))
	for i := len(dirs) - 1; i >= 0; i-- { // the first one ends up on top
		w.stack = append(w.stack, task{dirs[i], j})
	}
	w.mu.Unlock()
	if len(dirs) == 1 {
		w.more.Signal()
	} else {
		w.more.Broadcast()
	}
}

func (w *Walker) work() {
	for {
		w.mu.Lock()
		for len(w.stack) == 0 && !w.closed {
			w.more.Wait()
		}
		if len(w.stack) == 0 {
			w.mu.Unlock()
			return
		}
		n := len(w.stack) - 1
		t := w.stack[n]
		w.stack[n] = task{}
		w.stack = w.stack[:n]
		closed := w.closed
		w.mu.Unlock()

		if !closed {
			t.job.dirs.Add(1)
			w.push(t.job, w.visit(t.dir))
		}
		t.job.finish()
	}
}

// Close drops all remaining work and waits for visits in progress. Every Job is
// done afterwards, and further walks are over before they start.
func (w *Walker) Close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.more.Broadcast()
	w.wg.Wait()
}
