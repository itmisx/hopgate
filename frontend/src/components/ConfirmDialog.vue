<script setup lang="ts">
import { reactive, ref } from 'vue';
import ConfirmFields from './ConfirmFields.vue';
import Modal from './Modal.vue';
import { t } from '../i18n';

const props = defineProps<{ title: string; text: string; run: (confirm: { password: string; code: string }) => Promise<string | undefined> }>();
const emit = defineEmits<{ close: [] }>();
const form = reactive({ password: '', code: '' });
const error = ref('');
const busy = ref(false);

async function submit() {
  busy.value = true;
  error.value = (await props.run(form)) ?? '';
  busy.value = false;
  form.code = ''; // works only once
  if (!error.value) emit('close');
}
</script>

<template>
  <Modal :title="title" @close="emit('close')">
    <form @submit.prevent="submit">
      <p class="muted">{{ text }}</p>
      <ConfirmFields :model-value="form" />
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <button class="primary" :disabled="busy">{{ t('确认') }}</button>
    </form>
  </Modal>
</template>
