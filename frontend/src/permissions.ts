import type { Permission } from './store';
import { comma, t } from './i18n';

/**
 * What a role may allow, by kind. Except for the last kind, the first
 * permission of each is needed for the others.
 */
export const groups: { name: string; short: string; single?: boolean; items: { id: Permission; label: string }[] }[] = [
  { name: t('Web 服务'), short: 'Web', items: [{ id: 'web.use', label: t('访问|permission') }] },
  {
    name: t('终端'), short: t('终端'), items: [
      { id: 'terminal.open', label: t('连接与查看') }, { id: 'terminal.write', label: t('修改类命令') }, { id: 'terminal.delete', label: t('删除类命令') },
    ],
  },
  {
    name: t('文件|permission'), short: t('文件|permission'), items: [
      { id: 'files.read', label: t('浏览与下载') }, { id: 'files.write', label: t('上传与新建') }, { id: 'files.delete', label: t('删除') },
    ],
  },
  {
    name: 'SQL', short: 'SQL', items: [
      { id: 'sql.read', label: t('查询') }, { id: 'sql.write', label: t('修改') }, { id: 'sql.delete', label: t('删除') },
    ],
  },
  {
    name: 'Kubernetes', short: 'K8s', items: [
      { id: 'k8s.read', label: t('查看') }, { id: 'k8s.write', label: t('修改') }, { id: 'k8s.delete', label: t('删除') }, { id: 'k8s.secrets', label: 'Secret' },
    ],
  },
  {
    name: t('系统管理'), short: '', single: true, items: [
      { id: 'services.manage', label: t('管理服务') }, { id: 'clusters.manage', label: t('管理集群') },
      { id: 'recordings.view', label: t('查看全部录像') }, { id: 'audit.view', label: t('查看操作日志') },
    ],
  },
];

/** Those of a role in a few words. */
export function describe(permissions: Permission[]) {
  return groups.map((g) => {
    const has = g.items.filter((i) => permissions.includes(i.id)).map((i) => i.label);
    if (!has.length) return '';
    if (g.single) return has.join(comma);
    return has.length === g.items.length ? g.short : t('{0}（{1}）', g.short, has.join(comma));
  }).filter(Boolean);
}

/** Checks or clears one, together with what depends on it. */
export function toggle(permissions: Permission[], id: Permission, on: boolean): Permission[] {
  const g = groups.find((x) => x.items.some((i) => i.id === id))!;
  const first = g.items[0].id;
  if (on) return [...new Set([...permissions, ...(g.single ? [] : [first]), id])];
  return permissions.filter((p) => p !== id && (g.single || id !== first || !g.items.some((i) => i.id === p)));
}
