<script setup lang="ts">
import { reactive, ref } from 'vue';
import { post, refresh, session } from '../store';
import ConfirmFields from './ConfirmFields.vue';
import Modal from './Modal.vue';
import { t } from '../i18n';

const emit = defineEmits<{ close: [] }>();
const form = reactive({ address: '', token: '', allowManage: false, password: '', code: '' });
const error = ref('');
const busy = ref(false);

async function submit() {
  busy.value = true;
  error.value = '';
  const r = await post('clusters', form);
  busy.value = false;
  form.code = ''; // works only once
  if (r.error) {
    error.value = r.error;
    return;
  }
  await refresh();
  emit('close');
}
</script>

<template>
  <Modal :title="t('加入其他集群')" @close="emit('close')">
    <p class="muted">{{ t('由本集群 {0} 主动连接目标集群，无需开放入站端口。加入后，目标集群的用户可访问本集群的服务，反之则不可。请先在目标集群控制台的“集群”页面生成加入令牌。', session.cluster) }}</p>
    <form @submit.prevent="submit">
      <label>{{ t('目标集群地址') }}<input v-model.trim="form.address" name="address" placeholder="tunnel.example.com:7000" required autofocus /></label>
      <label>{{ t('加入令牌') }}<input v-model.trim="form.token" name="token" autocomplete="off" spellcheck="false" required /></label>
      <label class="check"><input v-model="form.allowManage" name="manage" type="checkbox" />{{ t('允许目标集群管理本集群的服务') }}</label>
      <p v-if="form.allowManage" class="muted">{{ t('授权后，目标集群的管理员可添加、修改和删除本集群的服务（本机终端和指向集群所在主机的服务除外），并可借此访问本集群网络内的任意地址。适用于无法直接访问本集群控制台的场景，可随时在“集群”页面撤销。') }}</p>
      <ConfirmFields :model-value="form" />
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <button class="primary" :disabled="busy">{{ busy ? t('正在连接…') : t('加入') }}</button>
    </form>
  </Modal>
</template>
