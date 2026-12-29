<script setup lang="ts">
import { computed, reactive, ref } from 'vue';
import { loadAccess, roles, type Role } from '../access';
import { groups, toggle } from '../permissions';
import { send, type Permission } from '../store';
import Modal from './Modal.vue';
import { t } from '../i18n';

const props = defineProps<{ edit?: Role }>();
const emit = defineEmits<{ close: [] }>();
const form = reactive({
  name: props.edit?.name ?? '', description: props.edit?.description ?? '',
  permissions: [...(props.edit?.permissions ?? roles.value.find((r) => r.name === 'viewer')?.permissions ?? [])] as Permission[],
});
const error = ref('');
const busy = ref(false);
const has = (p: Permission) => form.permissions.includes(p);
const guarded = computed(() => has('terminal.open') && !(has('terminal.write') && has('terminal.delete')));

async function submit() {
  busy.value = true;
  const r = await send(props.edit ? 'PUT' : 'POST', 'roles', form);
  busy.value = false;
  error.value = r.error ?? '';
  if (r.error) return;
  await loadAccess();
  emit('close');
}
</script>

<template>
  <Modal class="large" :title="edit ? t('编辑角色 {0}', edit.name) : t('添加角色')" @close="emit('close')">
    <form @submit.prevent="submit">
      <div class="pair">
        <label v-if="!edit">{{ t('名称') }}<input v-model.trim="form.name" name="name" autocomplete="off" spellcheck="false" maxlength="64" :placeholder="t('如 dba')" required autofocus /></label>
        <label>{{ t('说明（可选）') }}<input v-model.trim="form.description" name="description" autocomplete="off" maxlength="200" /></label>
      </div>
      <div class="permissions" role="group" :aria-label="t('权限')">
        <div v-for="g in groups" :key="g.name" role="group" :aria-label="g.name">
          <span>{{ g.name }}</span>
          <div>
            <label v-for="i in g.items" :key="i.id" class="check"><input type="checkbox" :name="i.id" :checked="has(i.id)" @change="form.permissions = toggle(form.permissions, i.id, ($event.target as HTMLInputElement).checked)" />{{ i.label }}</label>
          </div>
        </div>
      </div>
      <p v-if="guarded" class="muted">{{ t('终端命令按内容识别并尽力拦截，用于防止误操作，通过脚本、编辑器等方式仍可绕过。如需严格限制，请为服务配置低权限的系统账号。') }}</p>
      <p v-if="has('services.manage')" class="muted">{{ t('“管理服务”包含设置服务的允许角色，不含本机终端。') }}</p>
      <p v-if="has('clusters.manage')" class="muted">{{ t('“管理集群”不含加入其他集群及授权其管理服务，仅 admin 角色可执行。') }}</p>
      <p class="muted">{{ edit ? t('修改权限后，已分配该角色的用户须重新登录。') : t('名称创建后不可修改。身份提供商中的同名角色不会自动对应到该角色，须在 SSO 设置中添加角色映射。') }}</p>
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <button class="primary" :disabled="busy || !form.permissions.length">{{ edit ? t('保存') : t('添加') }}</button>
    </form>
  </Modal>
</template>
