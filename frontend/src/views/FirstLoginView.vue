<script setup lang="ts">
import PasswordForm from '../components/PasswordForm.vue';
import { ref } from 'vue';
import { post, refresh } from '../store';
import AuthLayout from '../components/AuthLayout.vue';
import { t } from '../i18n';

const error = ref('');

async function skip() {
  error.value = (await post('account/password/skip', {})).error ?? '';
  if (!error.value) await refresh();
}
</script>

<template>
  <AuthLayout state="open">
    <div>
      <h1>{{ t('修改初始密码') }}</h1>
      <p class="muted">{{ t('当前使用的是自动生成的初始密码，建议立即修改。') }}</p>
    </div>
    <PasswordForm />
    <p v-if="error" class="error" role="alert">{{ error }}</p>
    <button class="link" @click="skip">{{ t('跳过') }}</button>
  </AuthLayout>
</template>
