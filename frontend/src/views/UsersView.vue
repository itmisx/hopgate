<script setup lang="ts">
import { Ban, CircleCheck, KeyRound, Plus, ShieldOff, Trash2, UserRoundCog, Users } from 'lucide-vue-next';
import { computed, onMounted, ref, shallowRef } from 'vue';
import { adminRole, defaultRole, loadAccess, loadError, passwordLogin, users, type User } from '../access';
import ConfirmDialog from '../components/ConfirmDialog.vue';
import PageHeader from '../components/PageHeader.vue';
import PasswordDialog from '../components/PasswordDialog.vue';
import SearchBox from '../components/SearchBox.vue';
import UserDialog from '../components/UserDialog.vue';
import { confirmAction, showError } from '../dialogs';
import { send } from '../store';
import { dateLocale, t } from '../i18n';

const filters = [
  { label: t('全部'), match: () => true },
  { label: t('本地'), match: (u: User) => u.source === 'local' },
  { label: t('单点登录'), match: (u: User) => u.source === 'oidc' },
  { label: t('已停用'), match: (u: User) => u.disabled },
];
const filter = shallowRef(filters[0]);
const query = ref('');
const dialog = ref<{ edit?: User }>();
const confirming = ref<{ title: string; text: string; run: (confirm: object) => Promise<string | undefined> }>();
const created = ref<{ name: string; password: string }>();
onMounted(loadAccess);

const isAdmin = (u: User) => u.admin || u.configAdmin;
const rolesOf = (u: User) => [...new Set([...u.roles, ...u.mappedRoles, ...u.oidcRoles.filter((r) => r !== adminRole || !isAdmin(u))])];
const sourceOf = (u: User, r: string) => (u.roles.includes(r) ? undefined : u.mappedRoles.includes(r) ? t('由单点登录的角色映射授予') : t('身份提供商角色，不直接授予权限'));
const shown = computed(() => {
  const q = query.value.trim().toLowerCase();
  return (users.value ?? []).filter((u) => filter.value.match(u) && [u.name, ...rolesOf(u), ...(isAdmin(u) ? [adminRole] : [])].some((v) => v.toLowerCase().includes(q)));
});

async function act(u: User, method: string, path: string, body = {}) {
  const r = await send(method, `${path}?${new URLSearchParams({ id: u.id })}`, body);
  if (r.error) showError(r.error);
  await loadAccess();
}
async function toggle(u: User) {
  if (!u.disabled && !await confirmAction(t('停用用户 {0}', u.name), t('该用户的现有会话将立即终止，重新启用前无法登录。'), t('停用'))) return;
  await act(u, 'PUT', 'users/disabled', { disabled: !u.disabled });
}
/** Like act, but the user has to enter the password. */
const confirmed = (u: User, method: string, path: string, title: string, text: string, done?: (data: unknown) => void) => {
  confirming.value = { title, text, run: async (confirm) => {
    const r = await send(method, `${path}?${new URLSearchParams({ id: u.id })}`, confirm);
    if (!r.error) {
      done?.(r.data);
      await loadAccess();
    }
    return r.error;
  } };
};
const resetTOTP = (u: User) => confirmed(u, 'DELETE', 'users/totp', t('重置 {0} 的两步验证', u.name), t('重置后，该用户仅凭密码即可登录，并可自行重新启用。'));
async function remove(u: User) {
  const text = u.source === 'oidc'
    ? t('本地分配的角色与停用状态将一并清除，该用户仍可通过单点登录再次登录。如需禁止登录，请使用“停用”。')
    : t('该用户的现有会话将立即终止，此操作不可恢复。历史会话录像与操作日志将予以保留。');
  if (await confirmAction(t('删除用户 {0}', u.name), text, t('删除'), true)) await act(u, 'DELETE', 'users');
}
const resetPassword = (u: User) => confirmed(u, 'POST', 'users/password', t('重置 {0} 的密码', u.name), t('该用户的现有会话将立即终止，原密码随即失效。'),
  (data) => { created.value = { name: u.name, password: (data as { password: string }).password }; });
const time = (s: string) => new Date(s).toLocaleString(dateLocale, { hour12: false });
</script>

<template>
  <PageHeader :icon="Users" :section="t('访问控制')" :title="t('用户|many')" :description="t('管理本集群的登录用户及其角色分配')">
    <button v-if="passwordLogin" class="primary" @click="dialog = {}"><Plus :size="16" />{{ t('添加用户') }}</button>
  </PageHeader>
  <UserDialog v-if="dialog" :edit="dialog.edit" @close="dialog = undefined" @password="(name, password) => (created = { name, password })" />
  <ConfirmDialog v-if="confirming" v-bind="confirming" @close="confirming = undefined" />
  <PasswordDialog v-if="created" v-bind="created" @close="created = undefined" />
  <div class="toolbar">
    <div class="segments" role="group" :aria-label="t('筛选用户')">
      <button v-for="f in filters" :key="f.label" :aria-pressed="filter === f" @click="filter = f">{{ f.label }}</button>
    </div>
    <SearchBox v-model="query" :label="t('搜索用户名或角色')" />
  </div>
  <div class="table-card">
    <table v-if="shown.length">
      <thead><tr><th>{{ t('用户名') }}</th><th class="wide">{{ t('来源') }}</th><th>{{ t('角色|many') }}</th><th class="wide">{{ t('两步验证') }}</th><th class="wide">{{ t('最近登录') }}</th><th><span class="sr-only">{{ t('操作') }}</span></th></tr></thead>
      <tbody>
        <tr v-for="u in shown" :key="u.id">
          <td class="name person"><span class="status" :class="{ on: !u.disabled }" :title="u.disabled ? t('已停用') : t('正常')" />{{ u.name }}<span v-if="u.self" class="badge ssh">{{ t('当前用户') }}</span><span v-if="u.disabled" class="badge ssh">{{ t('已停用') }}</span></td>
          <td class="wide muted" :title="u.issuer">{{ u.source === 'oidc' ? t('单点登录{0}', u.stale ? t('（身份提供商已停用）') : '') : t('本地') }}</td>
          <td><div class="badges">
            <span v-if="isAdmin(u)" class="badge" :title="u.admin ? t('管理员') : t('由单点登录的角色映射授予')">{{ adminRole }}</span>
            <span v-for="r in rolesOf(u)" :key="r" class="badge" :class="[...u.roles, ...u.mappedRoles].includes(r) ? 'ssh' : 'foreign'" :title="sourceOf(u, r)">{{ r === adminRole ? t('{0}（单点登录）', r) : r }}</span>
            <span v-if="!isAdmin(u) && !u.roles.length && !u.mappedRoles.length" class="muted">{{ t('{0}（默认）', defaultRole) }}</span>
          </div></td>
          <td class="wide muted">{{ u.source === 'oidc' ? '—' : u.totp ? t('已启用') : t('未启用') }}</td>
          <td class="wide muted">{{ u.lastLogin ? time(u.lastLogin) : '—' }}</td>
          <td class="action"><div v-if="!u.self" class="actions">
            <button class="icon" :title="t('分配角色')" :aria-label="t('为 {0} 分配角色', u.name)" @click="dialog = { edit: u }"><UserRoundCog :size="15" /></button>
            <button v-if="u.source === 'local'" class="icon" :title="t('重置密码')" :aria-label="t('重置 {0} 的密码', u.name)" @click="resetPassword(u)"><KeyRound :size="15" /></button>
            <button v-if="u.totp" class="icon" :title="t('重置两步验证')" :aria-label="t('重置 {0} 的两步验证', u.name)" @click="resetTOTP(u)"><ShieldOff :size="15" /></button>
            <button class="icon" :title="u.disabled ? t('启用') : t('停用')" :aria-label="`${u.disabled ? t('启用') : t('停用')} ${u.name}`" @click="toggle(u)"><CircleCheck v-if="u.disabled" :size="15" /><Ban v-else :size="15" /></button>
            <button class="icon" :title="t('删除')" :aria-label="t('删除 {0}', u.name)" @click="remove(u)"><Trash2 :size="15" /></button>
          </div></td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ loadError || (!users ? t('正在加载…') : filter.label === t('单点登录') && !query ? t('单点登录用户首次登录后将显示在此处') : t('未找到符合条件的用户')) }}</p>
  </div>
  <p v-if="loadError && shown.length" class="error" role="alert">{{ loadError }}</p>
  <p class="total">{{ t('{0} 个用户', shown.length) }}</p>
</template>
