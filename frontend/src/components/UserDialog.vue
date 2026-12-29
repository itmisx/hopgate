<script setup lang="ts">
import { computed, reactive, ref } from 'vue';
import { adminRole, defaultRole, loadAccess, roles, type User } from '../access';
import { send } from '../store';
import ConfirmFields from './ConfirmFields.vue';
import Modal from './Modal.vue';
import { describe } from '../permissions';
import { comma, t, tr } from '../i18n';

const props = defineProps<{ edit?: User }>();
const emit = defineEmits<{ close: []; password: [name: string, password: string] }>();
const form = reactive({ name: '', admin: props.edit?.admin ?? false, roles: props.edit ? [...props.edit.roles] : [defaultRole], password: '', code: '' });
const promotes = computed(() => form.admin && !props.edit?.admin);
const error = ref('');
const busy = ref(false);

async function submit() {
  busy.value = true;
  error.value = '';
  const r = props.edit ? await send('PUT', `users?${new URLSearchParams({ id: props.edit.id })}`, form) : await send('POST', 'users', form);
  busy.value = false;
  if (r.error) {
    error.value = r.error;
    form.code = ''; // works only once
    return;
  }
  await loadAccess();
  if (!props.edit) emit('password', form.name, (r.data as { password: string }).password);
  emit('close');
}
</script>

<template>
  <Modal :title="edit ? t('分配角色 {0}', edit.name) : t('添加用户')" @close="emit('close')">
    <form @submit.prevent="submit">
      <label v-if="!edit">{{ t('用户名') }}<input v-model.trim="form.name" name="name" autocomplete="off" spellcheck="false" maxlength="64" required autofocus /></label>
      <fieldset>
        <legend>{{ t('角色|many') }}</legend>
        <label class="check option"><input v-model="form.admin" type="checkbox" name="admin" /><span>{{ adminRole }}<small>{{ t('可管理服务、集群、用户和角色，使用全部服务，并查看全部录像与操作日志') }}</small></span></label>
        <label v-for="r in roles" :key="r.name" class="check option"><input v-model="form.roles" type="checkbox" :value="r.name" /><span>{{ r.name }}<small>{{ tr(r.description) || describe(r.permissions).join(comma) }}</small></span></label>
      </fieldset>
      <p v-if="!form.admin && !form.roles.length && !edit?.mappedRoles.length" class="muted">{{ t('未分配角色的用户具备 {0} 角色的权限。', defaultRole) }}</p>
      <p v-else-if="!form.admin && form.roles.length > 1" class="muted">{{ t('分配多个角色时，权限取其并集。') }}</p>
      <p v-if="edit?.oidcRoles.length || edit?.configAdmin" class="muted">{{ t('由单点登录授予，不可在此修改：{0}', [...(edit.configAdmin ? [t('{0}（角色映射）', adminRole)] : []), ...edit.mappedRoles.map((r) => t('{0}（角色映射）', r)), ...edit.oidcRoles.map((r) => (r === adminRole ? t('{0}（身份提供商角色，不具备管理员权限）', r) : r))].join(comma)) }}</p>
      <template v-if="promotes">
        <p class="error">{{ t('admin 角色拥有集群主机的终端访问权限，请谨慎授予。') }}</p>
        <ConfirmFields :model-value="form" />
      </template>
      <p v-if="edit" class="muted">{{ t('保存后，该用户的现有会话将立即终止，需重新登录。') }}</p>
      <p v-else class="muted">{{ t('初始密码由系统自动生成，仅在添加后显示一次。') }}</p>
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <button class="primary" :disabled="busy">{{ edit ? t('保存') : t('添加') }}</button>
    </form>
  </Modal>
</template>
