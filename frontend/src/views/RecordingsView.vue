<script setup lang="ts">
import { FolderOpen, Play, Video } from 'lucide-vue-next';
import { computed, nextTick, onMounted, ref, watch } from 'vue';
import AuditFilters from '../components/AuditFilters.vue';
import FileActions from '../components/FileActions.vue';
import PageHeader from '../components/PageHeader.vue';
import Pager, { pageSize } from '../components/Pager.vue';
import SearchBox from '../components/SearchBox.vue';
import { bounds, emptyFilter, serviceTypes } from '../filters';
import { activeTab, api, can, openRecording, type Recording } from '../store';
import { dateLocale, t } from '../i18n';

const list = ref<Recording[]>();
const error = ref('');
const query = ref('');
const files = ref<Recording>();
const filter = ref(emptyFilter());
const users = computed(() => [...new Set((list.value ?? []).map((r) => r.user))].sort());

const shown = computed(() => {
  const q = query.value.trim().toLowerCase();
  const f = filter.value;
  const { from, to } = bounds(f);
  return (list.value ?? []).filter((r) => {
    const start = new Date(r.start);
    return (!from || start >= from) && (!to || start < to) &&
      (!f.user || r.user === f.user) && (!f.type || r.type === f.type) &&
      [r.user, r.cluster, r.service, r.remote].some((v) => v.toLowerCase().includes(q));
  });
});

const wanted = ref(1);
const pages = computed(() => Math.max(1, Math.ceil(shown.value.length / pageSize.value)));
const page = computed({ // the list may have become shorter
  get: () => Math.min(wanted.value, pages.value),
  set: (n) => {
    wanted.value = n;
    nextTick(() => card.value?.closest('.page')?.scrollTo(0, 0));
  },
});
const card = ref<HTMLElement>();
const onPage = computed(() => shown.value.slice((page.value - 1) * pageSize.value, page.value * pageSize.value));
watch([query, filter, pageSize], () => { wanted.value = 1; });

onMounted(load);
watch(activeTab, (id) => { if (!id) load(); }); // back from a recording or another tab
async function load() {
  try {
    const res = await api('recordings');
    if (!res.ok) throw new Error();
    list.value = await res.json();
    error.value = '';
  } catch {
    error.value = t('无法读取录像列表，请刷新页面');
  }
}

function length(r: Recording) {
  if (r.live) return t('进行中');
  if (!r.end) return t('异常中断');
  const s = Math.round((+new Date(r.end) - +new Date(r.start)) / 1000);
  const m = Math.floor(s / 60);
  return m >= 60 ? t('{0} 小时 {1} 分', Math.floor(m / 60), m % 60) : m ? t('{0} 分 {1} 秒', m, s % 60) : t('{0} 秒', s);
}
const time = (s: string) => new Date(s).toLocaleString(dateLocale, { hour12: false });
</script>

<template>
  <PageHeader :icon="Video" :section="t('审计')" :title="t('会话录像')" :description="can('recordings.view') ? t('终端、数据库和 Kubernetes 会话的录像回放与文件操作记录') : t('本人终端、数据库和 Kubernetes 会话的录像回放与文件操作记录')" />
  <div class="toolbar">
    <div class="filters"><AuditFilters v-model="filter" :users="users" /></div>
    <SearchBox v-model="query" :label="t('搜索用户、服务、集群或地址')" />
  </div>
  <div ref="card" class="table-card">
    <table v-if="shown.length">
      <thead><tr><th>{{ t('用户') }}</th><th>{{ t('服务') }}</th><th class="wide">{{ t('类型') }}</th><th class="wide">{{ t('开始时间') }}</th><th class="wide">{{ t('时长') }}</th><th class="wide">{{ t('来源地址') }}</th><th>{{ t('文件') }}</th><th><span class="sr-only">{{ t('操作') }}</span></th></tr></thead>
      <tbody>
        <tr v-for="r in onPage" :key="r.id">
          <td class="name person"><span class="status" :class="{ on: r.live }" />{{ r.user }}</td>
          <td>{{ r.service }} <span class="muted">@ {{ r.cluster }}</span></td>
          <td class="muted wide">{{ serviceTypes[r.type ?? ''] ?? '—' }}</td>
          <td class="muted wide">{{ time(r.start) }}</td>
          <td class="muted wide">{{ length(r) }}</td>
          <td class="muted wide"><code>{{ r.remote }}</code></td>
          <td><button v-if="r.files" class="services-link" @click="files = r">{{ t('{0} 项', r.files.length) }}</button><span v-else class="muted">—</span></td>
          <td class="action"><div class="actions"><button v-if="r.filesOnly" class="connect" :aria-label="t('查看 {0} 在 {1} 的文件操作', r.user, time(r.start))" @click="files = r"><FolderOpen :size="14" />{{ t('文件操作') }}</button><button v-else class="connect" :aria-label="t('回放 {0} 在 {1} 的会话', r.user, time(r.start))" @click="openRecording(r.cluster, r.service, { id: r.id, user: r.user })"><Play :size="14" />{{ t('回放') }}</button></div></td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ error || (!list ? t('正在加载…') : list.length ? t('未找到符合条件的录像') : t('暂无录像，会话建立后将自动录制。')) }}</p>
  </div>
  <Pager v-if="shown.length" v-model:page="page" :total="shown.length" :last="page === pages" />
  <FileActions v-if="files" :files="files.files" @close="files = undefined" />
</template>
