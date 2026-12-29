<script setup lang="ts">
import Modal from './Modal.vue';
import { fileSize, type FileAction } from '../store';
import { fileActions } from '../filters';
import { dateLocale, t } from '../i18n';

defineProps<{ files?: FileAction[] }>();
const emit = defineEmits<{ close: [] }>();
const time = (s: string) => new Date(s).toLocaleString(dateLocale, { hour12: false });
</script>

<template>
  <Modal :title="t('文件操作')" @close="emit('close')">
    <ul v-if="files?.length" class="uploads">
      <li v-for="(f, i) in files" :key="i">
        <code>{{ f.path }}</code><span>{{ fileActions[f.action] ?? f.action }}</span>
        <small class="muted">{{ time(f.time) }}<template v-if="f.bytes"> · {{ fileSize(f.bytes) }}</template></small><small v-if="f.failed" class="error">{{ t('未完成') }}</small>
      </li>
    </ul>
    <p v-else class="muted">{{ t('该会话中没有文件操作。') }}</p>
  </Modal>
</template>
