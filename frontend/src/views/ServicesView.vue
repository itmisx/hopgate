<script setup lang="ts">
import { Check, ChevronsRight, CircleQuestionMark, Copy, Database, ExternalLink, FingerprintPattern, FolderOpen, Globe, LayoutGrid, Lock, Pencil, Plus, ShipWheel, SquareTerminal, Trash2 } from 'lucide-vue-next';
import { computed, ref, shallowRef } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHeader from '../components/PageHeader.vue';
import SearchBox from '../components/SearchBox.vue';
import ServiceDialog from '../components/ServiceDialog.vue';
import { confirmAction, showError } from '../dialogs';
import { base, can, clusters, manageable, openTerminal, refresh, send, services, session, type ServiceForm, type ServiceType } from '../store';
import { comma, t } from '../i18n';

const filters = [
  { id: 'all', label: t('全部'), types: [] },
  { id: 'terminal', label: t('终端'), types: ['terminal', 'ssh'] },
  { id: 'web', label: 'Web', types: ['web'] },
  { id: 'database', label: t('数据库'), types: ['mysql', 'postgres'] },
  { id: 'k8s', label: 'K8s', types: ['k8s'] },
] as { id: string; label: string; types: ServiceType[] }[];
const filter = shallowRef(filters[0]); // compared by identity
const query = ref('');
const copied = ref('');
// Clusters we joined can use our services, but show us none of theirs.
const sources = computed(() => clusters.value.filter((c) => c.self || c.links.some((l) => l.direction === 'in')));
// Kept in the address, so that the list of clusters can link here.
const route = useRoute();
const router = useRouter();
const cluster = computed({
  get: () => sources.value.find((c) => c.name === route.query.cluster)?.name ?? '', // empty means all
  set: (v) => { router.replace({ query: v ? { cluster: v } : {} }); },
});
const editing = ref<{ cluster: string; form?: ServiceForm }>();
// The cluster that is shown, if it lets us.
const add = () => { editing.value = { cluster: manageable.value.includes(cluster.value) ? cluster.value : session.cluster }; };

const labels = { '': t('未知类型'), web: 'Web', ssh: t('SSH · 需认证'), terminal: t('终端 · 免认证'), mysql: 'MySQL', postgres: 'PostgreSQL', k8s: 'Kubernetes' };
const icons = { '': CircleQuestionMark, web: Globe, ssh: SquareTerminal, terminal: SquareTerminal, mysql: Database, postgres: Database, k8s: ShipWheel };

const shown = computed(() => {
  const q = query.value.trim().toLowerCase();
  return services.value.filter(
    (s) =>
      (!cluster.value || s.cluster === cluster.value) &&
      (!filter.value.types.length || filter.value.types.includes(s.type)) &&
      [s.name, s.cluster, s.target].some((v) => v.toLowerCase().includes(q)),
  );
});

async function copy(key: string, text: string) {
  await navigator.clipboard.writeText(text);
  copied.value = key;
  setTimeout(() => { if (copied.value === key) copied.value = ''; }, 1500);
}
async function remove(cluster: string, name: string) {
  if (!await confirmAction(t('删除服务 {0}', name), t('将从集群 {0} 中删除该服务，正在使用该服务的连接将中断。', cluster), t('删除'), true)) return;
  const r = await send('DELETE', `services/${name}?${new URLSearchParams({ cluster })}`);
  if (r.error) showError(r.error);
  await refresh();
}
async function resetHostKey(cluster: string, name: string) {
  if (!await confirmAction(t('重置 {0} 的主机指纹', name), t('仅在确认服务器已重装或更换后执行此操作，否则可能遭受中间人攻击。重置后，下次连接时将记录新的指纹。'), t('重置'), true)) return;
  const r = await send('DELETE', `host-keys/${cluster}/${name}`);
  if (r.error) showError(r.error);
  await refresh();
}
const empty = computed(() => {
  const c = sources.value.find((x) => x.name === cluster.value);
  if (c && !c.online) return t('集群 {0} 离线，无法获取服务列表。', c.name);
  if (c && !c.services.length) return c.self ? t('本集群暂无服务。') : manageable.value.includes(c.name) ? t('集群 {0} 暂无服务。可点击“添加服务”进行添加。', c.name) : t('集群 {0} 暂无服务，请在该集群的控制台中添加。如需在此处添加，须由该集群在“集群”页面授权本集群管理。', c.name);
  if (services.value.length) return t('未找到符合条件的服务');
  return can('services.manage') ? t('暂无服务。可点击“添加服务”发布本集群的终端、Web 应用、数据库或 Kubernetes，或在“集群”页面接入其他集群。') : t('暂无可用服务，请联系管理员。');
});
const filesOnly = (type: ServiceType) => (type === 'ssh' || type === 'terminal') && !can('terminal.open');
const canCopy = 'clipboard' in navigator; // needs HTTPS or localhost
</script>

<template>
  <PageHeader :icon="LayoutGrid" :section="t('资源')" :title="t('服务|many')" :description="t('统一访问各集群发布的终端、Web 应用、数据库与 Kubernetes')">
    <button v-if="manageable.length" class="primary" @click="add"><Plus :size="16" />{{ t('添加服务') }}</button>
  </PageHeader>
  <ServiceDialog v-if="editing" :edit="editing.form" :cluster="editing.cluster" @close="editing = undefined" />
  <div class="toolbar">
    <div class="filters">
      <label class="cluster-filter">{{ t('集群') }}
        <select v-model="cluster">
          <option value="">{{ t('全部') }}</option>
          <option v-for="c in sources" :key="c.name" :value="c.name">{{ c.name }}{{ c.self ? t('（本集群）') : c.online ? '' : t('（离线）') }}</option>
        </select>
      </label>
      <div class="segments" role="group" :aria-label="t('按类型筛选')">
        <button v-for="f in filters" :key="f.id" :aria-pressed="filter === f" @click="filter = f">{{ f.label }}</button>
      </div>
    </div>
    <SearchBox v-model="query" :label="t('搜索名称、集群或地址')" />
  </div>

  <div class="table-card">
    <table v-if="shown.length">
      <thead>
        <tr><th>{{ t('名称') }}</th><th class="wide">{{ t('类型') }}</th><th>{{ t('集群') }}</th><th class="wide">{{ t('地址') }}</th><th><span class="sr-only">{{ t('操作') }}</span></th></tr>
      </thead>
      <tbody>
        <tr v-for="s in shown" :key="s.key">
          <td class="name">
            <span class="status on" :title="t('在线')" />{{ s.name }}
            <span v-if="s.allowedRoles" class="limited" :title="t('仅限以下角色使用：{0}', s.allowedRoles.join(comma))"><Lock :size="13" /><span class="sr-only">{{ t('仅限以下角色使用：{0}', s.allowedRoles.join(comma)) }}</span></span>
          </td>
          <td class="wide">
            <span class="badge" :class="s.type"><component :is="icons[s.type]" :size="13" />{{ labels[s.type] }}</span>
          </td>
          <td class="muted">{{ s.cluster }}</td>
          <td class="wide">
            <span class="target"><code :title="s.target">{{ s.target }}</code>
              <button v-if="canCopy" class="icon" :aria-label="t('复制 {0} 的地址', s.name)" :title="t('复制')" @click="copy(s.key, s.target)">
                <Check v-if="copied === s.key" :size="14" /><Copy v-else :size="14" />
              </button>
            </span>
          </td>
          <td class="action"><div class="actions">
            <button v-if="s.hostKey" class="icon" :aria-label="t('重置 {0} 的主机指纹', s.name)" :title="t('重置主机指纹')" @click="resetHostKey(s.cluster, s.name)"><FingerprintPattern :size="15" /></button>
            <template v-if="s.settings">
              <button class="icon" :aria-label="t('编辑 {0}', s.name)" :title="t('编辑')" @click="editing = { cluster: s.cluster, form: s.settings }"><Pencil :size="15" /></button>
              <button class="icon" :aria-label="t('删除 {0}', s.name)" :title="t('删除')" @click="remove(s.cluster, s.name)"><Trash2 :size="15" /></button>
            </template>
            <span v-if="s.outdated" class="badge ssh" :title="s.usable ? t('本集群的版本过低，无法编辑该服务，请升级本集群') : t('本集群的版本过低，无法使用该服务，请升级本集群')">{{ t('需要升级') }}</span>
            <span v-if="!s.usable" class="muted">{{ s.outdated ? '' : t('无使用权限') }}</span>
            <a v-else-if="s.type === 'web'" class="connect" :href="`${base}open/${s.cluster}/${s.name}`" target="_blank" rel="noopener" :aria-label="t('访问 {0}', s.name)"><ExternalLink :size="15" />{{ t('访问') }}</a>
            <button v-else-if="filesOnly(s.type)" class="connect" :aria-label="t('浏览 {0} 的文件', s.name)" @click="openTerminal(s.cluster, s)"><FolderOpen :size="15" />{{ t('文件') }}</button>
            <button v-else class="connect" :aria-label="t('连接 {0}', s.name)" @click="openTerminal(s.cluster, s)"><ChevronsRight :size="15" />{{ t('连接') }}</button>
          </div></td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ empty }}</p>
  </div>
  <p class="total">{{ t('{0} 个服务', shown.length) }}</p>
</template>
