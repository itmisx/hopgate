// Package leader lets one of several pods that share a data directory do the
// work, while the others stand by. They agree by means of a Lease in Kubernetes.
package leader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/itmisx/hopgate/internal/kube"
)

const (
	// duration without a renewal is how long the others wait before they take over.
	duration = 15 * time.Second
	// deadline is when a leader that cannot renew the lease has to be gone. The
	// difference is for clocks that run at different speeds, and slow disks.
	deadline = 10 * time.Second
	interval = 2 * time.Second

	// roleLabel is what the services of the Helm chart look for.
	roleLabel  = "hopgate/role"
	roleActive = "active"

	timeFormat = "2006-01-02T15:04:05.000000Z07:00" // MicroTime of Kubernetes
)

var (
	ErrLost    = errors.New("the lease is lost")
	errChanged = errors.New("somebody else has changed the lease just now")
)

// Elector takes part in the election for a lease. Only one goroutine may use
// it, except for Check.
type Elector struct {
	api             *kube.Config
	log             *slog.Logger
	namespace, name string
	pod, id         string

	duration, deadline, interval time.Duration // shorter in tests

	renewed atomic.Pointer[time.Time] // when the last successful renewal began

	// What the lease looked like, and since when. The times in it are not used,
	// because clocks may differ.
	seen      string
	seenSince time.Time

	previous string // pod that had the lease before us
	labelled bool
}

type lease struct {
	APIVersion string         `json:"apiVersion"`
	Kind       string         `json:"kind"`
	Metadata   map[string]any `json:"metadata"`
	Spec       leaseSpec      `json:"spec"`
}

type leaseSpec struct {
	Holder      string `json:"holderIdentity"`
	Seconds     int    `json:"leaseDurationSeconds,omitempty"`
	Acquired    string `json:"acquireTime,omitempty"`
	Renewed     string `json:"renewTime,omitempty"`
	Transitions int    `json:"leaseTransitions"`
}

// released tells whether a leader has just left. Otherwise, a pod that takes no
// part in elections may be at work still, namely when there was only one so far.
func (s leaseSpec) released() bool {
	t, err := time.Parse(time.RFC3339, s.Renewed)
	return s.Holder == "" && err == nil && time.Since(t).Abs() < time.Minute
}

// New prepares for the lease of that name in the namespace of our own pod.
func New(name string, log *slog.Logger) (*Elector, error) {
	api, err := kube.InCluster()
	if err != nil {
		return nil, fmt.Errorf("standby only works in Kubernetes: %w", err)
	}
	namespace, err := kube.Namespace()
	if err != nil {
		return nil, err
	}
	pod, uid := os.Getenv("POD_NAME"), os.Getenv("POD_UID")
	if pod == "" || uid == "" {
		return nil, errors.New("standby needs the environment variables POD_NAME and POD_UID")
	}
	return newElector(api, namespace, name, pod, uid, log), nil
}

func newElector(api *kube.Config, namespace, name, pod, uid string, log *slog.Logger) *Elector {
	return &Elector{
		api: api, log: log, namespace: namespace, name: name, pod: pod,
		// A pod that starts again after a crash may go on at once, as nothing of
		// it is left. Another pod of the same name may not.
		id:       pod + "_" + uid,
		duration: duration, deadline: deadline, interval: interval,
	}
}

// Check fails unless we are certainly still the leader.
func (e *Elector) Check() error {
	if t := e.renewed.Load(); t == nil || time.Since(*t) >= e.deadline {
		return ErrLost
	}
	return nil
}

// Acquire waits until we are the leader.
func (e *Elector) Acquire(ctx context.Context) error {
	for first := true; ; first = false {
		ok, err := e.try(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ok {
			e.log.Info("this pod is active now", "lease", e.name)
			e.label(ctx)
			return nil
		}
		if err != nil && !errors.Is(err, errChanged) {
			e.log.Warn("cannot get the lease", "err", err)
		}
		if first {
			e.log.Info("standing by", "lease", e.name)
			if err := e.setRole(ctx, e.pod, nil); err != nil { // left from an earlier time
				e.log.Warn("cannot change the label of the pod", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.interval):
		}
	}
}

// Keep renews the lease until ctx is cancelled. After an error it is not ours
// any more, and the program has to end at once.
func (e *Elector) Keep(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.interval):
		}
		limit := e.renewed.Load().Add(e.deadline)
		if !time.Now().Before(limit) {
			return ErrLost
		}
		attempt, cancel := context.WithDeadline(ctx, limit)
		ok, err := e.try(attempt)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			e.log.Warn("cannot renew the lease", "err", err)
		case !ok:
			return ErrLost
		case !e.labelled:
			e.label(ctx)
		}
	}
}

// Release lets another pod take over without waiting. Nothing may be written
// afterwards.
func (e *Elector) Release() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l, err := e.get(ctx)
	if err != nil || l == nil || l.Spec.Holder != e.id {
		return
	}
	e.renewed.Store(nil)
	if err := e.setRole(ctx, e.pod, nil); err != nil { // the next one won't know whose label to remove
		e.log.Warn("cannot change the label of the pod", "err", err)
	}
	l.Spec.Holder, l.Spec.Seconds, l.Spec.Renewed = "", 1, time.Now().UTC().Format(timeFormat)
	if err := e.put(ctx, l); err != nil {
		e.log.Warn("cannot release the lease", "err", err)
	}
}

func (e *Elector) path() string {
	return "/apis/coordination.k8s.io/v1/namespaces/" + url.PathEscape(e.namespace) + "/leases"
}

func (e *Elector) get(ctx context.Context) (*lease, error) {
	code, body, err := e.api.Do(ctx, http.MethodGet, e.path()+"/"+url.PathEscape(e.name), "", nil)
	if err != nil || code == http.StatusNotFound {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, answer(code, body)
	}
	l := &lease{}
	return l, json.Unmarshal(body, l)
}

// put fails with errChanged if the lease is not as it was in get.
func (e *Elector) put(ctx context.Context, l *lease) error {
	method, path := http.MethodPut, e.path()+"/"+url.PathEscape(e.name)
	if l.Metadata["resourceVersion"] == nil {
		method, path = http.MethodPost, e.path()
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	code, body, err := e.api.Do(ctx, method, path, "application/json", b)
	switch {
	case err != nil:
		return err
	case code == http.StatusConflict:
		return errChanged
	case code != http.StatusOK && code != http.StatusCreated:
		return answer(code, body)
	}
	return nil
}

func answer(code int, body []byte) error {
	var s struct{ Message string }
	if json.Unmarshal(body, &s) == nil && s.Message != "" {
		return errors.New(s.Message)
	}
	return fmt.Errorf("the API server answered %d", code)
}

// try takes or renews the lease, unless another pod has it.
func (e *Elector) try(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, e.deadline/2)
	defer cancel()
	start := time.Now()
	l, err := e.get(ctx)
	if err != nil {
		return false, err
	}
	if l == nil {
		l = &lease{APIVersion: "coordination.k8s.io/v1", Kind: "Lease", Metadata: map[string]any{"name": e.name, "namespace": e.namespace}}
	}
	old := l.Spec
	if now := old.Holder + " " + old.Renewed; now != e.seen || e.seenSince.IsZero() {
		e.seen, e.seenSince = now, start
	}
	if old.Holder != e.id && !old.released() && time.Since(e.seenSince) < max(time.Duration(old.Seconds)*time.Second, e.duration) {
		return false, nil
	}
	l.Spec.Holder, l.Spec.Seconds = e.id, int(max(e.duration, time.Second)/time.Second)
	l.Spec.Renewed = time.Now().UTC().Format(timeFormat)
	if old.Holder != e.id {
		l.Spec.Acquired = l.Spec.Renewed
		l.Spec.Transitions++
	}
	if err := e.put(ctx, l); err != nil {
		return false, err
	}
	e.renewed.Store(&start)
	if old.Holder != e.id {
		e.previous, _, _ = strings.Cut(old.Holder, "_")
	}
	return true, nil
}

// label makes the services send users and clusters to this pod only.
func (e *Elector) label(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, e.interval)
	defer cancel()
	var err error
	if e.previous != "" && e.previous != e.pod {
		err = e.setRole(ctx, e.previous, nil)
	}
	err = errors.Join(err, e.setRole(ctx, e.pod, roleActive))
	if e.labelled = err == nil; !e.labelled {
		e.log.Warn("cannot change the labels of the pods, will try again", "err", err)
	}
}

func (e *Elector) setRole(ctx context.Context, pod string, role any) error {
	b, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{roleLabel: role}}})
	if err != nil {
		return err
	}
	code, body, err := e.api.Do(ctx, http.MethodPatch, "/api/v1/namespaces/"+url.PathEscape(e.namespace)+"/pods/"+url.PathEscape(pod), "application/merge-patch+json", b)
	if err != nil || code == http.StatusOK || code == http.StatusNotFound && pod != e.pod {
		return err
	}
	return answer(code, body)
}
