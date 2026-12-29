import { ref } from 'vue';
import { api, clusters, type Permission } from './store';
import { t } from './i18n';

export interface User {
  id: string;
  name: string;
  source: 'local' | 'oidc';
  self: boolean;
  /** Given in the console; configAdmin is by the role mapping of single sign-on. */
  admin: boolean;
  configAdmin: boolean;
  roles: string[];
  /** At the identity provider, as of the last login, and what they are mapped to here. */
  oidcRoles: string[];
  mappedRoles: string[];
  disabled: boolean;
  /** Of single sign-on. Stale: no longer used, so the user cannot log in. */
  issuer?: string;
  stale: boolean;
  totp: boolean;
  lastLogin?: string;
}
export interface Role { name: string; description: string; permissions: Permission[]; builtin: boolean }

/** The built-in role of administrators. A role of the same name from single sign-on is not it. */
export const adminRole = 'admin';

/** Users without any role have the permissions of this one. */
export const defaultRole = 'viewer';

export const users = ref<User[]>();
export const roles = ref<Role[]>([]);
/** Whether local users can log in. */
export const passwordLogin = ref(true);
export const loadError = ref('');

export async function loadAccess() {
  try {
    const res = await api('users');
    if (!res.ok) throw new Error('unexpected status');
    const data = await res.json();
    users.value = data.users;
    roles.value = data.roles;
    passwordLogin.value = data.password;
    loadError.value = '';
  } catch {
    loadError.value = t('无法读取用户和角色，请刷新页面');
  }
}

export const membersOf = (role: string) => (users.value ?? []).filter((u) => [...u.roles, ...u.mappedRoles].includes(role));
export const servicesOf = (role: string) =>
  clusters.value.flatMap((c) => c.services.filter((s) => s.allowedRoles?.includes(role)).map((s) => `${s.name} @ ${c.name}`));
