import '@fontsource/ibm-plex-sans/latin-400.css';
import '@fontsource/ibm-plex-sans/latin-500.css';
import '@fontsource/ibm-plex-sans/latin-600.css';
import '@fontsource/ibm-plex-mono/latin-400.css';
import '@fontsource/ibm-plex-mono/latin-600.css';
import '@xterm/xterm/css/xterm.css';
import './style.css';
import { createApp } from 'vue';
import { createRouter, createWebHistory } from 'vue-router';
import App from './App.vue';
import AccountView from './views/AccountView.vue';
import AuditView from './views/AuditView.vue';
import BackupView from './views/BackupView.vue';
import ClustersView from './views/ClustersView.vue';
import OIDCView from './views/OIDCView.vue';
import RecordingsView from './views/RecordingsView.vue';
import RolesView from './views/RolesView.vue';
import ServicesView from './views/ServicesView.vue';
import UsersView from './views/UsersView.vue';
import { t } from './i18n';

const router = createRouter({
  history: createWebHistory(import.meta.env.BASE_URL),
  routes: [
    { path: '/', component: ClustersView, meta: { title: t('集群|many') } },
    { path: '/services', component: ServicesView, meta: { title: t('服务|many') } },
    { path: '/recordings', component: RecordingsView, meta: { title: t('会话录像') } },
    { path: '/audit', component: AuditView, meta: { title: t('操作日志') } },
    { path: '/users', component: UsersView, meta: { title: t('用户|many') } },
    { path: '/roles', component: RolesView, meta: { title: t('角色|many') } },
    { path: '/oidc', component: OIDCView, meta: { title: t('SSO 单点登录') } },
    { path: '/backup', component: BackupView, meta: { title: t('备份与恢复') } },
    { path: '/account', component: AccountView, meta: { title: t('账号') } },
    { path: '/:rest(.*)', redirect: '/' },
  ],
});
router.afterEach((to) => {
  document.title = `${to.meta.title} · HopGate`;
});

createApp(App).use(router).mount('#app');
