<script setup lang="ts">
import { Check, Copy } from 'lucide-vue-next';
import { ref } from 'vue';
import Modal from './Modal.vue';
import { t } from '../i18n';

const props = defineProps<{ name: string; password: string }>();
const emit = defineEmits<{ close: [] }>();
const copied = ref(false);
const canCopy = 'clipboard' in navigator; // needs HTTPS or localhost
async function copy() {
  await navigator.clipboard.writeText(props.password);
  copied.value = true;
}
</script>

<template>
  <Modal :title="t('初始密码')" @close="emit('close')">
    <p class="muted">{{ t('请妥善转交以下信息。密码仅显示一次，用户首次登录时将提示修改。') }}</p>
    <dl>
      <dt>{{ t('用户名') }}</dt><dd><code>{{ name }}</code></dd>
      <dt>{{ t('初始密码') }}</dt>
      <dd><code>{{ password }}</code><button v-if="canCopy" class="icon" :aria-label="t('复制密码')" :title="t('复制')" @click="copy"><Check v-if="copied" :size="14" /><Copy v-else :size="14" /></button></dd>
    </dl>
    <button class="primary" @click="emit('close')">{{ t('完成') }}</button>
  </Modal>
</template>
