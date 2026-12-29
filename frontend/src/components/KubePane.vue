<script setup lang="ts">
import { ArrowLeft, ChevronRight, Ellipsis, FileCode, Plus, RefreshCw, RotateCw, Scaling, ScrollText, SquareTerminal, Trash2 } from 'lucide-vue-next';
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue';
import { parse, parseAllDocuments, stringify } from 'yaml';
import { byGroup, common as allCommon, kindIcon, kindId, kubeClient, kubePath, type Kind } from '../kube';
import { confirmAction } from '../dialogs';
import { useSession } from '../session';
import { can, openTab, type TerminalTab } from '../store';
import CodeEditor from './CodeEditor.vue';
import Modal from './Modal.vue';
import { comma, t } from '../i18n';

interface Meta { name: string; namespace?: string }
interface Row { cells: unknown[]; meta: Meta }

const props = defineProps<{ tab: TerminalTab; active: boolean }>();
const live = defineModel<boolean>('live', { required: true });

const common = allCommon.map((c) => ({ ...c, kinds: c.kinds.filter((k) => k.resource !== 'secrets' || can('k8s.secrets')) }));
const selected = ref<Kind>(common[0].kinds[0]);
const namespace = ref(''); // empty means all
const namespaces = ref<string[]>();
const query = ref('');
const columns = ref<{ name: string; index: number }[]>([]);
const rows = ref<Row[]>();
const more = ref(false);
const loading = ref(false);
const error = ref('');
const note = ref('');
const others = ref<Kind[]>([]);

const { stage, message, id, connect } = useSession(props.tab, {
  ready() {
    live.value = true;
    if (view.value?.mode === 'logs') follow();
    load();
    loadNamespaces();
    kinds().then((all) => {
      const known = new Set(allCommon.flatMap((c) => c.kinds.map(kindId)));
      others.value = all.filter((k) => k.listable && !known.has(kindId(k)) && !(known.add(kindId(k)), false)).sort((a, b) => a.kind.localeCompare(b.kind));
    }).catch(() => { /* the common kinds have to do */ });
  },
  end() {
    live.value = false;
    if (view.value?.mode === 'logs') closeView(); // changes can still be saved after connecting again
  },
});
watch(stage, (s) => { if (s === 'lost') live.value = false; });
const client = kubeClient(() => id.value);
const request = client.request;
const kinds = client.kinds as () => Promise<(Kind & { listable: boolean })[]>;
const text = (e: unknown) => (e instanceof Error ? e.message : String(e));

async function loadNamespaces() {
  try {
    const l = await (await request('api/v1/namespaces')).json();
    namespaces.value = l.items.map((i: { metadata: Meta }) => i.metadata.name);
  } catch {
    namespaces.value = undefined; // not allowed to list them, let the user type
    if (!namespace.value) namespace.value = 'default';
  }
}

let generation = 0;
async function load() {
  const current = ++generation;
  loading.value = true;
  try {
    const res = await request(`${kubePath(selected.value, namespace.value)}?limit=500`, { accept: 'application/json;as=Table;v=v1;g=meta.k8s.io,application/json' });
    const t = await res.json();
    if (current !== generation) return;
    const defs = t.columnDefinitions as { name: string; priority: number }[];
    columns.value = defs.map((d, index) => ({ name: d.name, index, priority: d.priority })).filter((d) => !d.priority);
    rows.value = (t.rows ?? []).map((r: { cells: unknown[]; object: { metadata: Meta } }) => ({ cells: r.cells, meta: r.object.metadata }));
    more.value = !!t.metadata?.continue;
    error.value = '';
  } catch (e) {
    if (current !== generation) return;
    error.value = text(e);
    rows.value = undefined;
  } finally {
    if (current === generation) loading.value = false;
  }
}
watch([selected, namespace], () => {
  rows.value = undefined;
  note.value = '';
  if (live.value) load();
});
const timer = window.setInterval(() => {
  if (live.value && props.active && !view.value && !loading.value && document.visibilityState === 'visible') load();
}, 5000);
watch(() => props.active, (a) => { if (a && live.value && !view.value) load(); });

const shown = computed(() => {
  const q = query.value.trim().toLowerCase();
  return (rows.value ?? []).filter((r) => !q || r.meta.name?.toLowerCase().includes(q) || r.cells.some((c) => String(c).toLowerCase().includes(q)));
});
const showNamespace = computed(() => selected.value.namespaced && !namespace.value);
const isPod = computed(() => kindId(selected.value) === '/pods');
const canScale = computed(() => ['apps/deployments', 'apps/statefulsets', 'apps/replicasets'].includes(kindId(selected.value)));
const canRestart = computed(() => ['apps/deployments', 'apps/statefulsets', 'apps/daemonsets'].includes(kindId(selected.value)));
const bad = (c: unknown) => /^(Error|Failed|CrashLoopBackOff|ImagePullBackOff|ErrImagePull|OOMKilled|Evicted|NotReady|CreateContainer\w*Error|Unknown)/.test(String(c));

/* Menu of a row */
const menu = ref<{ row: Row; x: number; y: number }>();
const menuBox = ref<HTMLElement>();
async function showMenu(row: Row, x: number, y: number) {
  menu.value = { row, x, y };
  await nextTick();
  const box = menuBox.value!;
  menu.value.x = Math.max(4, Math.min(x, innerWidth - box.offsetWidth - 4));
  menu.value.y = Math.max(4, Math.min(y, innerHeight - box.offsetHeight - 4));
  await nextTick();
  box.querySelector('button')?.focus();
}
function menuButton(row: Row, e: MouseEvent) {
  const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
  showMenu(row, r.right, r.bottom);
}
const dismiss = (e: Event) => { if (menu.value && !menuBox.value?.contains(e.target as Node)) menu.value = undefined; };
function pick(f: (r: Row) => unknown) {
  const { row } = menu.value!;
  menu.value = undefined;
  f(row);
}

/* What covers the list: an object as YAML, new objects, or logs */
interface View { mode: 'edit' | 'create' | 'logs'; title: string; path: string; meta?: Meta }
const view = shallowRef<View>(); // compared by identity
const source = ref('');
const original = ref('');
const viewError = ref('');
const viewNote = ref('');
const busy = ref(false);
const containers = ref<string[]>([]);
const container = ref('');
const previous = ref(false);
const lines = ref('');
const logBox = ref<HTMLElement>();
let abort: AbortController | undefined;

watch(() => !!view.value && view.value.mode !== 'logs' && source.value !== original.value, (d) => { props.tab.dirty = d; });

function openView(v: View) {
  closeView();
  viewError.value = viewNote.value = source.value = original.value = '';
  view.value = v;
}
function closeView() {
  abort?.abort();
  abort = undefined;
  view.value = undefined;
}
async function leaveView() {
  if (view.value?.mode !== 'logs' && source.value !== original.value && !await confirmAction(t('放弃修改'), t('修改尚未保存，离开后将丢失。'), t('放弃修改'), true)) return;
  closeView();
  load();
}

async function edit(r: Row) {
  const path = kubePath(selected.value, r.meta.namespace, r.meta.name);
  openView({ mode: 'edit', title: `${selected.value.kind} ${r.meta.name}`, path, meta: r.meta });
  await reload();
}
async function reload() {
  const v = view.value!;
  busy.value = true;
  try {
    const o = parse(await (await request(v.path, { accept: 'application/yaml' })).text());
    if (view.value !== v) return;
    if (o.metadata) delete o.metadata.managedFields; // noise; kept by the server if left out
    source.value = original.value = stringify(o, { lineWidth: 0 });
    viewError.value = '';
  } catch (e) {
    viewError.value = text(e);
  } finally {
    busy.value = false;
  }
}
async function save() {
  if (busy.value || source.value === original.value) return;
  busy.value = true;
  viewError.value = viewNote.value = '';
  try {
    await request(view.value!.path, { method: 'PUT', body: source.value, type: 'application/yaml' });
    await reload();
    viewNote.value = t('已保存');
  } catch (e) {
    viewError.value = text(e);
  } finally {
    busy.value = false;
  }
}

const create = () => openView({ mode: 'create', title: t('应用 YAML'), path: '' });
/** Like "kubectl apply --server-side". */
async function apply() {
  if (busy.value || !source.value.trim()) return;
  busy.value = true;
  viewError.value = viewNote.value = '';
  const done: string[] = [];
  try {
    const docs = parseAllDocuments(source.value);
    const objects = 'empty' in docs ? [] : docs.map((d) => {
      if (d.errors.length) throw new Error(t('YAML 格式错误：{0}', d.errors[0].message));
      return d.toJS();
    }).filter(Boolean).flatMap((o) => (o.kind === 'List' ? o.items : [o]));
    for (const o of objects) {
      const find = async () => (await client.kinds()).find((k) => k.kind === o.kind && (k.group ? `${k.group}/${k.version}` : k.version) === o.apiVersion);
      const k = await find();
      if (!k) throw new Error(t('集群不支持资源类型 {0} {1}', o.apiVersion ?? '', o.kind ?? ''));
      if (!o.metadata?.name) throw new Error(t('{0} 缺少 metadata.name', o.kind));
      const ns = k.namespaced ? o.metadata.namespace || namespace.value || 'default' : undefined;
      await request(`${kubePath(k, ns, o.metadata.name)}?fieldManager=hopgate&force=true`, { method: 'PATCH', body: JSON.stringify(o), type: 'application/apply-patch+yaml' });
      done.push(`${o.kind} ${ns ? `${ns}/` : ''}${o.metadata.name}`);
    }
    original.value = source.value;
    viewNote.value = done.length ? t('已应用：{0}', done.join(comma)) : t('无内容');
    loadNamespaces();
  } catch (e) {
    viewError.value = text(e);
    if (done.length) viewNote.value = t('发生错误前已应用：{0}', done.join(comma));
  } finally {
    busy.value = false;
  }
}

async function podContainers(m: Meta): Promise<{ all: string[]; main: string[] }> {
  const pod = await (await request(kubePath(selected.value, m.namespace, m.name))).json();
  const names = (l?: { name: string }[]) => (l ?? []).map((c) => c.name);
  const main = names(pod.spec.containers);
  return { main, all: [...main, ...names(pod.spec.initContainers)] };
}

async function logs(r: Row) {
  const v: View = { mode: 'logs', title: t('日志 {0}', r.meta.name), path: kubePath(selected.value, r.meta.namespace, r.meta.name, 'log'), meta: r.meta };
  openView(v);
  lines.value = '';
  previous.value = false;
  try {
    containers.value = (await podContainers(r.meta)).all;
    container.value = containers.value[0];
    if (view.value === v) follow();
  } catch (e) {
    viewError.value = text(e);
  }
}
const maxLog = 2_000_000;
async function follow() {
  abort?.abort();
  const mine = (abort = new AbortController());
  lines.value = viewError.value = viewNote.value = '';
  const q = new URLSearchParams({ container: container.value, tailLines: '1000', previous: String(previous.value), follow: String(!previous.value) });
  try {
    const res = await request(`${view.value!.path}?${q}`, { signal: mine.signal, accept: '*/*' });
    const reader = res.body!.pipeThrough(new TextDecoderStream()).getReader();
    let pending = '';
    let scheduled = 0;
    const flush = async () => {
      scheduled = 0;
      if (mine.signal.aborted) return;
      const box = logBox.value;
      const bottom = !box || box.scrollHeight - box.scrollTop - box.clientHeight < 40;
      lines.value = (lines.value + pending.replace(/\x1b\[[0-9;]*[A-Za-z]/g, '')).slice(-maxLog);
      pending = '';
      await nextTick();
      if (bottom) logBox.value?.scrollTo({ top: logBox.value.scrollHeight });
    };
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      pending += value;
      scheduled ||= window.setTimeout(flush, 100);
    }
    clearTimeout(scheduled);
    await flush();
    if (!mine.signal.aborted) viewNote.value = t('日志已结束');
  } catch (e) {
    if (!mine.signal.aborted) viewError.value = text(e);
  }
}

/* Dialogs */
const dialog = ref<{ type: 'delete' | 'scale' | 'shell' | 'restart'; row: Row; replicas: number; containers: string[] }>();
const dialogError = ref('');
async function shell(r: Row) {
  try {
    const { main } = await podContainers(r.meta);
    if (main.length === 1) openShell(r.meta, main[0]);
    else dialog.value = { type: 'shell', row: r, replicas: 0, containers: main };
  } catch (e) {
    error.value = text(e);
  }
}
function openShell(m: Meta, name: string) {
  dialog.value = undefined;
  openTab({ cluster: props.tab.cluster, service: props.tab.service, type: 'terminal', direct: true, pod: { namespace: m.namespace!, name: m.name, container: name } });
}
async function scale(r: Row) {
  try {
    const s = await (await request(kubePath(selected.value, r.meta.namespace, r.meta.name, 'scale'))).json();
    ask('scale', r, s.spec.replicas ?? 0);
  } catch (e) {
    error.value = text(e);
  }
}
function ask(type: 'delete' | 'scale' | 'restart', row: Row, replicas = 0) {
  dialogError.value = '';
  dialog.value = { type, row, replicas, containers: [] };
}
async function confirmDialog() {
  const { type, row, replicas } = dialog.value!;
  const path = kubePath(selected.value, row.meta.namespace, row.meta.name);
  const merge = 'application/merge-patch+json';
  busy.value = true;
  try {
    if (type === 'delete') await request(`${path}?propagationPolicy=Background`, { method: 'DELETE' });
    else if (type === 'scale') await request(`${path}/scale`, { method: 'PATCH', body: JSON.stringify({ spec: { replicas } }), type: merge });
    else await request(path, { method: 'PATCH', type: merge, body: JSON.stringify({ spec: { template: { metadata: { annotations: { 'kubectl.kubernetes.io/restartedAt': new Date().toISOString() } } } } }) });
    note.value = `${{ delete: t('已删除'), scale: t('已将副本数设为 {0}：', replicas), restart: t('正在滚动重启'), shell: '' }[type]} ${row.meta.name}`;
    dialog.value = undefined;
    load();
  } catch (e) {
    dialogError.value = text(e);
  } finally {
    busy.value = false;
  }
}

onMounted(() => document.addEventListener('pointerdown', dismiss));
onBeforeUnmount(() => {
  document.removeEventListener('pointerdown', dismiss);
  clearInterval(timer);
  abort?.abort();
});
</script>

<template>
  <section class="workspace" :aria-label="`${tab.service} Kubernetes`">
    <div class="terminal-bar">
      <span>{{ tab.service }} <span class="muted">@ {{ tab.cluster }}<template v-if="stage === 'live' && message"> · {{ message }}</template></span></span>
      <label class="bar-select">{{ t('命名空间') }}
        <select v-if="namespaces" v-model="namespace" :disabled="!selected.namespaced">
          <option value="">{{ t('全部') }}</option>
          <option v-for="n in namespaces" :key="n">{{ n }}</option>
        </select>
        <input v-else v-model.lazy.trim="namespace" :disabled="!selected.namespaced" spellcheck="false" />
      </label>
    </div>
    <div class="columns">
      <aside class="tree kinds">
        <details v-for="g in common" :key="g.title" open>
          <summary><ChevronRight :size="14" />{{ g.title }}</summary>
          <div>
            <button v-for="k in g.kinds" :key="kindId(k)" class="node" :title="k.kind" :aria-pressed="kindId(selected) === kindId(k)" @click="selected = k; closeView()"><component :is="kindIcon(k)" :size="15" /><span>{{ k.label }}</span></button>
          </div>
        </details>
        <details v-if="others.length">
          <summary><ChevronRight :size="14" />{{ t('其他资源（{0}）', others.length) }}</summary>
          <div>
            <template v-for="g in byGroup(others)" :key="g.group">
              <h3 :title="g.group || 'core'">{{ g.group || 'core' }}</h3>
              <button v-for="k in g.kinds" :key="kindId(k)" class="node" :title="`${k.resource}.${k.group || 'core'}`" :aria-pressed="kindId(selected) === kindId(k)" @click="selected = k; closeView()"><component :is="kindIcon(k)" :size="15" /><span>{{ k.kind }}</span></button>
            </template>
          </div>
        </details>
      </aside>

      <div v-if="view" class="work">
        <div class="run-bar">
          <button class="icon" :aria-label="t('返回列表')" :title="t('返回')" @click="leaveView"><ArrowLeft :size="16" /></button>
          <strong>{{ view.title }}</strong>
          <template v-if="view.mode === 'logs'">
            <label v-if="containers.length > 1" class="bar-select">{{ t('容器') }}<select v-model="container" @change="follow"><option v-for="c in containers" :key="c">{{ c }}</option></select></label>
            <label class="check"><input v-model="previous" type="checkbox" @change="follow" />{{ t('上一个容器实例') }}</label>
          </template>
          <template v-else-if="view.mode === 'edit' && !can('k8s.write')"><span class="badge ssh">{{ t('只读') }}</span></template>
          <button v-else-if="view.mode === 'edit'" class="primary small" :disabled="busy || source === original" @click="save">{{ t('保存') }}</button>
          <button v-else class="primary small" :disabled="busy || !source.trim()" @click="apply">{{ t('应用') }}</button>
          <span v-if="viewNote" class="muted" role="status">{{ viewNote }}</span>
        </div>
        <pre v-if="viewError" class="message error" role="alert">{{ viewError }}</pre>
        <pre v-if="view.mode === 'logs'" ref="logBox" class="log" tabindex="0" :aria-label="t('日志')">{{ lines }}</pre>
        <CodeEditor v-else v-model="source" :read-only="!can('k8s.write')" lang="yaml" label="YAML" :hint="view.mode === 'create' ? t('粘贴 YAML，可包含多个对象，用 --- 分隔。已存在的对象将被更新') : ''" @run="view.mode === 'create' ? apply() : can('k8s.write') && save()" />
      </div>

      <div v-else class="work">
        <div class="run-bar">
          <strong>{{ selected.label ?? selected.kind }}</strong>
          <input v-model="query" class="find" :aria-label="t('筛选')" :placeholder="t('筛选')" />
          <span v-if="note" class="muted" role="status">{{ note }}</span>
          <button class="icon push" :title="t('刷新')" :aria-label="t('刷新')" :disabled="stage !== 'live'" @click="load"><RefreshCw :size="14" /></button>
          <button v-if="can('k8s.write')" class="secondary small" :disabled="stage !== 'live'" @click="create"><Plus :size="14" />{{ t('应用 YAML') }}</button>
        </div>
        <pre v-if="error" class="message error" role="alert">{{ error }}</pre>
        <div class="results">
          <div v-if="rows && shown.length" class="grid kube">
            <table>
              <thead><tr><th v-if="showNamespace">Namespace</th><th v-for="c in columns" :key="c.index">{{ c.name }}</th><th /></tr></thead>
              <tbody>
                <tr v-for="(r, i) in shown" :key="`${r.meta.namespace}/${r.meta.name}/${i}`" @contextmenu.prevent="showMenu(r, $event.clientX, $event.clientY)">
                  <td v-if="showNamespace" class="muted">{{ r.meta.namespace }}</td>
                  <td v-for="(c, j) in columns" :key="c.index" :class="{ error: bad(r.cells[c.index]) }" :title="String(r.cells[c.index] ?? '')">
                    <button v-if="!j" class="link-cell" @click="edit(r)">{{ r.cells[c.index] }}</button><template v-else>{{ r.cells[c.index] }}</template>
                  </td>
                  <td class="more"><span>
                    <button v-if="isPod" class="icon" :title="t('日志')" :aria-label="t('{0} 的日志', r.meta.name)" @click="logs(r)"><ScrollText :size="14" /></button>
                    <button v-if="isPod && can('terminal.open')" class="icon" :title="t('终端')" :aria-label="t('{0} 的终端', r.meta.name)" @click="shell(r)"><SquareTerminal :size="14" /></button>
                    <button class="icon" :title="t('更多')" :aria-label="t('{0} 的操作', r.meta.name)" @click="menuButton(r, $event)"><Ellipsis :size="14" /></button>
                  </span></td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-else-if="rows" class="message muted">{{ rows.length ? t('未找到符合条件的资源') : t('暂无资源') }}</p>
          <p v-else-if="loading" class="message muted">{{ t('正在加载…') }}</p>
          <p v-if="more" class="message muted">{{ t('资源过多，仅显示前 500 个，请选择命名空间') }}</p>
        </div>
      </div>
    </div>

    <div v-if="menu" ref="menuBox" class="popup file-menu" :style="{ left: `${menu.x}px`, top: `${menu.y}px` }" @keydown.esc="menu = undefined">
      <button @click="pick(edit)"><FileCode :size="15" />{{ can('k8s.write') ? t('查看 / 编辑 YAML') : t('查看 YAML') }}</button>
      <template v-if="isPod">
        <button @click="pick(logs)"><ScrollText :size="15" />{{ t('日志') }}</button>
        <button v-if="can('terminal.open')" @click="pick(shell)"><SquareTerminal :size="15" />{{ t('终端') }}</button>
      </template>
      <button v-if="canScale && can('k8s.write')" @click="pick(scale)"><Scaling :size="15" />{{ t('调整副本数') }}</button>
      <button v-if="canRestart && can('k8s.write')" @click="pick((r) => ask('restart', r))"><RotateCw :size="15" />{{ t('重启') }}</button>
      <button v-if="can('k8s.delete')" class="error" @click="pick((r) => ask('delete', r))"><Trash2 :size="15" />{{ t('删除') }}</button>
    </div>

    <Modal v-if="dialog" :title="{ delete: t('删除 {0}', selected.kind), scale: t('调整副本数'), restart: t('重启'), shell: t('选择容器') }[dialog.type]" @close="dialog = undefined">
      <p><code>{{ dialog.row.meta.namespace ? `${dialog.row.meta.namespace}/` : '' }}{{ dialog.row.meta.name }}</code></p>
      <div v-if="dialog.type === 'shell'" class="buttons wrap"><button v-for="c in dialog.containers" :key="c" class="secondary" @click="openShell(dialog.row.meta, c)">{{ c }}</button></div>
      <form v-else @submit.prevent="confirmDialog">
        <label v-if="dialog.type === 'scale'">{{ t('副本数') }}<input v-model.number="dialog.replicas" name="replicas" type="number" min="0" required autofocus /></label>
        <p v-else class="muted">{{ dialog.type === 'delete' ? t('由其创建的资源将一并删除，且无法恢复。') : t('将按更新策略逐个重建 Pod。') }}</p>
        <p v-if="dialogError" class="error" role="alert">{{ dialogError }}</p>
        <div class="buttons">
          <button :class="dialog.type === 'delete' ? 'danger' : 'primary'" :disabled="busy">{{ { delete: t('删除'), scale: t('确定'), restart: t('重启'), shell: '' }[dialog.type] }}</button>
          <button type="button" class="secondary" @click="dialog = undefined">{{ t('取消') }}</button>
        </div>
      </form>
    </Modal>

    <div v-if="stage !== 'live'" class="ended" role="status">
      <span>{{ stage === 'connecting' ? t('正在连接…') : stage === 'lost' ? t('连接中断，正在重新连接…') : message }}</span>
      <button v-if="stage === 'ended'" class="secondary" @click="connect">{{ tab.session ? t('在此窗口继续') : t('重新连接') }}</button>
    </div>
  </section>
</template>
