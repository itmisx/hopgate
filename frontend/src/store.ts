import { computed, reactive, ref, watch } from 'vue';
import { confirmAction, dismissAll } from './dialogs';
import { t, tr } from './i18n';

/** The console's path on the server. */
export const base = import.meta.env.BASE_URL;

// Comes with the page and has to accompany every request. Pages of web services
// share our origin; without it their scripts cannot use the API.
export let token = document.querySelector<HTMLMetaElement>('meta[name=token]')?.content ?? '';

export function api(path: string, init: RequestInit = {}, headers: Record<string, string> = {}) {
  return fetch(`${base}api/${path}`, { ...init, headers: { ...headers, 'X-HopGate-Token': token } });
}

/** Empty: a type that this version doesn't know. */
export type ServiceType = '' | 'web' | 'ssh' | 'terminal' | 'mysql' | 'postgres' | 'k8s';

/** What roles allow. See permissions.ts for their names. */
export type Permission =
  | 'web.use' | 'terminal.open' | 'terminal.write' | 'terminal.delete' | 'files.read' | 'files.write' | 'files.delete'
  | 'sql.read' | 'sql.write' | 'sql.delete' | 'k8s.read' | 'k8s.secrets' | 'k8s.write' | 'k8s.delete'
  | 'services.manage' | 'clusters.manage' | 'recordings.view' | 'audit.view';

export interface Service {
  name: string;
  type: ServiceType;
  target: string;
  /** False if the user may only manage it. */
  usable: boolean;
  /** This cluster needs an upgrade, to use the service or to know all of its settings. */
  outdated?: boolean;
  /** Present if it was added in the console and the user may edit it. */
  settings?: ServiceForm;
  /** Who may use it, for those who manage services. None means everyone. */
  allowedRoles?: string[];
  /** A host key is remembered and the user may reset it. */
  hostKey?: boolean;
}

export type SSHAuth = 'password' | 'key' | 'ask';

/** A service of this cluster as edited in the console. */
export interface ServiceForm {
  name: string;
  type: 'web' | 'ssh' | 'shell' | 'mysql' | 'postgres' | 'k8s';
  target: string;
  hostHeader: string;
  insecureSkipVerify: boolean;
  /** ssh only; ask: users enter their own login every time. */
  auth: SSHAuth;
  username: string;
  password?: string;
  privateKey?: string;
  /** mysql and postgres only */
  database: string;
  /** k8s only */
  kubeconfig?: string;
  /** Empty means everyone. */
  allowedRoles: string[] | null;
}

export interface Link {
  /** in: the other cluster connects to us; out: we connect to it. */
  direction: 'in' | 'out';
  managed: boolean;
  enabled: boolean;
  online: boolean;
  since?: string;
  address?: string;
  error?: string;
  /** The cluster that accepts the link may manage the services of the other. */
  allowManage?: boolean;
}

export interface Cluster {
  name: string;
  self: boolean;
  online: boolean;
  /** Of the program, if known. */
  version?: string;
  services: Service[];
  links: Link[];
}

export interface TerminalTab {
  id: number;
  cluster: string;
  service: string;
  type: Exclude<ServiceType, 'web'> | 'recording';
  /** A recording that is played. */
  recording?: { id: string; user: string; /** Where to start, instead of at the beginning. */ at?: string };
  /** A shell in a container of a k8s service. */
  pod?: { namespace: string; name: string; container: string };
  /** The owning cluster logs in by itself, nothing to ask the user. */
  direct: boolean;
  live: boolean;
  /** Has changes that would be lost with the page. */
  dirty?: boolean;
  /** Where to continue after an interruption. */
  session?: {
    id: string;
    /** Bytes of a terminal, otherwise messages, received so far. */
    got: number;
    /** Messages sent so far. */
    sent: number;
    /** The page has been loaded again and shows nothing yet. */
    fresh?: boolean;
  };
  size?: { cols: number; rows: number };
  /* databases only */
  sql?: string;
  nextId?: number;
  /** sent: number of the message that started it; starts: see goTo. */
  running?: { id: number; sent: number; starts?: number[] };
}

export const session = reactive({ loaded: false, username: '', method: '', askChange: false, totp: false, admin: false, permissions: [] as Permission[], cluster: '', expiresIn: Infinity, renewable: false });
/** Whether the user has a permission. The server checks it as well. */
export const can = (p: Permission) => session.permissions.includes(p);
export const clusters = ref<Cluster[]>([]);
export const offline = ref(false);

/** Open terminals. They stay connected while other tabs are shown. */
export const tabs = ref<TerminalTab[]>([]);
/** 0 is the console itself. */
export const activeTab = ref(0);

export const services = computed(() =>
  clusters.value.flatMap((n) => n.services.map((s) => ({ ...s, cluster: n.name, key: `${n.name}/${s.name}` }))),
);

/** Clusters whose services we may add and change, this one first. */
export const manageable = computed(() =>
  !can('services.manage') ? [] : clusters.value.filter((c) => c.self || c.links.some((l) => l.direction === 'in' && l.online && l.allowManage)).map((c) => c.name),
);

let nextId = 1;
/** What was in the editor when the tab of a database was closed. */
let drafts: Record<string, string> = {};
const draftKey = (t: TerminalTab) => `${t.cluster}/${t.service}`;

export interface Executed { sql: string; time: number }
/** What the user has executed in each database, latest first. Kept like drafts, because it may contain passwords. */
const executed = ref<Record<string, Executed[]>>({});
export const historyOf = (t: TerminalTab) => executed.value[draftKey(t)] ?? [];
export function remember(t: TerminalTab, sql: string) {
  if (sql.length > 20_000) return; // a whole script; there is little room
  executed.value[draftKey(t)] = [{ sql, time: Date.now() }, ...historyOf(t).filter((e) => e.sql !== sql)].slice(0, 50);
}
export function forget(t: TerminalTab) { delete executed.value[draftKey(t)]; }

/** Files being uploaded in tabs. */
export const uploading = ref(0);

// Tabs outlive a reload of the page. This is not in localStorage, because every
// window has its own tabs.
let saving = 0;
function save() {
  clearTimeout(saving);
  saving = 0;
  if (!session.username) return;
  try {
    sessionStorage.setItem('tabs', JSON.stringify({
      user: session.username, active: activeTab.value, nextId, drafts, executed: executed.value, tabs: tabs.value.map((t) => ({ ...t, live: false, dirty: false })),
    }));
  } catch { /* full, or not allowed */ }
}
watch([tabs, activeTab, executed], () => { saving ||= window.setTimeout(save, 1000); }, { deep: true });
window.addEventListener('pagehide', save);

function restore() {
  try {
    const s = JSON.parse(sessionStorage.getItem('tabs') ?? 'null');
    if (s?.user !== session.username) {
      drafts = {};
      executed.value = {};
      sessionStorage.removeItem('tabs');
      return;
    }
    nextId = s.nextId;
    drafts = s.drafts;
    executed.value = s.executed ?? {};
    tabs.value = s.tabs.map((t: TerminalTab) => ({ ...t, session: t.session && { ...t.session, fresh: true } }));
    activeTab.value = s.active;
  } catch { /* start without */ }
}

export function openTab(t: Omit<TerminalTab, 'id' | 'live'>) {
  const tab: TerminalTab = { ...t, id: nextId++, live: false };
  if (tab.type === 'mysql' || tab.type === 'postgres') tab.sql = drafts[draftKey(tab)];
  tabs.value.push(tab);
  activeTab.value = tab.id;
}
export function openTerminal(cluster: string, s: Service) {
  if (s.type !== 'web') openTab({ cluster, service: s.name, type: s.type, direct: s.type !== 'ssh' });
}
/** What was done to files outside the shell. */
export interface FileAction { action: string; path: string; bytes: number; time: string; failed: boolean }
export interface Recording {
  id: string;
  user: string;
  cluster: string;
  service: string;
  type?: string;
  remote: string;
  start: string;
  end?: string;
  live: boolean;
  /** There was no terminal, so there is nothing to replay. */
  filesOnly?: boolean;
  files?: FileAction[];
}
export async function recordingInfo(id: string): Promise<Recording> {
  const res = await api(`recordings/${encodeURIComponent(id)}/info`);
  if (!res.ok) throw new Error();
  return res.json();
}
/** Plays a recording, in the tab that already shows it if there is one. */
export function openRecording(cluster: string, service: string, recording: NonNullable<TerminalTab['recording']>) {
  const i = tabs.value.findIndex((t) => t.recording?.id === recording.id);
  // Always a new one: a session that is still running has more to show by now.
  const tab: TerminalTab = { id: nextId++, cluster, service, type: 'recording', recording, direct: true, live: false };
  tabs.value.splice(i < 0 ? tabs.value.length : i, i < 0 ? 0 : 1, tab);
  activeTab.value = tab.id;
}
export const tabTitle = (t: TerminalTab) => t.pod?.name ?? (t.recording ? `${t.recording.user} · ${t.service}` : t.service);
export const tabQuery = (t: TerminalTab) => {
  const q = new URLSearchParams({ cluster: t.cluster, service: t.service });
  if (t.pod) {
    q.set('namespace', t.pod.namespace);
    q.set('pod', t.pod.name);
    q.set('container', t.pod.container);
  }
  return q;
};

export async function closeTab(tab: TerminalTab) {
  const warning = {
    terminal: t('正在运行的程序将被终止。'), ssh: t('正在运行的程序将被终止。'),
    mysql: t('正在执行的语句将被中止，未提交的事务将被回滚。'), postgres: t('正在执行的语句将被中止，未提交的事务将被回滚。'), k8s: '', recording: '', '': '',
  }[tab.type];
  const title = t('关闭 {0}', tabTitle(tab));
  if (tab.dirty && !await confirmAction(title, t('修改尚未保存，关闭后将丢失。'), t('关闭'), true)) return;
  if ((tab.live || tab.running) && warning && !await confirmAction(title, warning, t('关闭'))) return;
  if (tab.sql?.trim()) drafts[draftKey(tab)] = tab.sql;
  const i = tabs.value.findIndex((t) => t.id === tab.id);
  if (i < 0) return; // gone while the user was asked
  tabs.value.splice(i, 1);
  if (activeTab.value === tab.id) activeTab.value = tabs.value[Math.max(0, i - 1)]?.id ?? 0;
}

function signedOut() {
  save(); // for the next login
  dismissAll();
  session.username = '';
  clusters.value = [];
  tabs.value = [];
  activeTab.value = 0;
}

let lastUser = '';

export async function refresh() {
  try {
    const res = await api('me');
    if (!res.ok && res.status !== 401) throw new Error('unexpected status');
    const me = res.ok ? await res.json() : undefined;
    if (me && lastUser && me.username !== lastUser) {
      // Start over, so that nothing the previous user has seen is left.
      location.replace(base);
      return;
    }
    if (me) lastUser = me.username;
    if (!me) {
      signedOut();
    } else if (!me.askChangePassword) {
      const list = await api('clusters');
      if (!list.ok) throw new Error('unexpected status');
      // Somebody who came for a service was sent here to log in first.
      const next = new URLSearchParams(location.search).get('next');
      if (next && new URL(next, location.origin).origin === location.origin) {
        location.replace(next);
        return;
      }
      clusters.value = await list.json();
    }
    const before = session.username;
    if (me) Object.assign(session, { username: me.username, method: me.method, askChange: me.askChangePassword, totp: me.totp, admin: me.admin, permissions: me.permissions, cluster: me.cluster, expiresIn: me.expiresIn, renewable: me.renewable });
    if (!before && session.username) restore();
    offline.value = false;
    session.loaded = true;
  } catch {
    offline.value = true;
  }
}

/** Sends a file, reporting how much has gone out. */
export function sendFile(path: string, file: File, onProgress: (sent: number) => void) {
  const xhr = new XMLHttpRequest(); // fetch has no upload progress
  const done = new Promise<{ status: number; error?: string }>((resolve) => {
    xhr.upload.onprogress = (e) => onProgress(e.loaded);
    xhr.onload = () => resolve(xhr.status < 300 ? { status: xhr.status } : { status: xhr.status, error: tr(xhr.responseText.trim()) || t('上传失败') });
    xhr.onerror = () => resolve({ status: 0, error: t('传输中断') });
    xhr.onabort = () => resolve({ status: 0, error: t('已取消') });
  });
  xhr.open('PUT', `${base}api/${path}`);
  xhr.setRequestHeader('X-HopGate-Token', token);
  xhr.setRequestHeader('Content-Type', 'application/octet-stream');
  xhr.send(file);
  return { done, cancel: () => xhr.abort() };
}

export const fileSize = (n: number) => {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  for (; n >= 1024 && i < units.length - 1; i++) n /= 1024;
  return `${i ? n.toFixed(1) : n} ${units[i]}`;
};

/** Sends JSON. On failure, error holds the text to show. */
export async function send(method: string, path: string, body: object = {}): Promise<{ status: number; error?: string; data?: unknown }> {
  try {
    const res = await api(path, { method, body: JSON.stringify(body) });
    const text = (await res.text()).trim();
    if (!res.ok) return { status: res.status, error: tr(text) || t('操作失败，请重试') };
    const data = text ? JSON.parse(text) : undefined;
    if (path === 'login' && data?.token) token = data.token;
    return { status: res.status, data };
  } catch {
    return { status: 0, error: t('无法连接服务器') };
  }
}

export const post = (path: string, body: object) => send('POST', path, body);

/** Stays logged in without having to do anything else. */
export async function renew() {
  await post('session/renew', {});
  await refresh();
}

export async function logout() {
  if (tabs.value.some((t) => t.live) && !await confirmAction(t('退出登录'), t('所有已打开的标签页将被关闭。'), t('退出登录'))) return;
  try {
    await api('logout', { method: 'POST' });
    token = '';
  } finally {
    await refresh();
    if (!session.username) {
      sessionStorage.removeItem('tabs');
      drafts = {};
      executed.value = {};
    }
  }
}

const savedTheme = localStorage.getItem('theme');
export const theme = ref<'dark' | 'light'>(savedTheme === 'light' ? 'light' : 'dark');
document.documentElement.dataset.theme = theme.value;

export function toggleTheme() {
  theme.value = theme.value === 'dark' ? 'light' : 'dark';
  document.documentElement.dataset.theme = theme.value;
  localStorage.setItem('theme', theme.value);
}
