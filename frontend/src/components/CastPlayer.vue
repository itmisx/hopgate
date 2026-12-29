<script setup lang="ts">
import { Terminal } from '@xterm/xterm';
import { FolderOpen, Pause, Play } from 'lucide-vue-next';
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { api, fileSize, recordingInfo, type FileAction, type TerminalTab } from '../store';
import { fileActions } from '../filters';
import { dateLocale, t } from '../i18n';

const props = defineProps<{ tab: TerminalTab; active: boolean; live?: boolean }>();
defineEmits<{ 'update:live': [live: boolean] }>(); // for the other kinds of tabs
const recording = props.tab.recording!;
const started = ref(0);

type Event = [time: number, type: string, data: string];

const screen = ref<HTMLElement>();
const error = ref('');
const ready = ref(false);
const playing = ref(false);
const speed = ref(1);
const skipIdle = ref(true);
const position = ref(0);
const duration = ref(0);

const term = new Terminal({
  disableStdin: true,
  scrollback: 10000,
  fontSize: 14,
  fontFamily: '"IBM Plex Mono", ui-monospace, Menlo, Consolas, monospace',
  theme: { background: '#0f1325', foreground: '#dfe3ea', cursor: '#8296e6' },
});
let size = { cols: 80, rows: 24 };
let raw: Event[] = [];
let times: number[] = []; // when to show each event, pauses shortened if wanted
/** Files are not on the screen; at is as in times. */
const files = ref<(FileAction & { at: number })[]>([]);
let index = 0;
let frame = 0;
let last = 0;

async function load() {
  try {
    const [res, info] = await Promise.all([api(`recordings/${encodeURIComponent(recording.id)}`), recordingInfo(recording.id)]);
    if (!res.ok) throw new Error();
    const lines = (await res.text()).split('\n').filter(Boolean);
    const header = JSON.parse(lines[0]);
    started.value = +new Date(info.start);
    files.value = (info.files ?? []).map((f) => ({ ...f, at: 0 }));
    size = { cols: header.width, rows: header.height };
    for (const l of lines.slice(1)) {
      try {
        raw.push(JSON.parse(l));
      } catch {
        break; // last line of a session that is still being written
      }
    }
  } catch {
    error.value = t('无法读取该录像');
    return;
  }
  await document.fonts.load('14px "IBM Plex Mono"').catch(() => {});
  if (!screen.value) return;
  term.open(screen.value);
  schedule();
  // A little earlier, to see how it came about.
  seek(recording.at ? Math.min(duration.value, Math.max(0, shownAt(seconds(recording.at)) - 3)) : 0);
  ready.value = true;
  if (props.active) toggle();
}
// The terminal cannot be measured while it is hidden.
onMounted(() => { if (props.active) load(); });
let begun = props.active;
watch(() => props.active, (active) => {
  if (active && !begun) {
    begun = true;
    load();
  } else if (!active && playing.value) toggle();
});
onBeforeUnmount(() => {
  cancelAnimationFrame(frame);
  term.dispose();
});

/** Time since the start of the session. */
const seconds = (time: string) => Math.max(0, (+new Date(time) - started.value) / 1000);

// Something happened at these times of the session, and is shown at those.
let actual: number[] = [];
let shown: number[] = [];

function schedule() {
  actual = [...raw.map(([at]) => at), ...files.value.map((f) => seconds(f.time))].sort((a, b) => a - b);
  let t = 0;
  shown = actual.map((at, i) => (t += pause(at - (actual[i - 1] ?? 0))));
  times = raw.map(([at]) => shownAt(at));
  for (const f of files.value) f.at = shownAt(seconds(f.time));
  duration.value = t;
}
const pause = (s: number) => (skipIdle.value ? Math.min(s, 1.5) : s);
function shownAt(at: number) {
  let from = 0;
  let to = actual.length; // the first that is later
  while (from < to) {
    const mid = (from + to) >> 1;
    if (actual[mid] <= at) from = mid + 1;
    else to = mid;
  }
  return from ? shown[from - 1] + pause(at - actual[from - 1]) : pause(at);
}
watch(skipIdle, () => {
  const done = shown.filter((at) => at <= position.value).length;
  schedule();
  seek(done ? shown[done - 1] : 0);
});

// Close ones share a mark, as there may be thousands.
const marks = computed(() => {
  const all = new Map<number, (FileAction & { at: number })[]>();
  for (const f of files.value) {
    const place = duration.value ? Math.round((f.at / duration.value) * 100) : 0;
    all.set(place, [...(all.get(place) ?? []), f]);
  }
  return [...all].map(([place, list]) => ({
    place, at: list[0].at, failed: list.some((f) => f.failed),
    text: list.length > 1 ? t('{0} 项文件操作', list.length) : describe(list[0]),
  }));
});
const describe = (f: FileAction) => `${fileActions[f.action] ?? f.action} ${f.path}${f.bytes ? ` (${fileSize(f.bytes)})` : ''}`;
/** Those that have just been done. */
const current = computed(() => files.value.filter((f) => f.at <= position.value && position.value - f.at < 3 * speed.value));

function show(until: number) {
  let out = '';
  for (; index < raw.length && times[index] <= until; index++) {
    const [, type, data] = raw[index];
    if (type === 'o') out += data;
    else if (type === 'r') {
      const [cols, rows] = data.split('x').map(Number);
      const text = out;
      out = '';
      term.write(text, () => term.resize(cols, rows));
    }
  }
  if (out) term.write(out);
  position.value = until;
}

function seek(to: number) {
  if (to < position.value || index === 0) {
    // Through the write queue, so that it happens after pending output.
    term.write('\x1bc', () => term.resize(size.cols, size.rows));
    index = 0;
  }
  show(to);
}

function tick(now: number) {
  const next = position.value + ((now - last) / 1000) * speed.value;
  last = now;
  show(Math.min(next, duration.value));
  if (next >= duration.value) playing.value = false;
  else frame = requestAnimationFrame(tick);
}

function toggle() {
  playing.value = !playing.value;
  cancelAnimationFrame(frame);
  if (!playing.value) return;
  if (position.value >= duration.value) seek(0);
  last = performance.now();
  frame = requestAnimationFrame(tick);
}

const clock = (s: number) => `${Math.floor(s / 60)}:${String(Math.floor(s % 60)).padStart(2, '0')}`;
</script>

<template>
  <div class="player">
    <header>
      <h1>{{ recording.user }} · {{ tab.service }} @ {{ tab.cluster }}</h1>
      <span v-if="started" class="muted">{{ new Date(started).toLocaleString(dateLocale, { hour12: false }) }}</span>
    </header>
    <p v-if="error" class="empty error" role="alert">{{ error }}</p>
    <div v-show="!error" class="stage">
      <div class="cast"><div ref="screen" /></div>
      <ul v-if="ready && current.length" class="file-notes">
        <li v-for="(f, i) in current.slice(-3)" :key="i"><FolderOpen :size="15" /><span>{{ fileActions[f.action] ?? f.action }}</span><code>{{ f.path }}</code><small v-if="f.bytes" class="muted">{{ fileSize(f.bytes) }}</small><small v-if="f.failed" class="error">{{ t('未完成') }}</small></li>
        <li v-if="current.length > 3" class="muted">{{ t('另有 {0} 项文件操作', current.length - 3) }}</li>
      </ul>
    </div>
    <div v-if="ready" class="controls">
      <button class="icon" :aria-label="playing ? t('暂停') : t('播放')" @click="toggle"><Pause v-if="playing" :size="18" /><Play v-else :size="18" /></button>
      <div class="track">
        <input type="range" min="0" :max="duration" step="any" :value="position" :aria-label="t('播放位置')" @input="seek(+($event.target as HTMLInputElement).value)" />
        <button v-for="m in marks" :key="m.place" class="mark" :class="{ failed: m.failed }" :style="{ '--at': m.place / 100 }" :title="m.text" :aria-label="t('跳转到：{0}', m.text)" @click="seek(m.at)" />
      </div>
      <code>{{ clock(position) }} / {{ clock(duration) }}</code>
      <label><input v-model="skipIdle" type="checkbox" />{{ t('跳过空闲') }}</label>
      <select v-model.number="speed" :aria-label="t('播放速度')"><option v-for="s in [1, 2, 4, 8]" :key="s" :value="s">{{ s }}×</option></select>
    </div>
  </div>
</template>
