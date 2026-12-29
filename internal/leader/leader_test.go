package leader

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itmisx/hopgate/internal/kube"
)

// apiServer is as much of Kubernetes as an election needs.
type apiServer struct {
	mu      sync.Mutex
	version int
	lease   map[string]any
	labels  map[string]any // role by pod
}

func (a *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var in map[string]any
	json.NewDecoder(r.Body).Decode(&in)
	if pod, ok := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/ns/pods/"); ok && r.Method == "PATCH" {
		a.labels[pod] = in["metadata"].(map[string]any)["labels"].(map[string]any)[roleLabel]
		return
	}
	switch r.Method {
	case "GET":
		if a.lease == nil {
			w.WriteHeader(404)
			return
		}
	case "POST":
		if a.lease != nil {
			w.WriteHeader(409)
			return
		}
		a.set(in)
		w.WriteHeader(201)
	case "PUT":
		if in["metadata"].(map[string]any)["resourceVersion"] != strconv.Itoa(a.version) {
			w.WriteHeader(409)
			return
		}
		a.set(in)
	}
	json.NewEncoder(w).Encode(a.lease)
}

func (a *apiServer) set(l map[string]any) {
	a.version++
	l["metadata"].(map[string]any)["resourceVersion"] = strconv.Itoa(a.version)
	a.lease = l
}

func (a *apiServer) active() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, pod := range []string{"p-0", "p-1", "p-2"} {
		if a.labels[pod] == roleActive {
			out = append(out, pod)
		}
	}
	return strings.Join(out, " ")
}

type pod struct {
	*Elector
	cut atomic.Bool // off from the API server
}

func (a *apiServer) pod(t *testing.T, name, uid string) *pod {
	p := &pod{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.cut.Load() {
			w.WriteHeader(500)
			return
		}
		a.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	api, err := kube.Parse([]byte(`{current-context: x, contexts: [{name: x, context: {cluster: x, user: x}}], clusters: [{name: x, cluster: {server: "`+srv.URL+`"}}]}`), "")
	if err != nil {
		t.Fatal(err)
	}
	p.Elector = newElector(api, "ns", "l", name, uid, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.duration, p.deadline, p.interval = 900*time.Millisecond, 500*time.Millisecond, 50*time.Millisecond
	return p
}

func within(t *testing.T, limit time.Duration, f func(ctx context.Context) error) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	start := time.Now()
	if err := f(ctx); err != nil {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	return time.Since(start)
}

func TestElection(t *testing.T) {
	a := &apiServer{labels: map[string]any{"p-1": roleActive}} // left over
	first, second := a.pod(t, "p-0", "a"), a.pod(t, "p-1", "b")
	if first.Check() == nil {
		t.Error("leader before the election")
	}
	if d := within(t, 3*time.Second, first.Acquire); d < 800*time.Millisecond {
		t.Errorf("did not wait for a pod without a lease: %v", d)
	}
	lost := make(chan error, 1)
	go func() { lost <- first.Keep(context.Background()) }()

	// As long as the first renews it, the second waits.
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	if err := second.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) || second.Check() == nil {
		t.Fatalf("two leaders: %v", err)
	}
	cancel()
	if first.Check() != nil || a.active() != "p-0" {
		t.Errorf("%v, active %q", first.Check(), a.active())
	}
	// Changes by others do not matter.
	a.mu.Lock()
	a.set(a.lease)
	a.mu.Unlock()
	time.Sleep(100 * time.Millisecond)

	// Cut off, the first has to give up before the second takes over.
	first.cut.Store(true)
	var gone atomic.Bool
	go func() {
		if err := <-lost; !errors.Is(err, ErrLost) || first.Check() == nil {
			t.Errorf("cut off: %v %v", err, first.Check())
		}
		gone.Store(true)
	}()
	within(t, 3*time.Second, second.Acquire)
	if !gone.Load() || a.active() != "p-1" {
		t.Errorf("first is gone: %v, active %q", gone.Load(), a.active())
	}

	// A crashed container goes on at once, another pod of that name does not.
	within(t, 400*time.Millisecond, a.pod(t, "p-1", "b").Acquire)
	if d := within(t, 3*time.Second, a.pod(t, "p-1", "c").Acquire); d < 800*time.Millisecond {
		t.Errorf("took over from a namesake after %v", d)
	}
}

func TestRelease(t *testing.T) {
	a := &apiServer{labels: map[string]any{}}
	first, second := a.pod(t, "p-0", "a"), a.pod(t, "p-1", "b")
	if d := within(t, 3*time.Second, first.Acquire); d < 800*time.Millisecond {
		t.Errorf("did not wait for a pod without a lease: %v", d)
	}
	first.Release()
	if first.Check() == nil {
		t.Error("still allowed to write")
	}
	within(t, 400*time.Millisecond, second.Acquire)
	first.Release() // not ours any more
	defer func() {  // nobody has been there for long
		second.Release()
		a.lease["spec"].(map[string]any)["renewTime"] = time.Now().Add(-time.Hour).UTC().Format(timeFormat)
		if d := within(t, 3*time.Second, first.Acquire); d < 800*time.Millisecond {
			t.Errorf("did not wait: %v", d)
		}
	}()
	if second.Check() != nil || a.active() != "p-1" || a.lease["spec"].(map[string]any)["holderIdentity"] != "p-1_b" {
		t.Errorf("active %q, lease %v", a.active(), a.lease)
	}
}

// Many at once: never two.
func TestOnlyOne(t *testing.T) {
	a := &apiServer{labels: map[string]any{}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var leaders, terms atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		p := a.pod(t, "p-"+strconv.Itoa(i), "x")
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p.Acquire(ctx) == nil {
				if leaders.Add(1) != 1 {
					t.Error("two leaders")
				}
				terms.Add(1)
				term, stop := context.WithTimeout(ctx, 100*time.Millisecond)
				if err := p.Keep(term); err != nil {
					t.Error(err)
				}
				stop()
				leaders.Add(-1)
				p.Release()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	wg.Wait()
	if terms.Load() < 5 {
		t.Errorf("only %d terms", terms.Load())
	}
}
