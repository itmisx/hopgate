<script setup lang="ts">
import { FitAddon } from '@xterm/addon-fit';
import { Terminal } from '@xterm/xterm';
import { FolderOpen } from 'lucide-vue-next';
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue';
import { openLink } from '../link';
import { can, tabTitle, type TerminalTab } from '../store';
import FilePanel from './FilePanel.vue';
import { t } from '../i18n';

const props = defineProps<{ tab: TerminalTab; active: boolean }>();
const live = defineModel<boolean>('live', { required: true });

const screen = ref<HTMLElement>();
const accept = ref<HTMLButtonElement>();
const stage = ref<'form' | 'hostkey' | 'connecting' | 'live' | 'lost' | 'ended'>(props.tab.direct || props.tab.session ? 'connecting' : 'form');
const message = ref(''); // error, fingerprint or reason for the end
const form = reactive({ username: '', password: '', privateKey: '', passphrase: '' });

const term = new Terminal({
  cursorBlink: true,
  scrollback: 10000,
  fontSize: 14,
  fontFamily: '"IBM Plex Mono", ui-monospace, Menlo, Consolas, monospace',
  theme: { background: '#0f1325', foreground: '#dfe3ea', cursor: '#8296e6', selectionBackground: '#3a4470' },
});
const fit = new FitAddon();
term.loadAddon(fit);
const encoder = new TextEncoder();
let replay = 0; // bytes of old output still to come
let muted = false; // while the terminal reads those, or it would answer old questions again
const terminalId = ref(''); // of the live terminal, for file transfers
const filesOpen = ref(false);
const filesLoaded = ref(false); // from the first use on
const filesOnly = ref(false); // the user must not open terminals
const cwd = ref(''); // of the shell, if it tells
const panel = ref<InstanceType<typeof FilePanel>>();

function showFiles(show: boolean) {
  filesOpen.value = show;
  filesLoaded.value ||= show;
}
// Two common ways for shells to report their directory.
term.parser.registerOscHandler(7, (d) => {
  try {
    cwd.value = decodeURIComponent(d.replace(/^file:\/\/[^/]*/, ''));
  } catch { /* malformed */ }
  return true;
});
term.parser.registerOscHandler(1337, (d) => {
  if (!d.startsWith('CurrentDir=')) return false;
  cwd.value = d.slice('CurrentDir='.length);
  return true;
});

const hasFiles = (e: DragEvent) => live.value && !props.tab.pod && can('files.write') && !!e.dataTransfer?.types.includes('Files');
function dragOver(e: DragEvent) {
  if (!hasFiles(e)) return;
  e.preventDefault();
  showFiles(true);
}
function drop(e: DragEvent) {
  if (!hasFiles(e)) return;
  e.preventDefault();
  panel.value?.add(e.dataTransfer!);
}

const link = openLink(props.tab, {
  start: () => ({ type: 'start', cols: term.cols, rows: term.rows, ...(props.tab.direct ? {} : form) }),
  ready(m) {
    form.password = form.privateKey = form.passphrase = '';
    if (!m.resumed || m.reset) term.reset();
    replay = m.reset ? m.replay ?? 0 : 0;
    muted = replay > 0;
    if (!m.resumed) {
      cwd.value = '';
      filesOpen.value = filesLoaded.value = false;
    }
    terminalId.value = m.id ?? '';
    live.value = true;
    stage.value = 'live';
    filesOnly.value = !!m.filesOnly;
    if (m.filesOnly) {
      showFiles(true);
      return;
    }
    link.send({ type: 'resize', cols: term.cols, rows: term.rows });
    if (props.active) term.focus();
  },
  output(b) {
    if (!replay) {
      term.write(b);
      return;
    }
    replay = Math.max(0, replay - b.length);
    term.write(b, replay ? undefined : () => { muted = false; });
  },
  async message(m) {
    if (m.type !== 'hostkey') return;
    stage.value = 'hostkey';
    message.value = m.message ?? '';
    await nextTick();
    accept.value?.focus();
  },
  lost() {
    live.value = false;
    stage.value = 'lost';
  },
  end(text, why) {
    if (why === 'failed') {
      failed(text);
      return;
    }
    live.value = false;
    stage.value = 'ended';
    message.value = text;
  },
});
term.onData((d) => { if (live.value && !muted) link.sendBytes(encoder.encode(d)); });
term.onBinary((d) => { if (live.value && !muted) link.sendBytes(Uint8Array.from(d, (c) => c.charCodeAt(0))); });
term.onResize(({ cols, rows }) => {
  props.tab.size = { cols, rows };
  if (live.value) link.send({ type: 'resize', cols, rows });
});

const observer = new ResizeObserver(() => { if (props.active) fit.fit(); });

onMounted(async () => {
  // Cell size is measured once, so the font has to be there before.
  await document.fonts.load('14px "IBM Plex Mono"').catch(() => {});
  if (!screen.value) return;
  term.open(screen.value);
  if (props.active) fit.fit();
  else if (props.tab.size) term.resize(props.tab.size.cols, props.tab.size.rows); // can't be measured yet
  observer.observe(screen.value);
  if (stage.value === 'connecting') connect();
});
onBeforeUnmount(() => {
  observer.disconnect();
  link.close();
  term.dispose();
});
watch(() => props.active, async (active) => {
  if (!active) return;
  await nextTick();
  fit.fit();
  if (live.value && !filesOnly.value) term.focus();
});

const open = computed(() => stage.value === 'live' || stage.value === 'lost');

function failed(text: string) {
  live.value = false;
  message.value = text;
  stage.value = props.tab.direct ? 'ended' : 'form';
}

function connect() {
  stage.value = 'connecting';
  message.value = '';
  link.connect();
}

function reject() {
  link.abandon();
  failed('');
}

function again() {
  if (props.tab.direct || props.tab.session) connect();
  else {
    stage.value = 'form';
    message.value = '';
  }
}
</script>

<template>
  <section class="terminal" :class="{ split: filesOpen && open, 'files-only': filesOnly && open }" :aria-label="t('{0} 终端', tabTitle(tab))" @dragover="dragOver" @drop="drop">
    <div v-if="open" class="terminal-bar">
      <span>{{ tabTitle(tab) }} <span class="muted">@ {{ tab.pod ? `${tab.pod.namespace} · ${tab.service} · ` : '' }}{{ tab.cluster }}</span></span>
      <span v-if="!filesOnly && !(can('terminal.write') && can('terminal.delete'))" class="badge ssh" :title="t('命令按内容识别并尽力拦截，拦截记录将写入操作日志')">{{ can('terminal.write') ? t('禁止删除类命令') : can('terminal.delete') ? t('禁止修改类命令') : t('仅允许查看类命令') }}</span>
      <button v-if="!tab.pod && !filesOnly && can('files.read')" :aria-expanded="filesOpen" @click="showFiles(!filesOpen)"><FolderOpen :size="14" />{{ t('文件') }}</button>
    </div>
    <div ref="screen" class="screen" />
    <FilePanel v-if="open && filesLoaded" v-show="filesOpen" ref="panel" :key="terminalId" :terminal="terminalId" :start="cwd" :only="filesOnly" @close="filesOpen = false; term.focus()" />
    <div v-if="stage === 'form' || stage === 'hostkey' || (stage === 'connecting' && !tab.direct && !tab.session)" class="overlay">
      <div v-if="stage === 'hostkey'" class="card" role="alertdialog" :aria-label="t('核对主机指纹')">
        <h1>{{ t('首次连接，请核对主机指纹') }}</h1>
        <code class="fingerprint">{{ message }}</code>
        <p class="muted">{{ t('确认后将记录该指纹，后续如发生变化将拒绝连接。') }}</p>
        <div class="buttons">
          <button ref="accept" class="primary" @click="stage = 'connecting'; link.send({ type: 'accept' })">{{ t('信任并连接') }}</button>
          <button class="secondary" @click="reject">{{ t('取消') }}</button>
        </div>
      </div>
      <form v-else class="card" @submit.prevent="connect">
        <div>
          <h1>{{ tab.service }}</h1>
          <p class="muted">{{ t('使用目标服务器的系统账号登录') }}</p>
        </div>
        <label>{{ t('用户名') }}<input v-model="form.username" name="ssh-username" autocomplete="off" autocapitalize="off" spellcheck="false" autofocus required /></label>
        <label>{{ t('密码') }}<input v-model="form.password" name="ssh-password" type="password" autocomplete="off" /></label>
        <details>
          <summary>{{ t('使用私钥登录') }}</summary>
          <label>{{ t('私钥内容') }}<textarea v-model="form.privateKey" name="ssh-key" spellcheck="false" placeholder="-----BEGIN OPENSSH PRIVATE KEY-----" /></label>
          <label>{{ t('私钥口令（如有）') }}<input v-model="form.passphrase" type="password" autocomplete="off" /></label>
        </details>
        <p v-if="message" class="error" role="alert">{{ message }}</p>
        <button class="primary" :disabled="stage === 'connecting'">{{ stage === 'connecting' ? t('正在连接…') : t('连接') }}</button>
      </form>
    </div>
    <div v-else-if="stage !== 'live'" class="ended" role="status">
      <span>{{ stage === 'connecting' ? t('正在连接…') : stage === 'lost' ? t('连接中断，正在重新连接…') : message }}</span>
      <button v-if="stage === 'ended'" class="secondary" @click="again">{{ tab.session ? t('在此窗口继续') : t('重新连接') }}</button>
    </div>
  </section>
</template>
