<script setup lang="ts">
import { ArrowRight, Check, Copy, KeyRound, Plus, X } from 'lucide-vue-next';
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue';
import { adminRole, defaultRole, loadAccess, roles, users } from '../access';
import PageHeader from '../components/PageHeader.vue';
import { api, post, send, session } from '../store';
import { t } from '../i18n';

/** What the server fills in: left out here, as it is shown translated. */
const defaultLabel = '单点登录'; // i18n: a value
const lists = ['scopes'] as const;
interface Settings extends Record<(typeof lists)[number], string[]> {
  enabled: boolean; issuer: string; clientId: string; label: string; rolesClaim: string; allowAll: boolean;
  roleMapping: { from: string; to: string }[];
  hasSecret: boolean;
  /** Set in the config file. */
  fixed: boolean;
  callback: string;
  entry: string;
}

const saved = ref<Settings>();
const form = reactive({
  enabled: false, issuer: '', clientId: '', clientSecret: '', label: '', rolesClaim: '', allowAll: false,
  scopes: '', password: '', code: '',
  roleMapping: [] as Settings['roleMapping'],
});
const loadError = ref('');
const error = ref('');
const done = ref('');
const busy = ref('');
const copied = ref('');
const canCopy = 'clipboard' in navigator; // needs HTTPS or localhost

const here = location.origin;
const publicURL = computed(() => new URL(saved.value!.callback).origin);
const locked = computed(() => saved.value?.fixed || session.method !== 'password');
// The secret belongs to this address and client only.
const keeps = computed(() => !!saved.value?.hasSecret && saved.value.issuer === form.issuer && saved.value.clientId === form.clientId);

async function load() {
  try {
    const res = await api('oidc');
    if (!res.ok) throw new Error('unexpected status');
    const s: Settings = await res.json();
    saved.value = s;
    Object.assign(form, { enabled: s.enabled, issuer: s.issuer, clientId: s.clientId, clientSecret: '', label: s.label === defaultLabel ? '' : s.label, rolesClaim: s.rolesClaim, allowAll: s.allowAll, roleMapping: s.roleMapping, password: '', code: '' });
    for (const k of lists) form[k] = s[k].join(', ');
    loadError.value = '';
  } catch {
    loadError.value = t('无法读取单点登录设置，请刷新页面');
  }
}
onMounted(load);
onMounted(loadAccess);
// Those that users had at their last login, as suggestions.
const providerRoles = computed(() => [...new Set((users.value ?? []).filter((u) => !u.stale).flatMap((u) => u.oidcRoles))].sort());
const localRoles = computed(() => [...new Set([adminRole, ...roles.value.map((r) => r.name), ...form.roleMapping.map((m) => m.to).filter(Boolean)])]);
watch(form, () => { error.value = done.value = ''; });

async function test() {
  busy.value = 'test';
  const r = await post('oidc/test', { issuer: form.issuer });
  busy.value = '';
  error.value = r.error ?? '';
  done.value = r.error ? '' : t('连接成功。Client ID 与密钥将在首次登录时验证。');
}
async function submit() {
  busy.value = 'save';
  const split = Object.fromEntries(lists.map((k) => [k, form[k].split(k === 'scopes' ? /[\s,，、]+/ : /[,，、]/)]));
  const r = await send('PUT', 'oidc', { ...form, ...split });
  busy.value = '';
  if (r.error) {
    error.value = r.error;
    return;
  }
  const on = form.enabled;
  await load();
  await nextTick(); // after the watcher
  done.value = on ? t('设置已生效。建议保持当前会话，并在无痕窗口中验证单点登录。') : t('设置已保存，单点登录已停用。');
}
async function copy(text: string) {
  await navigator.clipboard.writeText(text);
  copied.value = text;
}
</script>

<template>
  <PageHeader :icon="KeyRound" :section="t('设置')" :title="t('SSO 单点登录')" :description="t('通过 OpenID Connect（OIDC）协议对接企业身份提供商')" />
  <p v-if="!saved" class="empty table-card">{{ loadError || t('正在加载…') }}</p>
  <form v-else class="settings" @submit.prevent="submit">
    <p v-if="saved.fixed" class="notice">{{ t('单点登录由配置文件中的') }} <code>oidc</code> {{ t('配置项管理，此页面为只读。如需在线管理，请删除该配置项并重启服务。') }}</p>
    <p v-else-if="locked" class="notice">{{ t('修改设置需验证本地账号密码，请使用本地管理员账号登录。') }}</p>

    <section class="card">
      <h2>{{ t('应用注册信息') }}</h2>
      <dl>
        <template v-for="[name, url, use] in [
          [t('回调地址（Redirect URI）'), saved.callback, t('必填。身份提供商验证用户后，返回此地址完成登录。')],
          [t('门户登录地址（Initiate Login URI）'), saved.entry, t('可选。用户从身份提供商的应用门户进入时使用，打开后直接单点登录。没有门户则无需登记。')],
        ]" :key="url">
          <dt>{{ name }}<small>{{ use }}</small></dt>
          <dd><code>{{ url }}</code><button v-if="canCopy" type="button" class="icon" :aria-label="t('复制{0}', name)" :title="t('复制')" @click="copy(url)"><Check v-if="copied === url" :size="14" /><Copy v-else :size="14" /></button></dd>
        </template>
      </dl>
      <p class="muted">{{ t('以上地址根据配置文件中的 http.public_url 自动生成，当前为 {0}。', publicURL) }}</p>
      <p v-if="here !== publicURL" class="error">{{ t('当前访问地址 {0} 与 http.public_url 不一致。如用户通过当前地址访问，请先修改配置文件并重启服务，再登记回调地址。', here) }}</p>
    </section>

    <fieldset :disabled="locked">
      <section class="card">
        <h2>{{ t('身份提供商') }} <span class="badge" :class="saved.enabled ? 'terminal' : 'ssh'">{{ saved.enabled ? t('已启用') : t('未启用') }}</span></h2>
        <label class="check"><input v-model="form.enabled" name="enabled" type="checkbox" />{{ t('启用单点登录') }}</label>
        <label>{{ t('签发者地址（Issuer）') }}<input v-model.trim="form.issuer" name="issuer" placeholder="https://sso.example.com" spellcheck="false" :required="form.enabled" /></label>
        <div class="pair">
          <label>Client ID<input v-model.trim="form.clientId" name="client" autocomplete="off" spellcheck="false" :required="form.enabled" /></label>
          <label>Client Secret<input v-model="form.clientSecret" name="secret" type="password" autocomplete="new-password" :required="form.enabled && !keeps" :placeholder="keeps ? t('留空表示不修改') : ''" /></label>
        </div>
        <p v-if="saved.hasSecret && !keeps" class="muted">{{ t('变更签发者地址或 Client ID 后，须重新填写密钥。') }}</p>
        <label>{{ t('登录按钮文字') }}<input v-model.trim="form.label" name="label" :placeholder="t('单点登录')" maxlength="40" /></label>
        <details>
          <summary>{{ t('高级设置') }}</summary>
          <label>{{ t('附加 Scopes') }}<input v-model="form.scopes" name="scopes" spellcheck="false" placeholder="profile, email" /></label>
          <label>{{ t('角色声明（Claim）') }}<input v-model.trim="form.rolesClaim" name="claim" spellcheck="false" placeholder="roles" /></label>
        </details>
      </section>

      <section class="card">
        <h2>{{ t('登录与角色') }}</h2>
        <p class="muted">{{ t('拥有以下任一身份提供商角色的用户可以登录，并获得对应的本集群角色。匹配多项时，权限取其并集。') }}</p>
        <div v-if="form.roleMapping.length" class="mapping">
          <span>{{ t('身份提供商角色') }}</span><span>{{ t('本集群角色') }}</span>
          <template v-for="(m, i) in form.roleMapping" :key="i">
            <input v-model="m.from" name="from" :aria-label="t('身份提供商角色')" list="provider-roles" autocomplete="off" spellcheck="false" maxlength="200" required />
            <ArrowRight :size="16" aria-hidden="true" />
            <select v-model="m.to" name="to" :aria-label="t('本集群角色')" required>
              <option value="" disabled>{{ t('选择角色') }}</option>
              <option v-for="r in localRoles" :key="r">{{ r }}</option>
            </select>
            <button type="button" class="icon" :title="t('移除')" :aria-label="t('移除映射 {0}', m.from)" @click="form.roleMapping.splice(i, 1)"><X :size="15" /></button>
          </template>
          <datalist id="provider-roles"><option v-for="r in providerRoles" :key="r" :value="r" /></datalist>
        </div>
        <button v-if="!locked" type="button" class="secondary add" @click="form.roleMapping.push({ from: '', to: '' })"><Plus :size="16" />{{ t('添加映射') }}</button>
        <p v-if="form.roleMapping.some((m) => m.to === adminRole)" class="error">{{ t('admin 角色拥有集群主机的终端访问权限，请谨慎授予。') }}</p>
        <p class="muted">{{ t('部分身份提供商须请求 roles 等 Scope 才会返回角色。如未获取到角色，请检查“高级设置”中的附加 Scopes 与角色声明。') }}</p>
        <fieldset class="choice">
          <legend>{{ t('未匹配的用户') }}</legend>
          <label class="check"><input v-model="form.allowAll" name="others" type="radio" :value="false" />{{ t('拒绝登录') }}</label>
          <label class="check"><input v-model="form.allowAll" name="others" type="radio" :value="true" />{{ t('以 {0} 角色登录', defaultRole) }}</label>
        </fieldset>
        <p v-if="form.allowAll" class="error">{{ t('身份提供商中的全部用户均可登录，并可访问未限制角色的服务。') }}</p>
      </section>

      <section v-if="!locked" class="card">
        <h2>{{ t('身份验证') }}</h2>
        <div class="pair">
          <label>{{ t('当前密码') }}<input v-model="form.password" name="password" type="password" autocomplete="current-password" required /></label>
          <label v-if="session.totp">{{ t('两步验证码') }}<input v-model.trim="form.code" name="code" inputmode="numeric" autocomplete="one-time-code" pattern="[0-9]{6}" maxlength="6" required /></label>
        </div>
        <p class="muted">{{ t('保存后立即生效，已通过单点登录建立的会话将被终止，相关用户需重新登录。') }}</p>
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <p v-if="done" class="ok" role="status">{{ done }}</p>
        <div class="buttons">
          <button class="primary" :disabled="!!busy">{{ busy === 'save' ? t('正在保存…') : t('保存') }}</button>
          <button type="button" class="secondary" :disabled="!!busy || !form.issuer" @click="test">{{ busy === 'test' ? t('正在测试…') : t('测试连接') }}</button>
        </div>
      </section>
    </fieldset>
  </form>
</template>
