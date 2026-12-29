<script setup lang="ts">
import { Pencil, Plus, ShieldCheck, Trash2 } from 'lucide-vue-next';
import { computed, onMounted, ref } from 'vue';
import { adminRole, loadAccess, loadError, membersOf, roles, servicesOf, users, type Role } from '../access';
import PageHeader from '../components/PageHeader.vue';
import RoleDialog from '../components/RoleDialog.vue';
import { confirmAction, showError } from '../dialogs';
import { refresh, send } from '../store';
import { describe } from '../permissions';
import { comma, t, tr } from '../i18n';

const dialog = ref<{ edit?: Role }>();
onMounted(loadAccess);
const admins = computed(() => (users.value ?? []).filter((u) => u.admin || u.configAdmin));
const rows = computed(() => roles.value.map((r) => ({ ...r, members: membersOf(r.name).map((u) => u.name), services: servicesOf(r.name) })));

async function remove(r: { name: string; services: string[] }) {
  const inUse = r.services.length ? t('\n\n{0} 个服务仍限定为该角色，删除后不会对其他用户开放：\n{1}', r.services.length, r.services.join('\n')) : '';
  if (!await confirmAction(t('删除角色 {0}', r.name), t('已分配该角色的用户将失去相应权限，并需重新登录。{0}', inUse), t('删除'), true)) return;
  const res = await send('DELETE', `roles?${new URLSearchParams({ name: r.name })}`);
  if (res.error) showError(res.error);
  await Promise.all([loadAccess(), refresh()]);
}
</script>

<template>
  <PageHeader :icon="ShieldCheck" :section="t('访问控制')" :title="t('角色|many')" :description="t('基于角色控制可用的服务与允许的操作')">
    <button class="primary" @click="dialog = {}"><Plus :size="16" />{{ t('添加角色') }}</button>
  </PageHeader>
  <RoleDialog v-if="dialog" :edit="dialog.edit" @close="dialog = undefined" />
  <div class="table-card">
    <table v-if="users">
      <thead><tr><th>{{ t('名称') }}</th><th>{{ t('权限') }}</th><th class="wide">{{ t('用户|many') }}</th><th class="wide">{{ t('限定服务') }}</th><th><span class="sr-only">{{ t('操作') }}</span></th></tr></thead>
      <tbody>
        <tr>
          <td class="role"><strong>{{ adminRole }}</strong><span class="badge ssh">{{ t('内置') }}</span><small>{{ t('系统管理员') }}</small></td>
          <td class="muted">{{ t('全部权限，包括管理用户、角色、单点登录和本机终端') }}</td>
          <td class="muted wide" :title="admins.map((u) => u.name).join(comma)">{{ admins.length }}</td>
          <td class="muted wide">—</td>
          <td />
        </tr>
        <tr v-for="r in rows" :key="r.name">
          <td class="role"><strong>{{ r.name }}</strong><span v-if="r.builtin" class="badge ssh">{{ t('内置') }}</span><small>{{ tr(r.description) }}</small></td>
          <td class="muted">{{ describe(r.permissions).join(comma) }}</td>
          <td class="muted wide" :title="r.members.join(comma)">{{ r.members.length }}</td>
          <td class="muted wide" :title="r.services.join('\n')">{{ r.services.length }}</td>
          <td class="action"><div class="actions">
            <button class="icon" :title="t('编辑')" :aria-label="t('编辑 {0}', r.name)" @click="dialog = { edit: r }"><Pencil :size="15" /></button>
            <button v-if="!r.builtin" class="icon" :title="t('删除')" :aria-label="t('删除 {0}', r.name)" @click="remove(r)"><Trash2 :size="15" /></button>
          </div></td>
        </tr>
      </tbody>
    </table>
    <p v-else class="empty">{{ loadError || t('正在加载…') }}</p>
  </div>
  <p v-if="loadError && users" class="error" role="alert">{{ loadError }}</p>
  <p class="total">{{ t('服务可限定允许的角色；用户对服务可执行的操作由其角色的权限决定。未分配角色的用户具备 viewer 角色的权限。') }}</p>
</template>
