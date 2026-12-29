<script setup lang="ts">
import { KeyRound } from 'lucide-vue-next';
import { computed, nextTick, onMounted, ref } from 'vue';
import { api, base, post, refresh } from '../store';
import AuthLayout from '../components/AuthLayout.vue';
import { t, tr } from '../i18n';

const query = new URLSearchParams(location.search);
const errors: Record<string, string> = {
  login_required: t('登录已过期，请从身份提供商重新访问'),
  denied: t('当前账号无访问权限，请联系管理员'),
  disabled: t('账号已停用，请联系管理员'),
  expired: t('登录已超时，请重试'),
  unavailable: t('暂时无法连接单点登录服务，请稍后再试'),
  failed: t('单点登录失败，请重试或联系管理员'),
};

const options = ref<{ password: boolean; oidc?: string }>();
const username = ref('');
const password = ref('');
const code = ref('');
const needCode = ref(false);
const codeInput = ref<HTMLInputElement>();
const code0 = query.get('login_error');
const error = ref(code0 ? errors[code0] ?? errors.failed : '');
const busy = ref(false);
const open = ref(false);
const state = computed(() => (open.value ? 'open' : busy.value ? 'busy' : error.value ? 'refused' : 'idle'));
const oidcURL = base + 'api/oidc/login?' + new URLSearchParams({ next: query.get('next') ?? base });

onMounted(async () => {
  try {
    options.value = await (await api('login')).json();
  } catch {
    error.value = t('无法连接服务器，请刷新页面');
  }
});

async function submit() {
  busy.value = true;
  error.value = '';
  const r = await post('login', { username: username.value, password: password.value, code: code.value });
  if (r.status === 202) {
    needCode.value = true;
    await nextTick();
    codeInput.value?.focus();
  } else if (r.error) {
    error.value = r.error;
    code.value = '';
  } else {
    if (code0) history.replaceState(null, '', base);
    open.value = true;
    // Just long enough to see the gate open.
    if (!matchMedia('(prefers-reduced-motion: reduce)').matches) await new Promise((done) => setTimeout(done, 600));
    await refresh();
  }
  busy.value = false;
}

function back() {
  needCode.value = false;
  code.value = error.value = '';
}
</script>

<template>
  <AuthLayout :state="state">
    <h1>{{ needCode ? t('两步验证') : t('登录') }}</h1>
    <p v-if="error" class="error" role="alert">{{ error }}</p>
    <a v-if="options?.oidc && !needCode" class="primary" :href="oidcURL"><KeyRound :size="16" />{{ tr(options.oidc) }}</a>
    <p v-if="options?.oidc && options.password && !needCode" class="divider">{{ t('或使用账号密码登录') }}</p>
    <form v-if="options?.password" @submit.prevent="submit">
      <template v-if="!needCode">
        <label>{{ t('用户名') }}<input v-model="username" name="username" autocomplete="username" autofocus required /></label>
        <label>{{ t('密码') }}<input v-model="password" name="password" type="password" autocomplete="current-password" required /></label>
      </template>
      <label v-else>{{ t('身份验证器中的 6 位验证码') }}<input ref="codeInput" v-model.trim="code" name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required /></label>
      <button :class="options.oidc && !needCode ? 'secondary' : 'primary'" :disabled="busy">{{ busy ? t('正在登录…') : t('登录') }}</button>
      <button v-if="needCode" type="button" class="link" @click="back">{{ t('返回') }}</button>
    </form>
  </AuthLayout>
</template>
