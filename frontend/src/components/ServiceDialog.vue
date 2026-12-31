<script setup lang="ts">
import { Check, Copy } from 'lucide-vue-next';
import { computed, reactive, ref, watch } from 'vue';
import { manageable, refresh, send, session, type ServiceForm } from '../store';
import ConfirmFields from './ConfirmFields.vue';
import Modal from './Modal.vue';
import RoleSelect from './RoleSelect.vue';
import { comma, t, tr } from '../i18n';

const props = defineProps<{ edit?: ServiceForm; cluster: string }>();
const emit = defineEmits<{ close: [] }>();

// Where the service is, or will be.
const cluster = ref(props.cluster);
const remote = computed(() => cluster.value !== session.cluster);

const allTypes = [
  { id: 'shell', label: t('本机终端') },
  { id: 'ssh', label: 'SSH' },
  { id: 'web', label: 'Web' },
  { id: 'mysql', label: 'MySQL' },
  { id: 'postgres', label: 'PostgreSQL' },
  { id: 'k8s', label: 'K8s' },
] as const;
// Another cluster gives us its network, but not its own machine.
const types = computed(() => allTypes.filter((t) => t.id !== 'shell' || (!remote.value && session.admin)));
// Examples of addresses, for the types that have one.
const targets: Record<string, string> = {
  ssh: '192.168.1.30:22', web: 'http://192.168.1.10:8080', mysql: '192.168.1.40:3306', postgres: '192.168.1.40:5432',
};
const auths = [
  { id: 'password', label: t('密码') },
  { id: 'key', label: t('密钥') },
  { id: 'ask', label: t('连接时输入') },
] as const;

/**
 * The Host that a web service with a domain name probably expects. Others, such
 * as addresses and names inside of Docker or Kubernetes, rarely host several
 * sites. They better know the public name, for the links in their pages.
 */
function hostOf(target: string) {
  let u: URL;
  try { u = new URL(target); } catch { return ''; }
  if (!/^https?:$/.test(u.protocol) || !/\.[a-z][a-z\d-]*$/.test(u.hostname)) return '';
  return /\.(localhost|docker\.internal|svc|cluster\.local)$/.test(u.hostname) ? '' : u.host;
}

const form = reactive<ServiceForm>({
  name: '', type: remote.value ? 'ssh' : 'shell', target: '', hostHeader: '', insecureSkipVerify: false, username: '', database: '', ...props.edit,
  auth: props.edit?.auth || 'password', password: '', privateKey: '', kubeconfig: '', allowedRoles: props.edit?.allowedRoles ?? [],
});
const confirm = reactive({ password: '', code: '' }); // only for a shell
const error = ref('');
const busy = ref(false);
const testing = ref(false);
const found = ref(''); // by the test
const box = ref<HTMLFormElement>();
// The Host header follows the address until the user changes it.
let suggested = hostOf(form.target);
watch(() => form.target, (target) => {
  if (form.hostHeader !== suggested) return;
  form.hostHeader = suggested = hostOf(target);
});
const advanced = ref(!!form.hostHeader); // stays open when the field is emptied
watch(() => form.hostHeader, (h) => { if (h) advanced.value = true; });
watch(remote, (r) => { if (r && form.type === 'shell') form.type = 'ssh'; });
watch([form, cluster], () => { found.value = error.value = ''; });
// A saved secret is kept if left empty, but only for the same account.
const keeps = computed(() => !!props.edit && props.edit.auth === form.auth && props.edit.username === form.username && props.edit.target === form.target);

// Kubernetes. Only our own Pod does without a kubeconfig, and only administrators may use it.
const exportCommand = 'kubectl config view --raw --flatten --minify';
const needsConfig = computed(() => (remote.value || !session.admin) && !props.edit);
const loopback = computed(() => /^\s*server:\s*["']?(https?:\/\/(?:localhost|127\.[\d.]+|\[::1\]|0\.0\.0\.0)(?::\d+)?)/m.exec(form.kubeconfig ?? '')?.[1]);
const canCopy = 'clipboard' in navigator; // needs HTTPS or localhost
const copied = ref(false);
async function copy() {
  await navigator.clipboard.writeText(exportCommand);
  copied.value = true;
}

const path = (p: string) => `${p}?${new URLSearchParams({ cluster: cluster.value })}`;

async function test() {
  if (!box.value!.reportValidity()) return;
  found.value = error.value = '';
  testing.value = true;
  const tested = JSON.stringify([form, cluster.value]);
  const r = await send('POST', path(props.edit ? `services/${form.name}/test` : 'services/test'), form);
  testing.value = false;
  if (tested !== JSON.stringify([form, cluster.value])) return; // says nothing about what is there now
  error.value = r.error ?? '';
  found.value = tr((r.data as { message: string } | undefined)?.message) ?? '';
}

async function submit() {
  busy.value = true;
  const body = form.type === 'shell' ? { ...form, confirm } : form;
  const r = props.edit ? await send('PUT', path(`services/${form.name}`), body) : await send('POST', path('services'), body);
  busy.value = false;
  confirm.code = ''; // works only once
  if (r.error) {
    error.value = r.error;
    return;
  }
  await refresh();
  emit('close');
}
</script>

<template>
  <Modal :title="edit ? t('编辑服务 {0}{1}', edit.name, remote ? t('（{0}）', cluster) : '') : t('添加服务')" class="service" :class="{ steady: !edit }" @close="emit('close')">
    <form ref="box" @submit.prevent="submit">
      <div class="fields">
        <p v-if="!edit && manageable.length === 1" class="muted">{{ t('添加到本集群 {0}。本集群所接入的集群也可访问该服务。', session.cluster) }}</p>
        <label v-if="!edit && manageable.length > 1">{{ t('添加到集群') }}
          <select v-model="cluster" name="cluster"><option v-for="c in manageable" :key="c" :value="c">{{ c }}{{ c === session.cluster ? t('（本集群）') : '' }}</option></select>
        </label>
        <p v-if="remote && !edit" class="muted">{{ t('服务地址须可从集群 {0} 所在网络访问。本机终端仅支持在该集群的控制台中添加。', cluster) }}</p>
        <div v-if="!edit" class="segments" role="group" :aria-label="t('服务类型')">
          <button v-for="t in types" :key="t.id" type="button" :aria-pressed="form.type === t.id" @click="form.type = t.id">{{ t.label }}</button>
        </div>
        <div v-if="!edit || targets[form.type]" class="pair">
          <label v-if="!edit">{{ t('名称') }}<input v-model.trim="form.name" name="name" :placeholder="t('小写字母、数字和连字符')" maxlength="30" required autofocus /></label>
          <label v-if="targets[form.type]">{{ t('内网地址') }}<input v-model.trim="form.target" name="target" :placeholder="targets[form.type]" required /></label>
        </div>

        <template v-if="form.type === 'web'">
          <label v-if="form.target.startsWith('https:')" class="check"><input v-model="form.insecureSkipVerify" name="insecure" type="checkbox" />{{ t('跳过证书校验（适用于内网自签名证书）') }}</label>
          <details :open="advanced">
            <summary>{{ t('高级设置') }}</summary>
            <label>{{ t('Host 请求头（适用于按域名区分站点的服务）') }}<input v-model.trim="form.hostHeader" name="host" placeholder="nas.internal" /></label>
            <p class="muted">{{ t('内网地址为域名时自动填写。留空时，服务收到的是用户访问时使用的域名。') }}</p>
          </details>
        </template>

        <template v-else-if="form.type === 'ssh'">
          <div class="field"><span id="auth-label">{{ t('认证方式') }}</span>
            <div class="segments" role="group" aria-labelledby="auth-label">
              <button v-for="a in auths" :key="a.id" type="button" :aria-pressed="form.auth === a.id" @click="form.auth = a.id">{{ a.label }}</button>
            </div>
          </div>
          <p v-if="form.auth === 'ask'" class="muted">{{ t('不保存凭据，用户每次连接时自行输入用户名及密码或私钥。') }}</p>
          <template v-else>
            <div class="pair">
              <label>{{ t('用户名') }}<input v-model.trim="form.username" name="username" autocomplete="off" required /></label>
              <label v-if="form.auth === 'password'">{{ t('密码') }}<input v-model="form.password" name="password" type="password" autocomplete="new-password" :required="!keeps" :placeholder="keeps ? t('留空表示不修改') : ''" /></label>
            </div>
            <label v-if="form.auth === 'key'">{{ t('私钥（不支持带口令的私钥）') }}<textarea v-model="form.privateKey" name="key" spellcheck="false" :required="!keeps" :placeholder="keeps ? t('留空表示不修改') : '-----BEGIN OPENSSH PRIVATE KEY-----'" /></label>
            <p class="muted">{{ t('凭据仅保存在集群 {0}，用户连接时无需再次认证。', cluster) }}</p>
          </template>
        </template>

        <template v-else-if="form.type === 'mysql' || form.type === 'postgres'">
          <div class="pair">
            <label>{{ t('用户名') }}<input v-model.trim="form.username" name="username" autocomplete="off" required /></label>
            <label>{{ t('密码') }}<input v-model="form.password" name="password" type="password" autocomplete="new-password" :placeholder="keeps ? t('留空表示不修改') : ''" /></label>
          </div>
          <label>{{ t('默认数据库（可选）') }}<input v-model.trim="form.database" name="database" autocomplete="off" spellcheck="false" :placeholder="form.type === 'postgres' ? 'postgres' : ''" /></label>
          <p class="muted">{{ t('凭据仅保存在集群 {0}。用户的操作权限等同于该数据库账号，请遵循最小权限原则。', cluster) }}</p>
        </template>

        <template v-else-if="form.type === 'k8s'">
          <dl>
            <dt>{{ t('1. 在可以使用 kubectl 的机器上执行以下命令') }}</dt>
            <dd><code>{{ exportCommand }}</code><button v-if="canCopy" type="button" class="icon" :aria-label="t('复制命令')" :title="t('复制')" @click="copy"><Check v-if="copied" :size="14" /><Copy v-else :size="14" /></button></dd>
          </dl>
          <label>{{ t('2. 将输出的全部内容粘贴到此处（kubeconfig，以 apiVersion: v1 开头）') }}<textarea v-model="form.kubeconfig" name="kubeconfig" spellcheck="false" :required="needsConfig" :placeholder="edit ? t('留空表示不修改') : ''" /></label>
          <p v-if="loopback" class="error">{{ t('配置中的地址 {0} 指向本机，仅当集群 {1} 的 HopGate 直接运行于该机器时可用。否则请将其改为内网地址。', loopback, cluster) }}</p>
          <p class="muted">{{ t('内容包含访问凭据，仅保存在集群 {0}。用户的操作权限不超出其中账号的权限。', cluster) }}</p>
          <p v-if="!needsConfig && !edit" class="muted">{{ t('HopGate 部署在该 Kubernetes 中时可留空，使用 Pod 的 ServiceAccount。') }}</p>
        </template>

        <p v-else class="muted">{{ t('提供本集群主机的终端访问，无需认证，权限等同于运行本程序的系统用户。') }}</p>

        <RoleSelect v-if="!edit || session.admin" v-model="form.allowedRoles!" />
        <p v-else-if="form.allowedRoles!.length" class="muted">{{ t('允许的角色：{0}。仅 admin 角色可修改。', form.allowedRoles!.join(comma)) }}</p>
        <p v-if="form.type === 'shell'" :class="form.allowedRoles!.length ? 'error' : 'muted'">{{ form.allowedRoles!.length ? t('可使用本机终端或其文件的用户能够读取本集群保存的全部凭据，相当于管理员，请谨慎授予。') : t('未指定角色时，仅 admin 角色可使用。') }}</p>
        <p v-else-if="!edit || session.admin" class="muted">{{ form.allowedRoles!.length ? t('以用户登录集群中的角色为准，管理员不受限制。') : t('未指定角色时，所有用户均可使用。') }}</p>
        <ConfirmFields v-if="form.type === 'shell'" :model-value="confirm" />
      </div>
      <p v-if="error" class="error" role="alert">{{ error }}</p>
      <p v-if="found" class="ok" role="status">{{ found }}</p>
      <div class="buttons">
        <button class="primary" :disabled="busy">{{ edit ? t('保存') : t('添加') }}</button>
        <button v-if="form.type !== 'shell'" type="button" class="secondary" :disabled="testing || busy" @click="test">{{ testing ? t('正在测试…') : t('测试连接') }}</button>
      </div>
    </form>
  </Modal>
</template>
