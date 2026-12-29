<script setup lang="ts">
import { UserRound } from 'lucide-vue-next';
import { encode } from 'uqr';
import { computed, ref } from 'vue';
import PageHeader from '../components/PageHeader.vue';
import PasswordForm from '../components/PasswordForm.vue';
import { post, refresh, session } from '../store';
import { t } from '../i18n';

const changed = ref(false);
const setup = ref<{ secret: string; uri: string }>();
const disabling = ref(false);
const password = ref('');
const code = ref('');
const error = ref('');
const busy = ref(false);

const qr = computed(() => {
  if (!setup.value) return;
  const { data, size } = encode(setup.value.uri, { border: 3 });
  let path = '';
  data.forEach((row, y) => row.forEach((on, x) => { if (on) path += `M${x} ${y}h1v1h-1z`; }));
  return { size, path };
});

function reset() {
  setup.value = undefined;
  disabling.value = false;
  password.value = code.value = error.value = '';
}

async function begin() {
  reset();
  const r = await post('account/totp/setup', {});
  if (r.error) error.value = r.error;
  else setup.value = r.data as { secret: string; uri: string };
}

async function submit() {
  busy.value = true;
  const url = setup.value ? 'account/totp/enable' : 'account/totp/disable';
  const r = await post(url, { password: password.value, code: code.value });
  busy.value = false;
  if (r.error) {
    error.value = r.error;
    code.value = '';
    return;
  }
  reset();
  await refresh();
}
</script>

<template>
  <PageHeader :icon="UserRound" :section="t('设置')" :title="t('账号')" :description="t('管理登录密码与两步验证')" />
  <p v-if="session.method === 'oidc'" class="empty table-card">{{ t('当前账号通过单点登录认证，密码与两步验证由身份提供商管理。') }}</p>
  <div v-else class="cards">
    <section class="card">
      <h2>{{ t('两步验证') }} <span class="badge" :class="session.totp ? 'terminal' : 'ssh'">{{ session.totp ? t('已启用') : t('未启用') }}</span></h2>
      <p class="muted">{{ t('启用后，登录时除密码外，还需输入身份验证器生成的 6 位验证码。') }}</p>
      <form v-if="setup && qr" @submit.prevent="submit">
        <p>{{ t('使用身份验证器扫描二维码：') }}</p>
        <svg class="qr" :viewBox="`0 0 ${qr.size} ${qr.size}`" role="img" :aria-label="t('两步验证二维码')" shape-rendering="crispEdges"><path :d="qr.path" /></svg>
        <p class="muted">{{ t('如无法扫描，请手动输入密钥：') }}<br /><code class="fingerprint">{{ setup.secret }}</code></p>
        <label>{{ t('6 位验证码') }}<input v-model.trim="code" name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required /></label>
        <label>{{ t('当前密码') }}<input v-model="password" name="password" type="password" autocomplete="current-password" required /></label>
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <div class="buttons"><button class="primary" :disabled="busy">{{ t('启用') }}</button><button type="button" class="secondary" @click="reset">{{ t('取消') }}</button></div>
      </form>
      <form v-else-if="disabling" @submit.prevent="submit">
        <label>{{ t('6 位验证码') }}<input v-model.trim="code" name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required /></label>
        <label>{{ t('当前密码') }}<input v-model="password" name="password" type="password" autocomplete="current-password" required /></label>
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <div class="buttons"><button class="primary" :disabled="busy">{{ t('停用') }}</button><button type="button" class="secondary" @click="reset">{{ t('取消') }}</button></div>
      </form>
      <template v-else>
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <button v-if="session.totp" class="secondary" @click="reset(); disabling = true">{{ t('停用两步验证') }}</button>
        <button v-else class="primary" @click="begin">{{ t('启用两步验证') }}</button>
      </template>
    </section>
    <section class="card">
      <h2>{{ t('修改密码') }}</h2>
      <p v-if="changed" class="ok" role="status">{{ t('密码已修改，其他设备上的会话已终止。') }}</p>
      <PasswordForm @done="changed = true" />
    </section>
  </div>
</template>
