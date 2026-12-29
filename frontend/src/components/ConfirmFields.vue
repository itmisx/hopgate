<script setup lang="ts">
import { session } from '../store';
import { t } from '../i18n';

/** Shows that it is really the user, for what a stolen login must not be enough for. */
const model = defineModel<{ password: string; code: string }>({ required: true });
</script>

<template>
  <div v-if="session.method === 'password'" class="pair">
    <label>{{ t('当前用户 {0} 的密码', session.username) }}<input v-model="model.password" name="password" type="password" autocomplete="current-password" required /></label>
    <label v-if="session.totp">{{ t('两步验证码') }}<input v-model.trim="model.code" name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required /></label>
  </div>
</template>
