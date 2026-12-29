<script setup lang="ts">
import { CornerLeftUp, Download, Ellipsis, File as FileIcon, Filter, Folder, FolderPlus, FolderUp, Link, RefreshCw, Trash2, Upload, X } from 'lucide-vue-next';
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref } from 'vue';
import { base, can, fileSize, post, sendFile, uploading } from '../store';
import Modal from './Modal.vue';
import { dateLocale, lang, t } from '../i18n';

const props = defineProps<{ terminal: string; start: string; only?: boolean }>();
const emit = defineEmits<{ close: [] }>();

interface Entry { name: string; dir: boolean; link: boolean; size: number; modified: string; mode: string }
interface Listing { path: string; file: boolean; files: Entry[] }

const maxShown = 1000; // more rows make the browser slow

const path = ref('');
const entries = ref<Entry[]>();
const loading = ref(false);
const error = ref('');
const note = ref('');
const editing = ref<string>();
const filter = ref<string>();
const crumbs = ref<HTMLElement>();
const pathInput = ref<HTMLInputElement>();
const filterInput = ref<HTMLInputElement>();
let generation = 0;

const join = (dir: string, name: string) => (dir.endsWith('/') ? dir : `${dir}/`) + name;
const parent = (p: string) => p.slice(0, p.lastIndexOf('/')) || '/';
const segments = computed(() => {
  let p = '';
  return path.value.split('/').filter(Boolean).map((name) => ({ name, path: (p += `/${name}`) }));
});
const matching = computed(() => {
  const q = filter.value?.trim().toLowerCase();
  return (entries.value ?? []).filter((e) => !q || e.name.toLowerCase().includes(q));
});
const collator = new Intl.Collator(lang, { numeric: true });

const call = (action: string, p: string) => post(`terminals/${props.terminal}/files/${action}`, { path: p });

/** Shows a directory, or downloads a file. */
async function navigate(p: string) {
  const current = ++generation;
  loading.value = true;
  error.value = note.value = '';
  menu.value = undefined;
  const r = await call('list', p);
  if (current !== generation) return;
  loading.value = false;
  if (r.error) {
    error.value = r.error;
    return;
  }
  const l = r.data as Listing;
  if (l.file) {
    await download(l.path);
    return;
  }
  if (l.path !== path.value) filter.value = undefined;
  path.value = l.path;
  entries.value = l.files.sort((a, b) => +b.dir - +a.dir || collator.compare(a.name, b.name));
  await nextTick();
  crumbs.value?.scrollTo({ left: crumbs.value.scrollWidth }); // the end matters most
}
const refresh = () => navigate(path.value);

function open(e: Entry) {
  const p = join(path.value, e.name);
  if (e.dir || e.link) navigate(p);
  else download(p);
}

async function editPath() {
  editing.value = path.value;
  await nextTick();
  pathInput.value?.select();
}
function confirmPath() {
  const p = editing.value?.trim();
  editing.value = undefined;
  if (p) navigate(p);
}
async function toggleFilter() {
  filter.value = filter.value === undefined ? '' : undefined;
  await nextTick();
  filterInput.value?.focus();
}

async function download(p: string) {
  error.value = '';
  note.value = t('正在准备下载…');
  const r = await post(`terminals/${props.terminal}/transfers`, { path: p });
  note.value = '';
  if (r.error) {
    error.value = r.error;
    return;
  }
  const d = r.data as { ticket: string; name: string };
  const a = document.createElement('a');
  a.href = `${base}api/transfers/${d.ticket}`;
  a.download = d.name;
  a.click();
  note.value = t('已开始下载 {0}，可在浏览器下载列表中查看进度', d.name);
}

/* Menu of an entry */
const menu = ref<{ entry: Entry; x: number; y: number }>();
const menuBox = ref<HTMLElement>();
async function showMenu(entry: Entry, x: number, y: number) {
  menu.value = { entry, x, y };
  await nextTick();
  const box = menuBox.value!;
  menu.value.x = Math.max(4, Math.min(x, innerWidth - box.offsetWidth - 4));
  menu.value.y = Math.max(4, Math.min(y, innerHeight - box.offsetHeight - 4));
  await nextTick();
  box.querySelector('button')?.focus();
}
function menuButton(entry: Entry, e: MouseEvent) {
  const r = (e.currentTarget as HTMLElement).getBoundingClientRect();
  showMenu(entry, r.right, r.bottom);
}
const dismiss = (e: Event) => { if (menu.value && !menuBox.value?.contains(e.target as Node)) menu.value = undefined; };

/* Create and delete */
const creating = ref<string>();
const removing = ref<Entry>();
const busy = ref(false);
const dialogError = ref('');

function startCreating() {
  dialogError.value = '';
  creating.value = '';
}
async function create() {
  const p = join(path.value, creating.value!.trim());
  busy.value = true;
  const r = await call('mkdir', p);
  busy.value = false;
  dialogError.value = r.error ?? '';
  if (r.error) return;
  creating.value = undefined;
  await navigate(p);
}
function startRemoving(e: Entry) {
  menu.value = undefined;
  dialogError.value = '';
  removing.value = e;
}
async function remove() {
  busy.value = true;
  const r = await call('delete', join(path.value, removing.value!.name));
  busy.value = false;
  dialogError.value = r.error ?? '';
  if (!r.error) removing.value = undefined;
  await refresh();
}

/* Uploads */
interface Item {
  id: number;
  file: File;
  name: string; // with the directories inside an uploaded folder
  dir: string;
  state: 'waiting' | 'busy' | 'exists' | 'done' | 'failed';
  overwrite: boolean;
  sent: number;
  error: string;
  cancel?: () => void;
}
const items = ref<Item[]>([]);
const filePicker = ref<HTMLInputElement>();
const folderPicker = ref<HTMLInputElement>();
const count = (...states: Item['state'][]) => items.value.filter((i) => states.includes(i.state)).length;
const shownItems = computed(() => {
  const order = { busy: 0, exists: 1, failed: 2, waiting: 3, done: 4 };
  return [...items.value].sort((a, b) => order[a.state] - order[b.state] || b.id - a.id).slice(0, 100);
});
let nextId = 1;
let running = false;
let closed = false;

function queue(files: { file: File; name: string }[], dir: string) {
  items.value.push(...files.map((f) => reactive<Item>({ ...f, id: nextId++, dir, state: 'waiting', overwrite: false, sent: 0, error: '' })));
  run();
}

function pick(e: Event) {
  const input = e.target as HTMLInputElement;
  queue([...input.files!].map((file) => ({ file, name: file.webkitRelativePath || file.name })), path.value);
  input.value = '';
}

async function collect(entry: FileSystemEntry, prefix: string, out: { file: File; name: string }[]) {
  const name = prefix + entry.name;
  if (entry.isFile) {
    out.push({ name, file: await new Promise<File>((ok, fail) => (entry as FileSystemFileEntry).file(ok, fail)) });
    return;
  }
  const reader = (entry as FileSystemDirectoryEntry).createReader();
  for (;;) { // hands out a limited number at a time
    const batch = await new Promise<FileSystemEntry[]>((ok, fail) => reader.readEntries(ok, fail));
    if (!batch.length) return;
    for (const b of batch) await collect(b, `${name}/`, out);
  }
}

/** Uploads what was dropped, including folders. */
async function add(data: DataTransfer) {
  // Only readable until the first await.
  const dropped = [...data.items].filter((i) => i.kind === 'file').map((i) => ({ entry: i.webkitGetAsEntry(), file: i.getAsFile() }));
  await first;
  const dir = path.value;
  if (!dir) return;
  const out: { file: File; name: string }[] = [];
  try {
    for (const { entry, file } of dropped) {
      if (entry) await collect(entry, '', out);
      else if (file) out.push({ file, name: file.name });
    }
  } catch {
    error.value = t('部分文件无法读取，上传未开始');
    return;
  }
  queue(out, dir);
}
defineExpose({ add });

async function run() {
  if (running) return;
  running = true;
  uploading.value++;
  const touched = new Set<string>();
  for (let i; !closed && (i = items.value.find((x) => x.state === 'waiting')); ) {
    await upload(i);
    if (i.state === 'done') touched.add(i.dir);
  }
  running = false;
  uploading.value--;
  if (!closed && touched.has(path.value) && !loading.value) {
    const text = note.value;
    await refresh();
    note.value = text;
  }
}

async function upload(i: Item) {
  i.state = 'busy';
  i.sent = 0;
  let cancelled = false;
  i.cancel = () => { cancelled = true; };
  let r = await post(`terminals/${props.terminal}/transfers`, { upload: true, path: i.dir, name: i.name, overwrite: i.overwrite });
  if (cancelled) r = { status: 0, error: t('已取消') };
  if (!r.error) {
    const t = sendFile(`transfers/${(r.data as { ticket: string }).ticket}`, i.file, (n) => { i.sent = n; });
    i.cancel = t.cancel;
    r = await t.done;
  }
  i.cancel = undefined;
  i.state = r.status === 409 ? 'exists' : r.error ? 'failed' : 'done';
  i.error = r.error ?? '';
}

function retry(list: Item[], overwrite: boolean) {
  for (const i of list) {
    i.overwrite ||= overwrite;
    i.state = 'waiting';
  }
  run();
}
const inState = (s: Item['state']) => items.value.filter((i) => i.state === s);
const drop = (list: Item[]) => { items.value = items.value.filter((x) => !list.includes(x)); };
function closeUploads() {
  const active = inState('busy');
  items.value = active;
  active.forEach((i) => i.cancel?.());
  items.value = [];
}

function status(i: Item) {
  const size = fileSize(i.file.size);
  switch (i.state) {
    case 'waiting': return t('等待中 · {0}', size);
    case 'busy': return i.sent && i.sent >= i.file.size ? t('正在写入…') : `${fileSize(i.sent)} / ${size}`;
    case 'done': return t('已上传到 {0} · {1}', i.dir, size);
    default: return i.error;
  }
}

onMounted(() => document.addEventListener('pointerdown', dismiss));
onBeforeUnmount(() => {
  document.removeEventListener('pointerdown', dismiss);
  closed = true;
  items.value.forEach((i) => i.cancel?.());
});

const time = (s: string) => new Date(s).toLocaleString(dateLocale, { hour12: false, year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
const first = (async () => {
  await navigate(props.start);
  if (!path.value && props.start) await navigate(''); // the home directory
})();
</script>

<template>
  <div class="files" role="region" :aria-label="t('文件')">
    <header>
      <form v-if="editing !== undefined" class="path-form" @submit.prevent="confirmPath">
        <input ref="pathInput" v-model="editing" name="path" :aria-label="t('路径')" autocomplete="off" autocapitalize="off" spellcheck="false" @keydown.esc="editing = undefined" @blur="editing = undefined" />
      </form>
      <nav v-else ref="crumbs" class="crumbs" :aria-label="t('当前目录')" :title="t('双击可输入路径')" @dblclick="editPath">
        <button @click="navigate('/')">/</button>
        <template v-for="(s, i) in segments" :key="s.path"><span v-if="i">/</span><button @click="navigate(s.path)">{{ s.name }}</button></template>
      </nav>
      <div class="tools">
        <button :title="t('刷新')" @click="refresh"><RefreshCw :size="14" :class="{ spin: loading }" /><span>{{ t('刷新') }}</span></button>
        <button :title="t('筛选')" :aria-pressed="filter !== undefined" @click="toggleFilter"><Filter :size="14" /><span>{{ t('筛选') }}</span></button>
        <template v-if="can('files.write')">
        <button :title="t('新建目录')" :disabled="!path" @click="startCreating"><FolderPlus :size="14" /><span>{{ t('新建目录') }}</span></button>
        <button :title="t('上传文件')" :disabled="!path" @click="filePicker!.click()"><Upload :size="14" /><span>{{ t('上传文件') }}</span></button>
        <button :title="t('上传文件夹')" :disabled="!path" @click="folderPicker!.click()"><FolderUp :size="14" /><span>{{ t('上传文件夹') }}</span></button>
        </template>
        <button v-if="!only" :title="t('关闭')" :aria-label="t('关闭文件面板')" @click="emit('close')"><X :size="16" /></button>
      </div>
      <input ref="filePicker" type="file" multiple hidden @change="pick" />
      <input ref="folderPicker" type="file" webkitdirectory hidden @change="pick" />
    </header>
    <input v-if="filter !== undefined" ref="filterInput" v-model="filter" class="filter" :aria-label="t('筛选文件')" :placeholder="t('输入名称筛选')" @keydown.esc="filter = undefined" />
    <p v-if="error" class="message error" role="alert">{{ error }}</p>
    <p v-else-if="note" class="message muted" role="status">{{ note }}</p>

    <div class="listing" @scroll="menu = undefined">
      <table v-if="entries">
        <tbody>
          <tr v-if="path !== '/' && !filter?.trim()" @click="navigate(parent(path))">
            <td colspan="5"><button><CornerLeftUp :size="15" />{{ t('上级目录') }}</button></td>
          </tr>
          <tr v-for="e in matching.slice(0, maxShown)" :key="e.name" @click="open(e)" @contextmenu.prevent="showMenu(e, $event.clientX, $event.clientY)">
            <td class="entry">
              <button :title="e.dir ? t('打开 {0}', e.name) : e.link ? e.name : t('下载 {0}', e.name)">
                <Folder v-if="e.dir" :size="15" class="folder" /><Link v-else-if="e.link" :size="15" /><FileIcon v-else :size="15" /><span>{{ e.name }}</span>
              </button>
            </td>
            <td class="meta">{{ e.dir || e.link ? '' : fileSize(e.size) }}</td>
            <td class="meta wide">{{ time(e.modified) }}</td>
            <td class="meta wide">{{ e.mode }}</td>
            <td class="more"><button class="icon" :aria-label="t('{0} 的操作', e.name)" @click.stop="menuButton(e, $event)"><Ellipsis :size="15" /></button></td>
          </tr>
        </tbody>
      </table>
      <p v-if="matching.length > maxShown" class="message muted">{{ t('共 {0} 项，仅显示前 {1} 项，请通过筛选缩小范围', matching.length, maxShown) }}</p>
      <p v-else-if="entries && !matching.length" class="message muted">{{ entries.length ? t('未找到符合条件的文件') : can('files.write') ? t('空目录，可将文件拖放至此处上传') : t('空目录') }}</p>
      <p v-else-if="!entries && loading" class="message muted">{{ t('正在连接…') }}</p>
    </div>

    <section v-if="items.length" class="transfers" :aria-label="t('上传')">
      <header>
        <span>{{ t('上传 {0} / {1}', count('done'), items.length) }}</span>
        <button v-if="count('exists') > 1" class="link" @click="retry(inState('exists'), true)">{{ t('全部覆盖') }}</button>
        <button v-if="count('exists') > 1" class="link" @click="drop(inState('exists'))">{{ t('全部跳过') }}</button>
        <button v-if="count('failed') > 1" class="link" @click="retry(inState('failed'), false)">{{ t('全部重试') }}</button>
        <button class="link" @click="closeUploads">{{ count('busy', 'waiting') ? t('全部取消') : t('清除') }}</button>
      </header>
      <ul class="uploads">
        <li v-for="i in shownItems" :key="i.id">
          <span class="file" :title="i.name">{{ i.name }}</span>
          <span class="buttons">
            <button v-if="i.state === 'busy'" class="link" @click="i.cancel?.()">{{ t('取消') }}</button>
            <button v-if="i.state === 'exists'" class="link" @click="retry([i], true)">{{ t('覆盖') }}</button>
            <button v-if="i.state === 'failed'" class="link" @click="retry([i], false)">{{ t('重试') }}</button>
            <button v-if="i.state === 'exists' || i.state === 'waiting'" class="link" @click="drop([i])">{{ t('跳过') }}</button>
          </span>
          <small :class="i.state === 'done' ? 'ok' : i.state === 'failed' || i.state === 'exists' ? 'error' : 'muted'">{{ status(i) }}</small>
          <progress v-if="i.state === 'busy'" :value="i.sent" :max="i.file.size || 1" :aria-label="t('{0} 的上传进度', i.name)" />
        </li>
      </ul>
    </section>

    <div v-if="menu" ref="menuBox" class="popup file-menu" :style="{ left: `${menu.x}px`, top: `${menu.y}px` }" @keydown.esc="menu = undefined">
      <button v-if="menu.entry.dir || menu.entry.link" @click="open(menu.entry)"><Folder :size="15" />{{ t('打开') }}</button>
      <button @click="download(join(path, menu.entry.name)); menu = undefined"><Download :size="15" />{{ menu.entry.dir ? t('下载目录（zip）') : t('下载') }}</button>
      <button v-if="can('files.write')" @click="startCreating(); menu = undefined"><FolderPlus :size="15" />{{ t('新建目录') }}</button>
      <button v-if="can('files.delete')" class="error" @click="startRemoving(menu.entry)"><Trash2 :size="15" />{{ t('删除') }}</button>
    </div>

    <Modal v-if="creating !== undefined" :title="t('新建目录')" @close="creating = undefined">
      <form @submit.prevent="create">
        <label>{{ t('名称') }}<input v-model="creating" name="directory" autocomplete="off" spellcheck="false" pattern="[^\/]*[^\/\s][^\/]*" :title="t('不能包含 /')" required autofocus /></label>
        <p class="muted">{{ t('位置：{0}', path) }}</p>
        <p v-if="dialogError" class="error" role="alert">{{ dialogError }}</p>
        <button class="primary" :disabled="busy">{{ t('创建') }}</button>
      </form>
    </Modal>
    <Modal v-if="removing" :title="removing.dir ? t('删除目录') : t('删除文件')" @close="removing = undefined">
      <p><code>{{ join(path, removing.name) }}</code></p>
      <p class="muted">{{ removing.dir ? t('目录中的全部内容将一并删除，且无法恢复。') : t('删除后无法恢复。') }}</p>
      <p v-if="dialogError" class="error" role="alert">{{ dialogError }}</p>
      <div class="buttons">
        <button class="danger" :disabled="busy" @click="remove">{{ busy ? t('正在删除…') : t('删除') }}</button>
        <button class="secondary" :disabled="busy" @click="removing = undefined">{{ t('取消') }}</button>
      </div>
    </Modal>
  </div>
</template>
