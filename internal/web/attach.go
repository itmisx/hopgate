package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// resumeTime is how long a session waits for a browser that went away.
	resumeTime = 5 * time.Minute
	// tailSize is how much terminal output is kept for browsers that come back.
	tailSize = 1 << 20
	// queueSize is how many bytes of messages may wait for confirmation.
	queueSize = 16 << 20

	// Close codes of the WebSocket.
	closedByUser = 4000 // from the browser: end the session, don't wait
	closedTaken  = 4001 // to the browser: the session continues in another window
)

// attachment connects a running session to whichever WebSocket the browser has
// at the moment. Without one the session goes on for resumeTime.
//
// A terminal's output is a stream of bytes. Its end is kept, so that a browser
// gets what it missed, or fills its screen again after a page reload. All other
// sessions send messages, which are kept until the browser confirms them. Their
// input is counted, so that nothing gets lost or is done twice.
type attachment struct {
	messages bool
	hello    termMsg // ready
	input    func(typ websocket.MessageType, b []byte)
	wait     time.Duration

	attaching sync.Mutex // one at a time
	out       sync.Mutex // held while sending output

	mu        sync.Mutex
	ws        *websocket.Conn // nil while the browser is away
	gone      *time.Timer     // ends the session
	got       int64           // messages received
	final     *termMsg
	delivered chan struct{} // closed once final has been sent

	tail   []byte
	sent   int64 // bytes of output so far; tail is the end of them
	redraw bool  // the screen could not be restored completely

	queue     [][]byte
	queued    int   // bytes
	confirmed int64 // messages before queue
	space     *sync.Cond
}

// live starts serving the browser that opened the session.
func (t *webTerm) live(hello termMsg, messages bool, input func(websocket.MessageType, []byte)) error {
	a := &t.att
	a.messages, a.hello, a.input, a.delivered = messages, hello, input, make(chan struct{})
	a.space = sync.NewCond(&a.mu)
	context.AfterFunc(t.ctx, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.gone != nil {
			a.gone.Stop()
		}
		a.space.Broadcast()
	})
	if err := t.send(hello); err != nil {
		return err
	}
	a.mu.Lock()
	a.ws = t.ws
	a.mu.Unlock()
	go t.serve(t.ws)
	return nil
}

// serve handles what comes from one WebSocket until it closes.
func (t *webTerm) serve(ws *websocket.Conn) {
	go t.keepAlive(ws)
	a := &t.att
	for {
		typ, b, err := ws.Read(t.ctx)
		if err != nil {
			t.detach(ws, websocket.CloseStatus(err) == closedByUser)
			return
		}
		if typ == websocket.MessageText {
			var c struct {
				Type string
				Got  int64
			}
			_ = json.Unmarshal(b, &c)
			switch c.Type {
			case "ping": // browsers cannot send real ones
				a.confirm(c.Got)
				a.mu.Lock()
				pong, _ := json.Marshal(termMsg{Type: "pong", Got: a.got})
				a.mu.Unlock()
				_ = ws.Write(t.ctx, websocket.MessageText, pong)
				continue
			case "ack":
				a.confirm(c.Got)
				continue
			}
		}
		a.mu.Lock()
		current := a.ws == ws
		if current {
			a.got++
		}
		a.mu.Unlock()
		if !current {
			return // whatever is left will be sent again to the new one
		}
		a.input(typ, b)
	}
}

func (a *attachment) confirm(n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for len(a.queue) > 0 && a.confirmed < n {
		a.queued -= len(a.queue[0])
		a.queue[0] = nil
		a.queue = a.queue[1:]
		a.confirmed++
	}
	a.space.Broadcast()
}

// detach gives up a WebSocket. end is set if the user closed the tab.
func (t *webTerm) detach(ws *websocket.Conn, end bool) {
	ws.CloseNow()
	a := &t.att
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ws == ws {
		a.ws = nil
		a.gone = time.AfterFunc(a.wait, t.cancel)
	}
	if end && a.ws == nil {
		t.cancel()
	}
}

// attach continues the session on another WebSocket. from is how much the
// browser already has: bytes of a terminal, otherwise messages. If it is
// negative, the browser has nothing.
func (t *webTerm) attach(ws *websocket.Conn, from int64) {
	a := &t.att
	a.attaching.Lock()
	defer a.attaching.Unlock()
	a.mu.Lock()
	old := a.ws
	a.ws = nil
	a.mu.Unlock()
	if old != nil {
		if a.out.TryLock() {
			a.out.Unlock()
			go old.Close(closedTaken, "")
		} else {
			old.CloseNow() // stuck in the middle of sending
		}
	}
	a.out.Lock()
	defer a.out.Unlock()

	a.mu.Lock()
	hello, final := a.hello, a.final
	hello.Resumed, hello.Got = true, a.got
	var data [][]byte
	typ := websocket.MessageBinary
	if a.messages {
		typ = websocket.MessageText
		skip := from - a.confirmed
		if hello.Reset = skip < 0 || skip > int64(len(a.queue)); hello.Reset {
			skip = 0
		}
		data = slices.Clone(a.queue[skip:])
		hello.Base, hello.Replay = a.confirmed+skip, int64(len(data))
	} else {
		start := a.sent - int64(len(a.tail))
		rest := a.tail
		if hello.Reset = from < start || from > a.sent; !hello.Reset {
			rest = rest[from-start:]
		} else if start > 0 {
			// Begin with a whole line, not inside of an escape sequence.
			rest = rest[bytes.IndexByte(rest, '\n')+1:]
			a.redraw = true
		}
		hello.Base, hello.Replay = a.sent-int64(len(rest)), int64(len(rest))
		if len(rest) > 0 {
			data = [][]byte{bytes.Clone(rest)}
		}
	}
	a.mu.Unlock()

	// Errors show up in serve.
	send := func(m termMsg) error {
		b, _ := json.Marshal(m)
		return ws.Write(t.ctx, websocket.MessageText, b)
	}
	err := send(hello)
	for _, b := range data {
		if err == nil {
			err = ws.Write(t.ctx, typ, b)
		}
	}
	told := err == nil && final != nil && send(*final) == nil
	a.mu.Lock()
	a.ws = ws
	if told {
		a.final = nil
		close(a.delivered)
	}
	if a.gone != nil {
		a.gone.Stop()
	}
	a.mu.Unlock()
}

// output sends terminal output. It blocks while the browser is slow, which
// pauses the remote program. While the browser is away, the program goes on.
func (t *webTerm) output(p []byte) error {
	a := &t.att
	a.out.Lock()
	defer a.out.Unlock()
	a.mu.Lock()
	a.tail = append(a.tail, p...)
	a.sent += int64(len(p))
	if n := len(a.tail); n > 2*tailSize {
		a.tail = append(a.tail[:0], a.tail[n-tailSize:]...)
	}
	ws := a.ws
	a.mu.Unlock()
	t.deliver(ws, websocket.MessageBinary, p)
	return t.ctx.Err()
}

// push sends a message. It blocks while too many are unconfirmed.
func (t *webTerm) push(b []byte) error {
	a := &t.att
	a.mu.Lock()
	for a.queued > queueSize && t.ctx.Err() == nil {
		a.space.Wait()
	}
	a.mu.Unlock()
	a.out.Lock()
	defer a.out.Unlock()
	a.mu.Lock()
	a.queue = append(a.queue, b)
	a.queued += len(b)
	ws := a.ws
	a.mu.Unlock()
	t.deliver(ws, websocket.MessageText, b)
	return t.ctx.Err()
}

func (t *webTerm) deliver(ws *websocket.Conn, typ websocket.MessageType, b []byte) bool {
	if ws == nil {
		return false
	}
	if ws.Write(t.ctx, typ, b) != nil {
		t.detach(ws, false)
		return false
	}
	return true
}

// finish tells the browser how the session ended, if need be once it is back.
func (t *webTerm) finish(m termMsg) error {
	a := &t.att
	b, _ := json.Marshal(m)
	a.out.Lock()
	a.mu.Lock()
	ws := a.ws
	a.mu.Unlock()
	sent := t.deliver(ws, websocket.MessageText, b)
	if !sent {
		a.mu.Lock()
		a.final = &m
		a.mu.Unlock()
	}
	a.out.Unlock()
	if !sent {
		select {
		case <-a.delivered:
		case <-t.ctx.Done():
		}
	}
	a.mu.Lock()
	ws = a.ws
	a.mu.Unlock()
	if ws != nil {
		ws.Close(websocket.StatusNormalClosure, "")
	}
	return nil
}

// takeRedraw reports once that the program should paint its screen again.
func (a *attachment) takeRedraw() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.redraw
	a.redraw = false
	return r
}

// handleResume brings a browser back to its session.
func (s *Server) handleResume(w http.ResponseWriter, r *http.Request, sess *session) {
	ws, err := websocket.Accept(w, r, acceptOptions)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(readLimit)
	t := s.files.term(r.URL.Query().Get("resume"), sess)
	if t == nil {
		b, _ := json.Marshal(termMsg{Type: "gone", Message: "会话已结束"})
		_ = ws.Write(r.Context(), websocket.MessageText, b)
		ws.Close(websocket.StatusNormalClosure, "")
		return
	}
	from, err := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	if err != nil {
		from = -1
	}
	t.attach(ws, from)
	t.serve(ws)
}

// keepAlive stops proxies from dropping idle connections and detects browsers
// that vanished without closing theirs.
func (t *webTerm) keepAlive(ws *websocket.Conn) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(t.ctx, 20*time.Second)
			err := ws.Ping(ctx)
			cancel()
			if err != nil {
				t.detach(ws, false)
				return
			}
		}
	}
}
