<script setup lang="ts">
import { ref } from 'vue';
import { post, refresh } from '../store';
import { t } from '../i18n';

const emit = defineEmits<{ done: [] }>();
const current = ref('');
const next = ref('');
const repeat = ref('');
const error = ref('');
const busy = ref(false);

async function submit() {
  if (next.value !== repeat.value) {
    error.value = t('两次输入的新密码不一致');
    return;
  }
  busy.value = true;
  error.value = (await post('account/password', { password: current.value, newPassword: next.value })).error ?? '';
  busy.value = false;
  if (error.value) return;
  current.value = next.value = repeat.value = '';
  await refresh();
  emit('done');
}
</script>

<template>
  <form @submit.prevent="submit">
    <label>{{ t('当前密码') }}<input v-model="current" name="current" type="password" autocomplete="current-password" required /></label>
    <label>{{ t('新密码（至少 10 个字符）') }}<input v-model="next" name="new" type="password" autocomplete="new-password" minlength="10" maxlength="72" required /></label>
    <label>{{ t('确认新密码') }}<input v-model="repeat" name="repeat" type="password" autocomplete="new-password" required /></label>
    <p v-if="error" class="error" role="alert">{{ error }}</p>
    <button class="primary" :disabled="busy">{{ t('修改密码') }}</button>
  </form>
</template>
