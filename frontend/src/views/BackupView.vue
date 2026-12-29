<script setup lang="ts">
import { DatabaseBackup } from 'lucide-vue-next';
import { onBeforeUnmount, reactive, ref } from 'vue';
import ConfirmFields from '../components/ConfirmFields.vue';
import PageHeader from '../components/PageHeader.vue';
import { post, refresh, session } from '../store';
import { dateLocale, t } from '../i18n';

const form = reactive({ password: '', code: '' });
const busy = ref(false);
const error = ref('');
const file = ref('');

async function submit() {
  busy.value = true;
  file.value = '';
  const r = await post('export', form);
  busy.value = false;
  form.code = ''; // works only once
  error.value = r.error ?? '';
  if (r.error) return;
  form.password = '';
  const now = new Date();
  const two = (n: number) => String(n).padStart(2, '0');
  file.value = `hopgate-${session.cluster}-${now.getFullYear()}${two(now.getMonth() + 1)}${two(now.getDate())}-${two(now.getHours())}${two(now.getMinutes())}.json`;
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([(r.data as { content: string }).content], { type: 'application/json' }));
  a.download = file.value;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 10000);
}

const picked = ref<{ content: string; cluster: string; created: Date }>();
const proof = reactive({ password: '', code: '' });
const restoring = ref(false);
const failed = ref('');
const restored = ref(false);
let gone = false;
onBeforeUnmount(() => { gone = true; });

async function pick(e: Event) {
  picked.value = undefined;
  failed.value = '';
  const f = (e.target as HTMLInputElement).files?.[0];
  if (!f) return;
  try {
    if (f.size > 16 << 20) throw new Error('too large');
    const content = await f.text();
    const b = JSON.parse(content);
    if (b.format !== 'hopgate-backup') throw new Error('something else');
    picked.value = { content, cluster: b.cluster, created: new Date(b.created) };
  } catch {
    failed.value = t('所选文件不是有效的备份文件');
  }
}

async function restore() {
  restoring.value = true;
  const r = await post('import', { ...proof, content: picked.value!.content });
  proof.code = '';
  failed.value = r.error ?? '';
  if (r.error) {
    restoring.value = false;
    return;
  }
  restored.value = true;
  // Once the server is back, this shows the login page instead.
  for (let i = 0; i < 60 && !gone; i++) {
    await new Promise((done) => setTimeout(done, 1000));
    await refresh();
  }
  if (!gone) failed.value = t('服务未能自动重启，请手动重启');
}
</script>

<template>
  <PageHeader :icon="DatabaseBackup" :section="t('设置')" :title="t('备份与恢复')" :description="t('导出或恢复本集群的数据，可用于迁移到其他机器')" />
  <p v-if="!session.admin" class="empty table-card">{{ t('仅管理员可以导出和恢复数据') }}</p>
  <div v-else class="cards">
    <section class="card">
      <h2>{{ t('导出数据') }}</h2>
      <p class="muted">{{ t('包含用户、角色、服务、集群连接和单点登录设置，不包含会话录像、操作日志和登录状态。') }}</p>
      <p class="error">{{ t('导出的文件未加密，包含已保存的密码、私钥等全部凭据，请妥善保管。') }}</p>
      <form @submit.prevent="submit">
        <ConfirmFields :model-value="form" />
        <p v-if="error" class="error" role="alert">{{ error }}</p>
        <p v-if="file" class="ok fingerprint" role="status">{{ t('已导出：{0}', file) }}</p>
        <div class="buttons"><button class="primary" :disabled="busy">{{ busy ? t('正在导出…') : t('导出') }}</button></div>
      </form>
    </section>
    <section class="card">
      <h2>{{ t('恢复数据') }}</h2>
      <p class="muted">{{ t('使用备份文件替换本集群的全部现有数据，原有内容自动保存到服务器的数据目录。') }}</p>
      <p class="error">{{ t('恢复后服务自动重启，所有会话将中断，用户须使用备份中的账号重新登录。') }}</p>
      <form @submit.prevent="restore">
        <label>{{ t('备份文件') }}<input name="file" type="file" accept=".json,application/json" required :disabled="restoring" @change="pick" /></label>
        <template v-if="picked">
          <p class="muted">{{ t('来自集群 {0}，导出于 {1}', picked.cluster, picked.created.toLocaleString(dateLocale, { hour12: false })) }}</p>
          <p v-if="picked.cluster !== session.cluster" class="error">{{ t('备份来自其他集群。集群名称不同时，原有的集群连接可能无法使用。') }}</p>
          <ConfirmFields :model-value="proof" />
        </template>
        <p v-if="failed" class="error" role="alert">{{ failed }}</p>
        <p v-else-if="restored" class="ok" role="status">{{ t('已恢复，服务正在重启…') }}</p>
        <div class="buttons"><button class="danger" :disabled="!picked || restoring">{{ restoring && !restored ? t('正在恢复…') : t('恢复') }}</button></div>
      </form>
    </section>
  </div>
</template>
