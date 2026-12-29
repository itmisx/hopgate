<script setup lang="ts">
import { ChevronLeft, ChevronRight, ChevronsLeft, Columns3, Database, Download, Eraser, Eye, History, Play, RefreshCw, Route, Square, StepForward, Table2, WandSparkles } from 'lucide-vue-next';
import { computed, markRaw, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue';
import { confirmAction } from '../dialogs';
import { useSession } from '../session';
import { can, forget, historyOf, remember, type TerminalTab } from '../store';
import CodeEditor from './CodeEditor.vue';
import { dateLocale, t, tr, trNote } from '../i18n';

interface Column { name: string; numeric?: boolean }
interface Result { sql: string; columns?: Column[]; rows?: (string | null)[][]; truncated?: boolean; pageable?: boolean; affected: number; notices?: string[]; error?: string; ms: number; starts?: number[] }
interface Reply { id: number; type: string; result?: Result; error?: string; status?: { database: string; inTx: boolean } }
interface Relation { name: string; view: boolean; columns?: string[] }
interface Schema { name: string; open: boolean; loading: boolean; tables?: Relation[]; error?: string }

const props = defineProps<{ tab: TerminalTab; active: boolean }>();
const live = defineModel<boolean>('live', { required: true });
const postgres = props.tab.type === 'postgres';

const editor = ref<InstanceType<typeof CodeEditor>>();
const text = computed({ get: () => props.tab.sql ?? '', set: (s) => { props.tab.sql = s; } });
const selection = ref('');
const running = computed(() => props.tab.running?.id ?? 0); // the script that is executed
const results = ref<Result[]>([]);
const current = ref(0);
const failure = ref('');
const grid = ref<HTMLElement>();
const sizes = [100, 500, 1000, 2000, 5000, 10000];
const saved = Number(localStorage.getItem('db-page-size'));
const pageSize = ref(sizes.includes(saved) ? saved : 2000);
let paged = 0; // the result which the running script replaces with another page
const note = ref('');
const status = reactive({ database: '', inTx: false });
const databases = ref<string[]>([]);
const schemas = ref<Schema[]>([]);
const filter = ref('');
const treeError = ref('');

const nextId = () => (props.tab.nextId = (props.tab.nextId ?? 0) + 1);
const waiting = new Map<number, (r: Reply) => void>();

const { stage, message, connect, send } = useSession(props.tab, {
  ready(m) {
    live.value = true;
    if (m.resumed && !m.reset) return;
    const was = props.tab.running;
    if (!m.resumed || (was && was.sent > (m.got ?? 0))) props.tab.running = undefined;
    if (m.resumed) {
      note.value = t('已恢复刷新前的会话，此前的查询结果不再显示');
      if (was && !props.tab.running) failure.value = t('刷新前最后提交的语句未发送，请重新执行');
    }
    if (!running.value) start({ sql: '' }); // only to learn the current database
    loadTree();
    nextTick(() => editor.value?.focus());
  },
  message(r: Reply) {
    r.error = tr(r.error);
    if (r.type === 'result') {
      if (r.id !== running.value) return;
      const result = r.result!;
      result.error = tr(result.error);
      if (result.rows) markRaw(result.rows);
      const starts = props.tab.running!.starts;
      if (starts && results.value[paged]) {
        if (result.error) failure.value = result.error; // and keep the page
        else {
          results.value[paged] = { ...result, starts };
          nextTick(() => grid.value?.scrollTo({ top: 0 }));
        }
        return;
      }
      results.value.push({ ...result, starts: starts ?? [0] });
      current.value = results.value.length - 1;
      return;
    }
    if (r.status) Object.assign(status, r.status);
    if (r.id === running.value) props.tab.running = undefined;
    if (r.type === 'done') return;
    const done = waiting.get(r.id);
    waiting.delete(r.id);
    if (done) done(r);
    else if (r.error) failure.value = r.error;
  },
  end() {
    live.value = false;
    props.tab.running = undefined;
    waiting.forEach((f, id) => f({ id, type: 'reply', error: t('连接已断开') }));
    waiting.clear();
  },
});
watch(stage, (s) => { if (s === 'lost') live.value = false; });
watch(() => props.active, (a) => { if (a && live.value) nextTick(() => editor.value?.focus()); });

const ask = (m: object) => new Promise<Reply>((resolve) => {
  const id = nextId();
  waiting.set(id, resolve);
  send({ id, ...m });
});

function start(m: { sql: string; offset?: number }, starts?: number[]) {
  const id = nextId();
  send({ id, op: 'run', ...m, limit: pageSize.value });
  props.tab.running = { id, sent: props.tab.session!.sent, starts };
}
function execute(sql: string) {
  if (running.value || !live.value) return;
  results.value = [];
  failure.value = note.value = '';
  start({ sql });
}

// starts are the first rows of all pages up to the wanted one. A page can be
// shorter than asked for if its rows are large.
function goTo(starts: number[]) {
  const sql = shown.value?.sql;
  if (running.value || !live.value || !sql) return;
  paged = current.value;
  failure.value = '';
  start({ sql, offset: starts[starts.length - 1] }, starts);
}
function resize() {
  localStorage.setItem('db-page-size', String(pageSize.value));
  const r = shown.value;
  if (r?.pageable && (r.truncated || offset.value || r.rows!.length > pageSize.value)) goTo([0]);
}
function runText(sql: string) {
  if (!sql || running.value || !live.value) return;
  remember(props.tab, sql);
  execute(sql);
}
const run = () => runText(selection.value.trim() || text.value.trim());
const runCurrent = () => runText(editor.value?.statement() ?? '');
function explain() {
  const sql = selection.value.trim() || editor.value?.statement();
  if (sql) execute(/^explain\b/i.test(sql) ? sql : `EXPLAIN ${sql}`);
}

async function format() {
  const { formatDialect, mysql, postgresql } = await import('sql-formatter');
  failure.value = '';
  editor.value?.transform((old) => {
    try {
      // Names may be case-sensitive, so words are left as they are.
      const out = formatDialect(old, { dialect: postgres ? postgresql : mysql, tabWidth: 2, linesBetweenQueries: 1 });
      const bare = (s: string) => s.replace(/\s+/g, '');
      if (bare(out) === bare(old)) return out;
    } catch { /* it doesn't understand this */ }
    failure.value = t('无法格式化：SQL 语法有误或包含不支持的写法，内容未修改');
    return old;
  });
}
const clear = () => editor.value?.transform(() => '');

const past = ref(false);
const pastBox = ref<HTMLElement>();
const history = computed(() => historyOf(props.tab));
const dismiss = (e: Event) => { if (!pastBox.value?.contains(e.target as Node)) past.value = false; };
onMounted(() => document.addEventListener('pointerdown', dismiss));
onBeforeUnmount(() => document.removeEventListener('pointerdown', dismiss));
function reuse(sql: string) {
  past.value = false;
  editor.value?.append(sql);
}
const time = (ms: number) => new Date(ms).toLocaleString(dateLocale, { hour12: false });
const mac = /Mac|iPhone|iPad/.test(navigator.platform);
const keys = (s: string) => (mac ? s.replace('Ctrl', '⌘') : s);
const stop = () => send({ id: nextId(), op: 'cancel' });

async function loadTree() {
  treeError.value = '';
  ask({ op: 'databases' }).then((r) => { databases.value = r.result?.rows?.map((x) => x[0]!) ?? []; });
  const r = await ask({ op: 'schemas' });
  if (r.error) {
    treeError.value = r.error;
    return;
  }
  const open = new Set(schemas.value.filter((s) => s.open).map((s) => s.name));
  schemas.value = (r.result?.rows ?? []).map(([name]) => ({ name: name!, open: false, loading: false }));
  for (const s of schemas.value) if (open.has(s.name) || (!open.size && s.name === (postgres ? 'public' : status.database))) toggle(s);
}

async function toggle(s: Schema) {
  s.open = !s.open;
  if (!s.open || s.tables || s.loading) return;
  s.loading = true;
  const r = await ask({ op: 'tables', schema: s.name });
  s.loading = false;
  s.error = r.error;
  if (!r.error) s.tables = (r.result?.rows ?? []).map(([name, kind]) => ({ name: name!, view: kind === 'view' }));
}

async function switchDatabase(select: HTMLSelectElement) {
  const database = select.value;
  select.value = status.database; // until it is done
  if (status.inTx && !await confirmAction(t('切换数据库'), t('当前事务尚未提交，切换后将被回滚。'), t('切换'), true)) return;
  if (running.value || stage.value !== 'live') return; // changed while the user was asked
  const reply = ask({ op: 'connect', database });
  props.tab.running = { id: props.tab.nextId!, sent: props.tab.session!.sent };
  const r = await reply;
  if (r.error) {
    failure.value = r.error;
    return;
  }
  failure.value = '';
  if (!postgres) {
    const s = schemas.value.find((x) => x.name === status.database);
    if (s && !s.open) toggle(s);
    return;
  }
  schemas.value = [];
  loadTree();
}

const quote = (s: string) => (postgres ? `"${s.replaceAll('"', '""')}"` : `\`${s.replaceAll('`', '``')}\``);
const preview = (s: Schema, table: Relation) => execute(`SELECT * FROM ${quote(s.name)}.${quote(table.name)}`);

async function structure(s: Schema, table: Relation) {
  const r = await ask({ op: 'columns', schema: s.name, table: table.name });
  if (r.error || !r.result) {
    failure.value = r.error ?? '';
    return;
  }
  table.columns = r.result.rows?.map((x) => x[0]!);
  results.value = [{ ...r.result, sql: t('{0}.{1} 的结构', s.name, table.name), columns: [t('字段'), t('类型'), t('可为空'), t('键'), t('默认值'), t('注释')].map((name) => ({ name })) }];
  current.value = 0;
  failure.value = '';
}

const shownSchemas = computed(() => {
  const q = filter.value.trim().toLowerCase();
  if (!q) return schemas.value.map((s) => ({ s, tables: s.tables ?? [] }));
  return schemas.value
    .map((s) => ({ s, tables: s.name.toLowerCase().includes(q) ? s.tables ?? [] : (s.tables ?? []).filter((t) => t.name.toLowerCase().includes(q)) }))
    .filter((x) => x.tables.length || x.s.name.toLowerCase().includes(q));
});
// For completion: what has been opened so far.
const known = computed(() => Object.fromEntries(schemas.value.filter((s) => s.tables).map((s) => [s.name, Object.fromEntries(s.tables!.map((t) => [t.name, t.columns ?? []]))])));

const shown = computed(() => results.value[current.value]);
const offset = computed(() => shown.value?.starts?.at(-1) ?? 0);
const end = computed(() => offset.value + (shown.value?.rows?.length ?? 0));
const summary = (r: Result) => {
  const n = r.columns ? t('{0}{1} 行', r.truncated && !r.pageable ? t('前 ') : '', r.rows?.length ?? 0) : t('影响 {0} 行', r.affected);
  return t('{0} · {1} 毫秒', n, r.ms);
};

function exportCSV(r: Result) {
  const cell = (v: string | null) => (v === null ? '' : /[",\r\n]/.test(v) ? `"${v.replaceAll('"', '""')}"` : v);
  const lines = [r.columns!.map((c) => c.name), ...r.rows!].map((row) => row.map(cell).join(','));
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([`\ufeff${lines.join('\r\n')}\r\n`], { type: 'text/csv' }));
  a.download = `${props.tab.service}.csv`;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 10000);
}
</script>

<template>
  <section class="workspace" :aria-label="t('{0} 数据库', tab.service)">
    <div class="terminal-bar">
      <span>{{ tab.service }} <span class="muted">@ {{ tab.cluster }}</span></span>
      <span v-if="!(can('sql.write') && can('sql.delete'))" class="badge ssh" :title="t('不允许的语句将被拦截')">{{ can('sql.write') ? t('禁止删除') : can('sql.delete') ? t('禁止修改') : t('只读') }}</span>
      <span v-if="status.inTx" class="badge">{{ t('事务中') }}</span>
    </div>
    <div class="columns">
      <aside class="tree">
        <div class="tree-head">
          <input v-model="filter" :aria-label="t('筛选表')" :placeholder="t('筛选表')" />
          <button class="icon" :title="t('刷新')" :aria-label="t('刷新库表')" :disabled="stage !== 'live'" @click="loadTree"><RefreshCw :size="14" /></button>
        </div>
        <p v-if="treeError" class="message error">{{ treeError }}</p>
        <ul>
          <li v-for="{ s, tables } in shownSchemas" :key="s.name">
            <button class="node" :aria-expanded="s.open" @click="toggle(s)"><ChevronRight :size="13" class="chevron" /><Database :size="13" /><span>{{ s.name }}</span></button>
            <template v-if="s.open">
              <p v-if="s.loading || s.error || !s.tables?.length" class="message" :class="s.error ? 'error' : 'muted'">{{ s.loading ? t('正在加载…') : s.error || t('暂无数据表') }}</p>
              <ul v-else>
                <li v-for="table in tables" :key="table.name" class="leaf">
                  <button class="node" :title="t('查看 {0} 的数据', table.name)" @click="preview(s, table)"><Eye v-if="table.view" :size="13" /><Table2 v-else :size="13" /><span>{{ table.name }}</span></button>
                  <button class="icon" :title="t('{0} 的结构', table.name)" :aria-label="t('{0} 的结构', table.name)" @click="structure(s, table)"><Columns3 :size="13" /></button>
                </li>
              </ul>
            </template>
          </li>
        </ul>
      </aside>
      <div class="work">
        <div class="run-bar tools-bar" role="toolbar" :aria-label="t('SQL 工具栏')">
          <button v-if="running" class="secondary small" @click="stop"><Square :size="13" />{{ t('停止') }}</button>
          <button v-else class="primary small" :title="keys('Ctrl+Enter')" :disabled="stage !== 'live' || !text.trim()" @click="run"><Play :size="13" />{{ selection.trim() ? t('执行选中') : t('执行全部') }}</button>
          <label class="bar-select"><Database :size="14" /><span class="sr-only">{{ t('数据库') }}</span>
            <select :value="status.database" :title="t('当前数据库')" :disabled="!!running || stage !== 'live'" @change="switchDatabase($event.target as HTMLSelectElement)">
              <option v-if="!status.database" value="" disabled>{{ t('选择数据库') }}</option>
              <option v-else-if="!databases.includes(status.database)">{{ status.database }}</option>
              <option v-for="d in databases" :key="d">{{ d }}</option>
            </select>
          </label>
          <button class="tool" :title="`${t('执行光标所在的语句')} (${keys('Ctrl+Shift+Enter')})`" :disabled="!!running || stage !== 'live' || !text.trim()" @click="runCurrent"><StepForward :size="14" /><span>{{ t('执行当前语句') }}</span></button>
          <button class="tool" :title="t('查看选中或光标所在语句的执行计划，不实际执行')" :disabled="!!running || stage !== 'live' || !text.trim()" @click="explain"><Route :size="14" /><span>{{ t('执行计划') }}</span></button>
          <button class="tool" :title="`${t('格式化选中内容或全部 SQL')} (${keys('Ctrl+Shift+F')})`" :disabled="!text.trim()" @click="format"><WandSparkles :size="14" /><span>{{ t('格式化') }}</span></button>
          <div ref="pastBox" class="past" @keydown.esc="past = false">
            <button class="tool" :title="t('历史记录')" :aria-expanded="past" @click="past = !past"><History :size="14" /><span>{{ t('历史记录') }}</span></button>
            <div v-if="past" class="popup">
              <p v-if="!history.length" class="message muted">{{ t('暂无历史记录') }}</p>
              <template v-else>
                <button v-for="h in history" :key="h.sql" :title="h.sql" @click="reuse(h.sql)"><code>{{ h.sql.slice(0, 300) }}</code><small class="muted">{{ time(h.time) }}</small></button>
                <button class="error" @click="forget(tab); past = false">{{ t('清除历史记录') }}</button>
              </template>
            </div>
          </div>
          <button class="tool" :title="t('清空编辑器，可撤销')" :disabled="!text.trim()" @click="clear"><Eraser :size="14" /><span>{{ t('清空') }}</span></button>
        </div>
        <CodeEditor ref="editor" v-model="text" class="sql" :lang="postgres ? 'postgres' : 'mysql'" :schema="known" :default-schema="postgres ? 'public' : status.database" label="SQL" :hint="t('输入 SQL，按 Ctrl/⌘ + Enter 执行')" @run="run" @run-current="runCurrent" @format="format" @selected="selection = $event" />
        <div v-if="running || shown" class="run-bar outcome">
          <span v-if="running" class="muted" role="status">{{ t('正在执行…') }}</span>
          <template v-else-if="shown">
            <span class="muted" role="status">{{ shown.error ? t('执行失败') : summary(shown) }}</span>
            <button v-if="shown.rows?.length" class="link export" @click="exportCSV(shown)"><Download :size="13" />{{ shown.pageable && (shown.truncated || offset) ? t('导出本页 CSV') : t('导出 CSV') }}</button>
          </template>
        </div>
        <div class="results">
          <div v-if="results.length > 1" class="result-tabs" role="tablist">
            <button v-for="(r, i) in results" :key="i" role="tab" :aria-selected="i === current" :class="{ error: r.error }" :title="r.sql" @click="current = i">{{ i + 1 }}. {{ r.sql }}</button>
          </div>
          <p v-if="note" class="message muted" role="status">{{ note }}</p>
          <p v-if="failure" class="message error" role="alert">{{ failure }}</p>
          <template v-if="shown">
            <pre v-if="shown.error" class="message error" role="alert">{{ shown.error }}</pre>
            <pre v-if="shown.notices?.length" class="message muted">{{ shown.notices.join('\n') }}</pre>
            <p v-if="shown.truncated && !shown.pageable" class="message muted">{{ t('结果过多，仅显示前 {0} 行', shown.rows!.length) }}</p>
            <div v-if="shown.columns && !shown.error" ref="grid" class="grid">
              <table>
                <thead><tr><th class="no">#</th><th v-for="(c, i) in shown.columns" :key="i" :class="{ num: c.numeric }">{{ c.name }}</th></tr></thead>
                <tbody>
                  <tr v-for="(row, i) in shown.rows" :key="i"><td class="no">{{ offset + i + 1 }}</td><td v-for="(v, j) in row" :key="j" :class="{ num: shown.columns[j].numeric, null: v === null }" :title="trNote(v ?? 'NULL')">{{ v === null ? 'NULL' : v.length > 300 ? `${v.slice(0, 300)}…` : v }}</td></tr>
                </tbody>
              </table>
            </div>
            <p v-else-if="!shown.error" class="message ok">{{ t('执行成功，影响 {0} 行', shown.affected) }}</p>
            <nav v-if="shown.pageable" class="pager" :aria-label="t('分页')">
              <label>{{ t('每页') }} <select v-model.number="pageSize" :disabled="!!running || stage !== 'live'" @change="resize"><option v-for="n in sizes" :key="n" :value="n">{{ n }}</option></select> {{ t('行') }}</label>
              <span class="muted">{{ end > offset ? t('第 {0}–{1} 行', offset + 1, end) : t('无更多数据') }}{{ shown.truncated ? '' : t('，共 {0} 行', end) }}</span>
              <button class="icon" :title="t('第一页')" :aria-label="t('第一页')" :disabled="!!running || stage !== 'live' || !offset" @click="goTo([0])"><ChevronsLeft :size="15" /></button>
              <button class="icon" :title="t('上一页')" :aria-label="t('上一页')" :disabled="!!running || stage !== 'live' || !offset" @click="goTo(shown.starts!.slice(0, -1))"><ChevronLeft :size="15" /></button>
              <span>{{ t('第 {0} 页', shown.starts!.length) }}</span>
              <button class="icon" :title="t('下一页')" :aria-label="t('下一页')" :disabled="!!running || stage !== 'live' || !shown.truncated" @click="goTo([...shown.starts!, end])"><ChevronRight :size="15" /></button>
            </nav>
          </template>
        </div>
      </div>
    </div>
    <div v-if="stage !== 'live'" class="ended" role="status">
      <span>{{ stage === 'connecting' ? t('正在连接…') : stage === 'lost' ? t('连接中断，正在重新连接…') : message }}</span>
      <button v-if="stage === 'ended'" class="secondary" @click="connect">{{ tab.session ? t('在此窗口继续') : t('重新连接') }}</button>
    </div>
  </section>
</template>
