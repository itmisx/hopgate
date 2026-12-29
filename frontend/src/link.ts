import { base, tabQuery, token, type TerminalTab } from './store';
import { t, tr } from './i18n';

export interface Message { type: string; id?: string; message?: string; resumed?: boolean; reset?: boolean; base?: number; replay?: number; got?: number; filesOnly?: boolean }

interface Handlers {
  /** What to send first in a new session. */
  start: () => object;
  /** Also called when a session was found again; see Message. */
  ready: (m: Message) => void;
  message: (m: any) => void;
  output?: (b: Uint8Array) => void;
  /** The connection is interrupted, the session goes on. */
  lost: () => void;
  /** failed: there never was a session. taken: another window has it now. */
  end: (text: string, why: 'failed' | 'ended' | 'taken') => void;
}

const patience = 5.5 * 60_000; // the server gives up after 5 minutes
const silence = 15_000;
const code = { closed: 4000, taken: 4001 };

/**
 * The connection of a tab to its session. If it breaks, or the page is loaded
 * again, it finds the session again and catches up with what was missed. See
 * attach.go for the other side.
 */
export function openLink(tab: TerminalTab, on: Handlers) {
  let ws: WebSocket | undefined;
  let unsent: { n: number; data: string }[] = []; // or not known to have arrived
  let retry = 0; // timer
  let tries = 0;
  let lostAt = 0;
  let asked = 0; // when the oldest unanswered ping was sent
  let acks = 0; // timer
  const counted = !on.output; // the session consists of messages

  const saved = () => tab.session;
  const json = (m: object) => { if (ws?.readyState === WebSocket.OPEN) ws.send(JSON.stringify(m)); };

  function drop(closeCode?: number) {
    clearTimeout(retry);
    clearTimeout(acks);
    retry = acks = 0;
    const old = ws;
    ws = undefined;
    old?.close(closeCode);
  }
  function finish(text: string, why: 'failed' | 'ended' | 'taken') {
    drop();
    if (why !== 'taken') {
      tab.session = undefined;
      unsent = [];
    }
    on.end(text, why);
  }

  function dial() {
    clearTimeout(retry);
    retry = 0;
    const resume = saved();
    const q = resume ? new URLSearchParams({ resume: resume.id, from: String(resume.fresh ? -1 : resume.got) }) : tabQuery(tab);
    const sock = new WebSocket(`${location.origin.replace(/^http/, 'ws')}${base}api/terminal?${q}`, ['hopgate', token]);
    sock.binaryType = 'arraybuffer';
    ws = sock;
    asked = Date.now(); // it has to say something in time
    sock.onopen = () => {
      asked = resume ? Date.now() : 0; // people may take their time to log in
      if (!resume) sock.send(JSON.stringify(on.start()));
    };
    sock.onmessage = ({ data }) => {
      if (ws !== sock) return;
      if (typeof data !== 'string') {
        const b = new Uint8Array(data);
        if (saved()) saved()!.got += b.length;
        on.output?.(b);
        return;
      }
      const m: Message = JSON.parse(data);
      if (m.message) m.message = tr(m.message);
      switch (m.type) {
        case 'ready': ready(m); break;
        case 'pong': asked = 0; confirmed(m.got ?? 0); break;
        case 'gone': case 'exit': finish(m.message ?? '', 'ended'); break;
        case 'error': finish(m.message ?? t('连接失败'), saved() ? 'ended' : 'failed'); break;
        default:
          if (counted && saved()) {
            saved()!.got++;
            acks ||= window.setTimeout(() => { acks = 0; if (saved()) json({ type: 'ack', got: saved()!.got }); }, 200);
          }
          on.message(m);
      }
    };
    sock.onclose = (e) => {
      if (ws !== sock) return;
      if (e.code === code.taken) finish(t('会话已在其他窗口中打开'), 'taken');
      else if (!saved()) finish(t('连接失败，请确认集群在线'), 'failed');
      else lost();
    };
  }

  function ready(m: Message) {
    asked = tries = lostAt = 0;
    if (!m.resumed) tab.session = { id: m.id!, got: 0, sent: 0 };
    const s = saved()!;
    const fresh = s.fresh;
    s.fresh = false;
    if (m.resumed) s.got = m.base ?? 0;
    // What a previous page could not send is gone with it, and another window may
    // have sent more than we know.
    if (fresh || (m.got ?? 0) > s.sent) s.sent = m.got ?? 0;
    if (m.resumed && counted) {
      confirmed(m.got ?? 0);
      for (const u of unsent) ws!.send(u.data);
    }
    on.ready({ ...m, reset: m.reset || fresh });
  }
  function confirmed(n: number) { unsent = unsent.filter((u) => u.n > n); }

  function lost() {
    drop();
    if (!lostAt) {
      lostAt = Date.now();
      on.lost();
    }
    if (Date.now() - lostAt > patience) {
      finish(t('连接已断开'), 'ended');
      return;
    }
    retry = window.setTimeout(dial, [300, 1000, 2000, 3000][tries++] ?? 5000);
  }

  const heartbeat = window.setInterval(() => {
    if (!ws) return;
    if (asked && Date.now() - asked > silence) {
      if (saved()) lost();
      return;
    }
    if (saved() && !asked && ws.readyState === WebSocket.OPEN) {
      asked = Date.now();
      json({ type: 'ping', got: saved()!.got });
    }
  }, 5000);
  const hurry = () => {
    if (retry && document.visibilityState === 'visible') dial();
  };
  // Timers sleep with the computer, which says nothing about the connection.
  const awake = () => { if (document.visibilityState === 'visible' && ws && saved() && asked) asked = Date.now(); };
  window.addEventListener('online', hurry);
  document.addEventListener('visibilitychange', hurry);
  document.addEventListener('visibilitychange', awake);

  return {
    connect() {
      drop();
      tries = lostAt = 0;
      dial();
    },
    /** Messages of a counted session arrive exactly once, however often the connection breaks. */
    send(m: object) {
      const s = saved();
      if (!counted || !s) {
        json(m);
        return;
      }
      const data = JSON.stringify(m);
      unsent.push({ n: ++s.sent, data });
      if (ws?.readyState === WebSocket.OPEN && !lostAt) ws.send(data);
    },
    sendBytes(b: Uint8Array) { if (ws?.readyState === WebSocket.OPEN) ws.send(b as Uint8Array<ArrayBuffer>); },
    /** Gives up before there is a session. */
    abandon: () => drop(),
    /** Ends the session for good. */
    close() {
      clearInterval(heartbeat);
      window.removeEventListener('online', hurry);
      document.removeEventListener('visibilitychange', hurry);
      document.removeEventListener('visibilitychange', awake);
      drop(code.closed);
    },
  };
}
