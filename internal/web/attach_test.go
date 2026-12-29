package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type page struct {
	t   *testing.T
	ctx context.Context
	ws  *websocket.Conn
	got int64
}

func (e *env) resume(ctx context.Context, id string, from int64) (*page, termMsg) {
	e.t.Helper()
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("%s/api/terminal?resume=%s&from=%d", e.con, id, from), &websocket.DialOptions{
		HTTPClient: &http.Client{Jar: e.client.Jar, Transport: e.client.Transport}, HTTPHeader: http.Header{"Origin": {e.base}}, Subprotocols: []string{terminalProtocol, e.token},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	p := &page{e.t, ctx, ws, 0}
	m := p.message("")
	p.got = m.Base
	return p, m
}

func (p *page) message(typ string) (m termMsg) {
	p.t.Helper()
	kind, b, err := p.ws.Read(p.ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	if json.Unmarshal(b, &m); kind != websocket.MessageText || typ != "" && m.Type != typ {
		p.t.Fatalf("got %.200q, want %s", b, typ)
	}
	return m
}

// until reads output up to and including want.
func (p *page) until(want string) string {
	p.t.Helper()
	var out strings.Builder
	for !strings.Contains(out.String(), want) {
		kind, b, err := p.ws.Read(p.ctx)
		if err != nil || kind != websocket.MessageBinary {
			p.t.Fatalf("%v %.200q after %.200q, want %q", err, b, out.String(), want)
		}
		p.got += int64(len(b))
		out.Write(b)
	}
	return out.String()
}

func (p *page) typ(s string) { p.ws.Write(p.ctx, websocket.MessageBinary, []byte(s)) }

func (e *env) open(ctx context.Context, service string) (*page, string) {
	ws := e.term(ctx, service)
	ws.SetReadLimit(-1)
	p := &page{t: e.t, ctx: ctx, ws: ws}
	ws.Write(ctx, websocket.MessageText, []byte(`{"type":"start","cols":80,"rows":24}`))
	return p, p.message("ready").ID
}

func TestResumeTerminal(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, id := e.open(ctx, "local")
	p.typ("stty -echo; X=kept; echo rea''dy\n")
	p.until("ready")

	// What happens meanwhile is delivered exactly once.
	p.typ("sleep 0.5; echo mean''while; echo do''ne\n")
	time.Sleep(100 * time.Millisecond)
	p.ws.CloseNow()
	time.Sleep(time.Second)
	p2, m := e.resume(ctx, id, p.got)
	if !m.Resumed || m.Reset || m.Replay == 0 {
		t.Errorf("ready %+v", m)
	}
	if out := p2.until("done"); strings.Count(out, "meanwhile") != 1 || strings.Contains(out, "ready") {
		t.Errorf("output %q", out)
	}
	p2.typ("echo $X\n")
	p2.until("kept")

	// A reloaded page has nothing yet and takes over from the other one.
	p3, m := e.resume(ctx, id, -1)
	if !m.Reset {
		t.Errorf("ready %+v", m)
	}
	if out := p3.until("kept"); !strings.Contains(out, "ready") || !strings.Contains(out, "meanwhile") {
		t.Errorf("replay %q", out)
	}
	for {
		if _, _, err := p2.ws.Read(ctx); err != nil {
			if websocket.CloseStatus(err) != closedTaken {
				t.Errorf("old page: %v", err)
			}
			break
		}
	}

	// More output than is kept.
	p3.ws.CloseNow()
	p4, _ := e.resume(ctx, id, p3.got)
	p4.typ("sleep 0.3; seq 1 600000; echo do''ne2\n")
	time.Sleep(100 * time.Millisecond)
	p4.ws.CloseNow()
	time.Sleep(3 * time.Second)
	p5, m := e.resume(ctx, id, p4.got)
	if !m.Reset || m.Replay > 2*tailSize {
		t.Errorf("ready %+v", m)
	}
	out := p5.until("done2")
	first, _, _ := strings.Cut(out, "\r\n")
	if len(first) != 6 || !strings.Contains(out, "\r\n600000\r\n") {
		t.Errorf("starts with %q", first)
	}

	// The end is also reported to those who come back.
	p5.typ("sleep 0.3; exit 7\n")
	time.Sleep(100 * time.Millisecond)
	p5.ws.CloseNow()
	time.Sleep(time.Second)
	p6, _ := e.resume(ctx, id, p5.got)
	for {
		kind, b, err := p6.ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.MessageText {
			if !strings.Contains(string(b), "7") {
				t.Errorf("end %s", b)
			}
			break
		}
	}
	waitFor(t, func() bool {
		f := &e.handler.Load().files
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.terms[id] == nil
	})
	if _, m := e.resume(ctx, id, 0); m.Type != "gone" {
		t.Errorf("after the end: %+v", m)
	}
}

func TestResumeLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.handler.Load().resumeTime = 700 * time.Millisecond
	e.login()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	p, id := e.open(ctx, "local")
	p.ws.CloseNow()
	time.Sleep(300 * time.Millisecond)
	p, m := e.resume(ctx, id, 0)
	if m.Type != "ready" {
		t.Fatalf("%+v", m)
	}
	time.Sleep(time.Second) // the time only counts while nobody is there
	p.typ("echo al''ive\n")
	p.until("alive")
	p.ws.CloseNow()
	time.Sleep(1500 * time.Millisecond)
	if _, m := e.resume(ctx, id, 0); m.Type != "gone" {
		t.Errorf("too late: %+v", m)
	}

	// Another login has no access, not even of the same user.
	_, id = e.open(ctx, "local")
	sess := &session{user: "admin", admin: true}
	sid := e.handler.Load().auth.add(sess)
	if e.handler.Load().files.term(id, sess) != nil || e.handler.Load().auth.session(sid) != sess {
		t.Error("found by another login")
	}
}

// Messages, unlike terminal output, are never dropped, and input that arrived
// is reported so that it isn't sent twice.
func TestResumeMessages(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	e.login()
	s := e.handler.Load()
	var sess *session
	s.auth.mu.Lock()
	for _, x := range s.auth.sessions {
		sess = x
	}
	s.auth.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// A session that is not tied to a service: the terminal's opening provides
	// the first WebSocket.
	tm := &webTerm{id: newID(), sess: sess}
	tm.ctx, tm.cancel = context.WithCancel(sess.ctx)
	defer tm.cancel()
	tm.att.wait = time.Minute
	defer s.files.register(tm)()
	inputs := make(chan string, 100)
	started := make(chan error, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		tm.ws = ws
		started <- tm.live(termMsg{Type: "ready", ID: tm.id}, true, func(_ websocket.MessageType, b []byte) { inputs <- string(b) })
		<-tm.ctx.Done()
	})
	lis := listen(t)
	hs := &http.Server{Handler: mux}
	go hs.Serve(lis)
	defer hs.Close()
	ws, _, err := websocket.Dial(ctx, "ws://"+lis.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &page{t: t, ctx: ctx, ws: ws}
	p.message("ready")
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	text := func(p *page, s string) { p.ws.Write(ctx, websocket.MessageText, []byte(s)) }
	push := func(n int) { tm.push([]byte(fmt.Sprintf(`{"type":"m%d"}`, n))) }
	text(p, `{"op":"a"}`)
	<-inputs
	push(0)
	push(1)
	p.message("m0")
	text(p, `{"type":"ack","got":1}`)
	p.ws.CloseNow() // m1 was not confirmed
	push(2)
	p, m := e.resume(ctx, tm.id, 1)
	if m.Got != 1 || m.Base != 1 || m.Replay != 2 || m.Reset {
		t.Errorf("ready %+v", m)
	}
	p.message("m1")
	p.message("m2")
	text(p, `{"op":"b"}`)
	if got := <-inputs; got != `{"op":"b"}` {
		t.Errorf("input %s", got)
	}
	text(p, `{"type":"ping","got":3}`)
	if m := p.message("pong"); m.Got != 2 {
		t.Errorf("pong %+v", m)
	}

	// Too much unconfirmed holds up the sender instead of using more memory.
	big := []byte(`{"type":"big","x":"` + strings.Repeat("x", 5<<20) + `"}`)
	sent := make(chan int, 10)
	go func() {
		for i := range 5 {
			tm.push(big)
			sent <- i
		}
	}()
	for range 4 {
		p.message("big")
		<-sent
	}
	select {
	case <-sent:
		t.Error("not held up")
	case <-time.After(300 * time.Millisecond):
	}
	text(p, `{"type":"ack","got":7}`)
	p.message("big")
	<-sent
}
