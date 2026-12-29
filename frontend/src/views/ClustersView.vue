<script setup lang="ts">
import { ChevronRight, KeyRound, Link2, Network, Trash2 } from 'lucide-vue-next';
import { computed, ref } from 'vue';
import ConfirmDialog from '../components/ConfirmDialog.vue';
import JoinDialog from '../components/JoinDialog.vue';
import PageHeader from '../components/PageHeader.vue';
import SearchBox from '../components/SearchBox.vue';
import TokenDialog from '../components/TokenDialog.vue';
import { confirmAction, showError } from '../dialogs';
import { can, clusters, refresh, send, session, type Link } from '../store';
import { dateLocale, t, tr } from '../i18n';

const query = ref('');
const dialog = ref<'token' | 'join'>();
const confirming = ref<{ title: string; text: string; run: (confirm: object) => Promise<string | undefined> }>();

// Clusters that connect to each other in both directions have two rows.
const rows = computed(() =>
  clusters.value
    .filter((c) => c.name.includes(query.value.trim().toLowerCase()))
    .flatMap((c) => (c.links.length ? c.links : [undefined]).map((link) => ({ ...c, link, key: `${c.name}/${link?.direction}` }))),
);
const time = (s?: string) => (s ? new Date(s).toLocaleString(dateLocale, { hour12: false }) : '—');

function state(l?: Link) {
  if (!l || l.online) return t('在线');
  return l.enabled ? t('离线') : t('已停用');
}

async function change(method: string, name: string, link: Link, body?: object) {
  const r = await send(method, `clusters/${name}/${link.direction}`, body);
  if (r.error) showError(r.error);
  await refresh();
}

/** Like change, for what opens this cluster to another one. The user has to enter the password. */
function open(title: string, text: string, name: string, link: Link, body: object) {
  confirming.value = { title, text, run: async (confirm) => {
    const r = await send('PUT', `clusters/${name}/${link.direction}`, { ...body, ...confirm });
    if (!r.error) await refresh();
    return r.error;
  } };
}

async function toggle(name: string, link: Link) {
  if (link.enabled && !await confirmAction(t('停用与 {0} 的连接', name), t('现有会话将中断，可随时重新启用。'), t('停用'))) return;
  if (!link.enabled && link.direction === 'out') return open(t('启用与 {0} 的连接', name), t('启用后，该集群可访问本集群的全部服务。'), name, link, { enabled: true });
  change('PUT', name, link, { enabled: !link.enabled });
}

function allow(name: string, link: Link) {
  if (link.allowManage) return change('PUT', name, link, { allowManage: false });
  open(t('授权 {0} 管理本集群的服务', name), t('授权后，该集群的管理员可添加、修改和删除本集群的服务，并可借此访问本集群网络内的任意地址。本机终端和集群所在主机不在授权范围内。'), name, link, { allowManage: true });
}

async function remove(name: string, link: Link) {
  if (await confirmAction(t('移除 {0}', name), t('现有会话将中断，重新连接需使用新的加入令牌。'), t('移除'), true)) change('DELETE', name, link);
}
</script>

<template>
  <PageHeader :icon="Network" :section="t('资源')" :title="t('集群|many')" :description="t('管理集群间的单向互联：访问已接入的集群，或加入其他集群并向其开放服务')">
    <template v-if="can('clusters.manage')">
      <button class="secondary" @click="dialog = 'token'"><KeyRound :size="16" />{{ t('生成加入令牌') }}</button>
      <button v-if="session.admin" class="primary" @click="dialog = 'join'"><Link2 :size="16" />{{ t('加入其他集群') }}</button>
    </template>
  </PageHeader>
  <TokenDialog v-if="dialog === 'token'" @close="dialog = undefined" />
  <ConfirmDialog v-if="confirming" v-bind="confirming" @close="confirming = undefined" />
  <JoinDialog v-if="dialog === 'join'" @close="dialog = undefined" />

  <div class="toolbar"><span class="muted">{{ t('{0} 个在线', clusters.filter((c) => c.online).length) }}</span><SearchBox v-model="query" :label="t('搜索集群')" /></div>
  <div class="table-card links">
    <table v-if="rows.length">
      <thead><tr><th>{{ t('名称') }}</th><th>{{ t('状态') }}</th><th class="wide">{{ t('关系') }}</th><th>{{ t('服务|many') }}</th><th class="wide">{{ t('连接时间') }}</th><th><span class="sr-only">{{ t('操作') }}</span></th></tr></thead>
      <tbody>
        <tr v-for="c in rows" :key="c.key">
          <td class="name"><span class="status" :class="{ on: !c.link || c.link.online }" />{{ c.name }}<span v-if="c.self" class="badge">{{ t('本集群') }}</span><small v-if="c.version" class="version" :title="t('程序版本')">{{ c.version }}</small></td>
          <td class="muted">{{ state(c.link) }}<small v-if="c.link?.enabled && c.link.error" class="reason">{{ tr(c.link.error) }}</small></td>
          <td class="muted wide">
            <template v-if="c.link">{{ c.link.direction === 'in' ? t('已接入本集群，可访问{0}其服务', c.link.allowManage ? t('并管理') : '') : t('本集群已接入，允许其访问{0}', c.link.allowManage ? t('并管理') : '') }}<small v-if="c.link.address" class="reason">{{ c.link.address }}</small></template>
            <template v-else>—</template>
          </td>
          <td class="muted"><RouterLink v-if="c.link?.direction !== 'out' && c.online" class="services-link" :to="{ path: '/services', query: { cluster: c.name } }" :aria-label="t('查看 {0} 的服务', c.name)">{{ t('{0} 个', c.services.length) }}<ChevronRight :size="14" /></RouterLink><template v-else>—</template></td>
          <td class="muted wide">{{ time(c.link?.since) }}</td>
          <td class="action">
            <div v-if="c.link && can('clusters.manage')" class="actions">
              <template v-if="c.link.managed">
                <button v-if="c.link.direction === 'out' && (session.admin || c.link.allowManage)" class="secondary small" :title="c.link.allowManage ? t('撤销 {0} 的管理员对本集群服务的管理权限', c.name) : t('授权 {0} 的管理员管理本集群的服务', c.name)" @click="allow(c.name, c.link)">{{ c.link.allowManage ? t('撤销管理授权') : t('授权管理') }}</button>
                <button v-if="session.admin || c.link.enabled || c.link.direction === 'in'" class="secondary small" :aria-label="`${c.link.enabled ? t('停用') : t('启用')} ${c.name}`" @click="toggle(c.name, c.link)">{{ c.link.enabled ? t('停用') : t('启用') }}</button>
                <button class="icon" :aria-label="t('移除 {0}', c.name)" :title="t('移除')" @click="remove(c.name, c.link)"><Trash2 :size="15" /></button>
              </template>
              <span v-else class="badge ssh" :title="t('由配置文件管理，修改后需重启服务')">{{ t('配置文件') }}</span>
            </div>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ t('未找到符合条件的集群') }}</p>
  </div>
  <p class="total">{{ t('{0} 个集群', clusters.length) }}</p>
</template>
