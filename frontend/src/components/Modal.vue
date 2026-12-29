<script setup lang="ts">
import { X } from 'lucide-vue-next';
import { onMounted, ref } from 'vue';
import { t } from '../i18n';
defineProps<{ title: string }>();
const emit = defineEmits<{ close: [] }>();
const dialog = ref<HTMLDialogElement>();
onMounted(() => dialog.value!.showModal());
</script>

<template>
  <dialog ref="dialog" class="modal" :aria-label="title" @close="emit('close')">
    <div class="card">
      <h2>{{ title }}<button type="button" class="icon" :aria-label="t('关闭')" @click="dialog!.close()"><X :size="16" /></button></h2>
      <slot />
    </div>
  </dialog>
</template>
