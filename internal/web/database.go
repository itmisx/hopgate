package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/itmisx/hopgate/internal/database"
)

// open starts a session that is not a terminal. Its recording shows what the
// user did, one line after the other.
func (t *webTerm) open() error {
	return t.record(120, 30)
}

// note adds text to the recording. Failing to do so ends the session.
func (t *webTerm) note(text string) error {
	err := t.rec.output([]byte(strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", "\r\n") + "\r\n"))
	if errors.Is(err, errRecordingFull) {
		t.full.Store(true)
		return err // the caller ends the session with this message
	}
	if err != nil {
		t.cancel()
		return fmt.Errorf("无法保存会话记录：%w", err)
	}
	return nil
}

// runDatabase relays messages of a database session, which the owning cluster
// has already logged in to, and records the statements without their results.
func (s *Server) runDatabase(t *webTerm, clusterName, name string) error {
	ctx, cancel := context.WithTimeout(t.ctx, 25*time.Second)
	defer cancel()
	if _, err := t.recv(ctx); err != nil {
		return err
	}
	conn, err := s.cluster.DialDatabase(ctx, clusterName, name, t.sess.denied(sqlWrite, sqlDelete))
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := t.open(); err != nil {
		return err
	}
	defer t.rec.close()
	defer t.register()()
	defer context.AfterFunc(t.ctx, func() { conn.Close() })()
	scripts := sqlScripts{t: t, open: map[int]bool{}, running: map[int]database.Request{}}
	defer scripts.end()
	enc := json.NewEncoder(conn)
	if err := t.live(termMsg{Type: "ready", ID: t.id}, true, func(_ websocket.MessageType, b []byte) {
		t.sess.touch()
		var r database.Request
		if json.Unmarshal(b, &r) != nil {
			return
		}
		if !scripts.begin(r.ID) {
			conn.Close()
			return
		}
		var err error
		switch r.Op {
		case "run":
			from := ""
			if r.Offset > 0 {
				from = fmt.Sprintf("（翻页，从第 %d 行起）", r.Offset+1)
			}
			if err = t.note("> " + from + r.SQL); err == nil {
				scripts.start(r)
			}
		case "cancel":
			err = t.note("^C")
		case "connect":
			err = t.note("> 切换到数据库 " + r.Database)
			t.audit(auditEvent{Action: auditSQLUse, Detail: r.Database})
		}
		if err != nil || enc.Encode(r) != nil {
			conn.Close()
		}
	}); err != nil {
		return err
	}
	for dec := database.NewDecoder(conn); ; {
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return t.exit("连接已断开")
		}
		var r database.Response
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		scripts.answer(r)
		if r.Type == "result" && r.Result != nil {
			text := fmt.Sprintf("(%d 行，%d 毫秒)", r.Result.Affected, r.Result.Millis)
			if r.Result.Error != "" {
				text = "错误：" + r.Result.Error
			}
			if err := t.note(text); err != nil {
				return t.exit(err.Error())
			}
		}
		if err := t.push(raw); err != nil {
			return err
		}
	}
}

// sqlScripts adds statements to the audit log as their results arrive.
type sqlScripts struct {
	t       *webTerm
	mu      sync.Mutex
	open    map[int]bool // requests without an answer
	running map[int]database.Request
}

// begin is false if there is no answer yet to an earlier request with the same
// number. The answer to one could be taken for that to the other, and a
// statement would be missing in the log.
func (s *sqlScripts) begin(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[id] {
		return false
	}
	s.open[id] = true
	return true
}

func (s *sqlScripts) start(r database.Request) {
	if strings.TrimSpace(r.SQL) == "" {
		return // the console only asks for the current database
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running[r.ID] = r
}

func (s *sqlScripts) answer(r database.Response) {
	s.mu.Lock()
	script, ok := s.running[r.ID]
	if r.Type != "result" {
		delete(s.running, r.ID)
		delete(s.open, r.ID)
	}
	s.mu.Unlock()
	switch {
	case !ok:
	case r.Type == "result" && r.Result != nil:
		e := auditEvent{Action: auditSQL, Detail: r.Result.SQL, Result: fmt.Sprintf("%d 行，%d 毫秒", r.Result.Affected, r.Result.Millis)}
		if r.Result.Error != "" {
			e.Result, e.Failed = r.Result.Error, true
		} else if script.Offset > 0 {
			e.Result = fmt.Sprintf("翻页，从第 %d 行起，%s", script.Offset+1, e.Result)
		}
		s.t.audit(e)
	case r.Error != "":
		s.t.audit(auditEvent{Action: auditSQL, Detail: script.SQL, Result: r.Error, Failed: true})
	}
}

// end adds scripts whose outcome will never be known.
func (s *sqlScripts) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.running {
		s.t.audit(auditEvent{Action: auditSQL, Detail: r.SQL, Result: "会话在执行完成前结束，结果未知", Failed: true})
	}
}
