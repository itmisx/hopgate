<script setup lang="ts">
import { Database, DatabaseBackup, KeyRound, Menu, ShipWheel, Plus, ScrollText, ShieldCheck, SquareTerminal, LayoutGrid, UserRound, Users, Video, Waypoints, Network, X } from 'lucide-vue-next';
import { defineAsyncComponent, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import CastPlayer from './components/CastPlayer.vue';
import QuestionDialog from './components/QuestionDialog.vue';
import TerminalPane from './components/TerminalPane.vue';
import UserMenu from './components/UserMenu.vue';
import {
  activeTab, can, closeTab, clusters, offline, openTerminal, refresh, renew, services, session, tabs, tabTitle, uploading, type ServiceType, type TerminalTab,
} from './store';
import { questions } from './dialogs';
import FirstLoginView from './views/FirstLoginView.vue';
import LoginView from './views/LoginView.vue';
import { t } from './i18n';

// Only loaded by those who need them.
const DatabasePane = defineAsyncComponent(() => import('./components/DatabasePane.vue'));
const KubePane = defineAsyncComponent(() => import('./components/KubePane.vue'));
type TabType = ServiceType | TerminalTab['type'];
const isDatabase = (t: TabType) => t === 'mysql' || t === 'postgres';
const paneOf = (t: TabType) => (t === 'recording' ? CastPlayer : isDatabase(t) ? DatabasePane : t === 'k8s' ? KubePane : TerminalPane);
const iconOf = (t: TabType) => (t === 'recording' ? Video : isDatabase(t) ? Database : t === 'k8s' ? ShipWheel : SquareTerminal);

const route = useRoute();
const menuOpen = ref(false); // sidebar on small screens
const picker = ref<HTMLDetailsElement>();

watch([() => route.path, activeTab], () => { menuOpen.value = false; });

const isVisible = () => document.visibilityState === 'visible';
const onVisible = () => { if (isVisible()) refresh(); };
const onUnload = (e: BeforeUnloadEvent) => { if (uploading.value || tabs.value.some((t) => t.dirty)) e.preventDefault(); };
const onClick = (e: MouseEvent) => {
  if (picker.value && !picker.value.contains(e.target as globalThis.Node)) picker.value.open = false;
};
let timer = 0;

onMounted(() => {
  refresh();
  timer = window.setInterval(() => { if (isVisible() && (session.username || offline.value)) refresh(); }, 5000);
  document.addEventListener('visibilitychange', onVisible);
  window.addEventListener('beforeunload', onUnload);
  document.addEventListener('click', onClick);
});
onBeforeUnmount(() => {
  clearInterval(timer);
  document.removeEventListener('visibilitychange', onVisible);
  window.removeEventListener('beforeunload', onUnload);
  document.removeEventListener('click', onClick);
});

function pick(cluster: string, s: (typeof services.value)[number]) {
  picker.value!.open = false;
  openTerminal(cluster, s);
}
</script>

<template>
  <p v-if="!session.loaded" class="loading" role="status">{{ offline ? t('无法连接服务器，正在重试…') : '' }}</p>
  <LoginView v-else-if="!session.username" />
  <FirstLoginView v-else-if="session.askChange" />
  <div v-else class="shell">
    <aside class="sidebar" :class="{ open: menuOpen }">
      <div class="brand"><Waypoints :size="24" /><span>HopGate</span></div>
      <p class="self" :title="t('当前集群')"><span class="dot on" />{{ session.cluster }}</p>
      <nav @click="activeTab = 0">
        <h2>{{ t('资源') }}</h2>
        <RouterLink to="/"><Network :size="18" />{{ t('集群|many') }}<span class="count">{{ clusters.length }}</span></RouterLink>
        <RouterLink to="/services"><LayoutGrid :size="18" />{{ t('服务|many') }}<span class="count">{{ services.length }}</span></RouterLink>
        <h2>{{ t('审计') }}</h2>
        <RouterLink to="/recordings"><Video :size="18" />{{ t('会话录像') }}</RouterLink>
        <RouterLink v-if="can('audit.view')" to="/audit"><ScrollText :size="18" />{{ t('操作日志') }}</RouterLink>
        <template v-if="session.admin">
          <h2>{{ t('访问控制') }}</h2>
          <RouterLink to="/users"><Users :size="18" />{{ t('用户|many') }}</RouterLink>
          <RouterLink to="/roles"><ShieldCheck :size="18" />{{ t('角色|many') }}</RouterLink>
        </template>
        <h2>{{ t('设置') }}</h2>
        <RouterLink v-if="session.admin" to="/oidc"><KeyRound :size="18" />SSO</RouterLink>
        <RouterLink v-if="session.admin" to="/backup"><DatabaseBackup :size="18" />{{ t('备份与恢复') }}</RouterLink>
        <RouterLink to="/account"><UserRound :size="18" />{{ t('账号') }}</RouterLink>
      </nav>
      <UserMenu />
    </aside>
    <div v-if="menuOpen" class="backdrop" @click="menuOpen = false" />

    <div class="main">
      <div class="tabbar">
        <button class="icon menu" :aria-label="t('打开菜单')" @click="menuOpen = true"><Menu :size="20" /></button>
        <div class="tabs">
          <div class="tab" :class="{ active: activeTab === 0 }">
            <button @click="activeTab = 0"><LayoutGrid :size="15" />{{ t('控制台') }}</button>
          </div>
          <div v-for="tab in tabs" :key="tab.id" class="tab" :class="{ active: activeTab === tab.id }">
            <button :title="`${tabTitle(tab)} @ ${tab.cluster}`" @click="activeTab = tab.id">
              <component :is="iconOf(tab.type)" :size="15" /><span class="tab-name">{{ tabTitle(tab) }}</span>
              <span v-if="!tab.recording" class="dot" :class="{ on: tab.live }" :title="tab.live ? t('已连接') : t('未连接')" />
            </button>
            <button class="icon close" :aria-label="t('关闭 {0}', tabTitle(tab))" @click="closeTab(tab)"><X :size="14" /></button>
          </div>
        </div>
        <details ref="picker" class="picker">
          <summary :aria-label="t('打开服务')" :title="t('打开服务')"><Plus :size="18" /></summary>
          <div class="popup">
            <template v-for="s in services" :key="s.key">
              <button v-if="s.type !== 'web' && s.usable" @click="pick(s.cluster, s)">
                <component :is="iconOf(s.type)" :size="15" /><span>{{ s.name }}</span><small>{{ s.cluster }}</small>
              </button>
            </template>
            <p v-if="!services.some((s) => s.type !== 'web' && s.usable)">{{ t('暂无可用服务') }}</p>
          </div>
        </details>
      </div>

      <div class="panel">
        <p v-if="offline" class="banner" role="status">{{ t('与服务器的连接已中断，正在重试…') }}</p>
        <p v-if="session.expiresIn < 600" class="banner" role="alert">
          {{ t('{0}{1}后将自动退出登录，所有已打开的标签页将被关闭。', session.renewable ? t('长时间未操作，') : t('登录时间已达上限，'), session.expiresIn < 60 ? t('不到 1 分钟') : t('{0} 分钟', Math.floor(session.expiresIn / 60))) }}
          <button v-if="session.renewable" class="link" @click="renew">{{ t('保持登录') }}</button><template v-else>{{ t('请先保存工作，再重新登录。') }}</template>
        </p>
        <main v-show="activeTab === 0" class="page"><RouterView /></main>
        <component :is="paneOf(tab.type)" v-for="tab in tabs" v-show="activeTab === tab.id" :key="tab.id" v-model:live="tab.live" :tab="tab" :active="activeTab === tab.id" />
      </div>
    </div>
  </div>
  <QuestionDialog v-for="q in questions" :key="q.id" :question="q" />
</template>
