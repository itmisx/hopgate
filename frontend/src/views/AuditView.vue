<script setup lang="ts">
import { FileText, FolderOpen, Play, ScrollText } from 'lucide-vue-next';
import { nextTick, onMounted, ref, watch } from 'vue';
import AuditFilters from '../components/AuditFilters.vue';
import FileActions from '../components/FileActions.vue';
import Modal from '../components/Modal.vue';
import PageHeader from '../components/PageHeader.vue';
import Pager, { pageSize } from '../components/Pager.vue';
import SearchBox from '../components/SearchBox.vue';
import { showError } from '../dialogs';
import { bounds, emptyFilter, isFiltered, serviceTypes } from '../filters';
import { api, openRecording, recordingInfo, type Recording } from '../store';
import { dateLocale, t, tr, trNote } from '../i18n';

interface Event { time: string; user?: string; account?: string; remote: string; action: string; cluster?: string; service?: string; type?: string; detail?: string; result?: string; failed?: boolean; recording?: string; filesOnly?: boolean }

const kinds = [
  { id: '', label: t('全部') },
  { id: 'login', label: t('登录认证') },
  { id: 'use', label: t('服务访问') },
  { id: 'file', label: t('文件传输') },
  { id: 'config', label: t('配置变更') },
];
const actions: Record<string, string> = {
  'login.ok': t('登录'), 'login.failed': t('登录失败'), 'login.logout': t('退出登录'),
  'login.denied': t('无权访问'),
  'terminal.open': t('打开终端'), 'terminal.blocked': t('拦截命令'), 'sql.open': t('打开数据库'), 'sql.run': t('执行 SQL'), 'sql.database': t('切换数据库'),
  'k8s.open': t('打开 Kubernetes'), 'k8s.request': t('操作 Kubernetes'), 'web.request': t('访问 Web 应用'),
  'file.open': t('访问文件'), 'file.upload': t('上传文件'), 'file.download': t('下载文件'), 'file.mkdir': t('新建目录'), 'file.delete': t('删除文件'),
  'config.password': t('修改密码'), 'config.totp_on': t('启用两步验证'), 'config.totp_off': t('关闭两步验证'),
  'config.service_add': t('添加服务'), 'config.service_edit': t('修改服务'), 'config.service_remove': t('删除服务'),
  'config.host_key': t('重置主机指纹'), 'config.join_token': t('生成加入令牌'), 'config.join': t('加入集群'),
  'config.link_on': t('恢复连接'), 'config.link_off': t('停用连接'), 'config.link_remove': t('移除连接'),
  'config.oidc': t('修改单点登录设置'),
  'config.user_add': t('添加用户'), 'config.user_edit': t('分配角色'), 'config.user_on': t('启用用户'), 'config.user_off': t('停用用户'),
  'config.user_remove': t('删除用户'), 'config.user_password': t('重置用户密码'), 'config.user_totp': t('重置用户两步验证'),
  'config.role_add': t('添加角色'), 'config.role_edit': t('修改角色'), 'config.role_remove': t('删除角色'),
  'config.export': t('导出数据'), 'config.import': t('恢复数据'),
  'config.manage_on': t('授权远程管理'), 'config.manage_off': t('撤销管理授权'),
};

const kind = ref('');
const query = ref('');
const list = ref<Event[]>();
const next = ref('');
/** Where the pages up to the current one start, see next. New events don't move them. */
const starts = ref(['']);
const total = ref({ total: 0, more: false });
const card = ref<HTMLElement>();
const filter = ref(emptyFilter());
const users = ref<string[]>([]);
const detail = ref<Event>();
const files = ref<Recording>();
let range: ReturnType<typeof bounds> = {}; // of what is shown
const error = ref('');
const loading = ref(false);
let generation = 0;

async function load(page = 1) {
  const current = ++generation;
  loading.value = true;
  const q = new URLSearchParams({ kind: kind.value, q: query.value, user: filter.value.user, type: filter.value.type, limit: String(pageSize.value) });
  const before = page > 1 ? [...starts.value, next.value].slice(0, page) : [''];
  if (page > 1) q.set('before', before[page - 1]);
  else range = bounds(filter.value);
  if (range.from) q.set('from', range.from.toISOString());
  if (range.to) q.set('to', range.to.toISOString());
  try {
    const res = await api(`audit?${q}`);
    if (!res.ok) throw new Error();
    const found = await res.json();
    if (current !== generation) return;
    const turned = page !== starts.value.length;
    list.value = found.events;
    next.value = found.next;
    starts.value = before;
    if (page === 1) total.value = { total: found.total, more: !!found.more };
    error.value = '';
    if (turned) nextTick(() => card.value?.closest('.page')?.scrollTo(0, 0));
  } catch {
    if (current === generation) error.value = t('无法读取操作日志，请刷新页面');
  } finally {
    if (current === generation) loading.value = false;
  }
}
async function loadUsers() {
  try {
    const res = await api('audit/users');
    if (res.ok) users.value = await res.json();
  } catch { /* the list of events reports it */ }
}
onMounted(() => { load(); loadUsers(); });
watch([kind, filter, pageSize], () => load());
let typing = 0;
watch(query, () => {
  clearTimeout(typing);
  typing = window.setTimeout(() => load(), 300);
});

const account = (e: Event) => (e.account?.startsWith('password') ? t('本地账号') : e.account?.startsWith('oidc:') ? t('单点登录 {0}', e.account.slice(5)) : e.account?.startsWith('cluster:') ? t('通过集群 {0}', e.account.slice(8)) : '');
function replay(e: Event) {
  detail.value = undefined;
  openRecording(e.cluster ?? '', e.service ?? '', { id: e.recording!, user: e.user ?? '', at: e.time });
}
async function showFiles(e: Event) {
  try {
    const info = await recordingInfo(e.recording!);
    detail.value = undefined;
    files.value = info;
  } catch {
    showError(t('无法读取该会话的记录，可能已被清理，或当前账号无权查看。'));
  }
}
/** What was written by the server is translated, what users did is not. */
const content = (e: Event) => (/^(config|login)\./.test(e.action) ? tr(e.detail) : trNote(e.detail ?? ''));
const time = (s: string) => new Date(s).toLocaleString(dateLocale, { hour12: false });
</script>

<template>
  <PageHeader :icon="ScrollText" :section="t('审计')" :title="t('操作日志')" :description="t('记录用户登录、服务访问、文件传输及配置变更，支持检索与追溯')" />
  <div class="toolbar">
    <div class="segments" role="group" :aria-label="t('按类型筛选')">
      <button v-for="k in kinds" :key="k.id" :aria-pressed="kind === k.id" @click="kind = k.id">{{ k.label }}</button>
    </div>
    <div class="filters">
      <AuditFilters v-model="filter" :users="users" />
      <SearchBox v-model="query" :label="t('搜索用户、服务、SQL、地址等')" />
    </div>
  </div>
  <div ref="card" class="table-card">
    <table v-if="list?.length">
      <thead><tr><th>{{ t('时间') }}</th><th class="wide">{{ t('用户') }}</th><th class="wide">{{ t('操作') }}</th><th>{{ t('内容') }}</th><th class="wide">{{ t('来源地址') }}</th><th><span class="sr-only">{{ t('查看') }}</span></th></tr></thead>
      <tbody>
        <tr v-for="(e, i) in list" :key="i">
          <td class="muted">{{ time(e.time) }}</td>
          <td class="wide person">{{ e.user || '—' }}</td>
          <td class="wide verb" :class="{ error: e.failed }">{{ actions[e.action] ?? e.action }}</td>
          <td class="object">
            <div class="narrow"><span :class="{ error: e.failed }">{{ actions[e.action] ?? e.action }}</span> <span class="muted">{{ e.user }}</span></div>
            <template v-if="e.service">{{ e.service }} <span class="muted">@ {{ e.cluster }}</span></template>
            <template v-else-if="e.cluster && e.action !== 'config.join_token'">{{ e.cluster }}</template>
            <code v-if="e.detail" class="detail" :title="content(e)">{{ content(e) }}</code>
            <small v-if="e.result" :class="e.failed ? 'error' : 'muted'">{{ tr(e.result) }}</small>
          </td>
          <td class="muted wide"><code>{{ e.remote }}</code></td>
          <td class="action"><div class="actions">
            <button class="icon" :title="t('查看详情')" :aria-label="t('{0} {1}的详情', time(e.time), actions[e.action] ?? e.action)" @click="detail = e"><FileText :size="14" /></button>
            <button v-if="e.recording && e.filesOnly" class="icon" :title="t('查看该会话的文件操作')" :aria-label="t('查看 {0} 在 {1} 的文件操作', e.user, time(e.time))" @click="showFiles(e)"><FolderOpen :size="14" /></button>
            <button v-else-if="e.recording" class="icon" :title="t('从该操作处回放')" :aria-label="t('回放 {0} 在 {1} 的会话', e.user, time(e.time))" @click="replay(e)"><Play :size="14" /></button>
          </div></td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ error || (!list ? t('正在加载…') : kind || query || isFiltered(filter) ? t('未找到符合条件的记录') : t('暂无记录')) }}</p>
  </div>
  <p v-if="error && list?.length" class="error" role="alert">{{ error }}</p>
  <Pager v-if="list?.length" :page="starts.length" v-bind="total" :last="!next" :disabled="loading" @update:page="load" />
  <Modal v-if="detail" class="large" :title="actions[detail.action] ?? detail.action" @close="detail = undefined">
    <dl class="event">
      <dt>{{ t('时间') }}</dt><dd>{{ time(detail.time) }}</dd>
      <dt>{{ t('用户') }}</dt><dd>{{ detail.user || '—' }} <span v-if="account(detail)" class="muted">{{ account(detail) }}</span></dd>
      <dt>{{ t('来源地址') }}</dt><dd>{{ detail.remote }}</dd>
      <template v-if="detail.service"><dt>{{ t('服务') }}</dt><dd>{{ detail.service }} <span v-if="detail.type" class="muted">{{ serviceTypes[detail.type] ?? detail.type }}</span></dd></template>
      <template v-if="detail.cluster"><dt>{{ t('集群') }}</dt><dd>{{ detail.cluster }}</dd></template>
      <dt>{{ t('结果') }}</dt><dd :class="{ error: detail.failed }">{{ tr(detail.result) || (detail.failed ? t('失败') : t('成功')) }}</dd>
    </dl>
    <pre v-if="detail.detail" class="event-text" tabindex="0" :aria-label="t('内容')">{{ content(detail) }}</pre>
    <button v-if="detail.recording && detail.filesOnly" class="primary replay" @click="showFiles(detail)"><FolderOpen :size="16" />{{ t('查看该会话的文件操作') }}</button>
    <button v-else-if="detail.recording" class="primary replay" @click="replay(detail)"><Play :size="16" />{{ t('从该操作处回放') }}</button>
  </Modal>
  <FileActions v-if="files" :files="files.files" @close="files = undefined" />
</template>
