package store

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Writer saves a value that changes often in the background, so that nobody has
// to wait for the database. If that fails, it keeps trying with the latest one.
type Writer struct {
	store *Store
	name  string
	log   *slog.Logger
	retry time.Duration

	mu      sync.Mutex
	next    []byte        // nil if there is nothing to save
	running chan struct{} // closed when all is saved; nil if nothing is going on
}

// Writer is to be called at the start, before others use the store.
func (s *Store) Writer(name string, log *slog.Logger) *Writer {
	w := &Writer{store: s, name: name, log: log, retry: 5 * time.Second}
	s.writers = append(s.writers, w)
	return w
}

func (w *Writer) Put(b []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.next = b
	if w.running == nil {
		w.running = make(chan struct{})
		go w.run(w.running)
	}
}

func (w *Writer) run(done chan struct{}) {
	defer close(done)
	for {
		w.mu.Lock()
		b := w.next
		if w.next = nil; b == nil {
			w.running = nil
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
		err := w.store.Put(w.name, b)
		if err == nil {
			continue
		}
		w.log.Error("cannot save to the database", "what", w.name, "err", err)
		if errors.Is(err, ErrTaken) {
			continue
		}
		select {
		case <-time.After(w.retry):
		case <-w.store.closed:
			return
		}
		w.mu.Lock()
		if w.next == nil {
			w.next = b
		}
		w.mu.Unlock()
	}
}

// Flush waits until everything is saved, but not forever.
func (w *Writer) Flush(max time.Duration) {
	w.mu.Lock()
	running := w.running
	w.mu.Unlock()
	if running == nil {
		return
	}
	select {
	case <-running:
	case <-time.After(max):
	}
}
