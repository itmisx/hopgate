<script setup lang="ts">
import { Check, Copy } from 'lucide-vue-next';
import { onMounted, ref } from 'vue';
import { post } from '../store';
import Modal from './Modal.vue';
import { dateLocale, t } from '../i18n';

const emit = defineEmits<{ close: [] }>();
const token = ref<{ address: string; token: string; expires: string }>();
const error = ref('');
const copied = ref('');
const canCopy = 'clipboard' in navigator; // needs HTTPS or localhost

onMounted(async () => {
  const r = await post('join-tokens', {});
  if (r.error) error.value = r.error;
  else token.value = r.data as typeof token.value;
});

async function copy(text: string) {
  await navigator.clipboard.writeText(text);
  copied.value = text;
}
</script>

<template>
  <Modal :title="t('接入其他集群')" @close="emit('close')">
    <p v-if="error" class="error" role="alert">{{ error }}</p>
    <template v-else-if="token">
      <p class="muted">{{ t('在待接入集群控制台的“集群”页面点击“加入其他集群”，并填写以下信息。接入后，本集群的用户可访问其服务，反之则不可。') }}</p>
      <dl>
        <template v-for="[k, v] in [[t('目标集群地址'), token.address], [t('加入令牌'), token.token]]" :key="k">
          <dt>{{ k }}</dt>
          <dd><code>{{ v }}</code><button v-if="canCopy" class="icon" :aria-label="t('复制{0}', k)" :title="t('复制')" @click="copy(v)"><Check v-if="copied === v" :size="14" /><Copy v-else :size="14" /></button></dd>
        </template>
      </dl>
      <p class="muted">{{ t('令牌仅可使用一次，{0} 前有效。地址根据本集群配置生成，如存在端口映射，请替换为实际地址。令牌在关闭窗口后不再显示。', new Date(token.expires).toLocaleTimeString(dateLocale, { hour12: false, timeStyle: 'short' })) }}</p>
    </template>
  </Modal>
</template>
