import { t } from './i18n';
/** What the audit pages can be filtered by. Empty means all. */
export interface Filter {
  range: '' | 'hour' | 'today' | 'week' | 'month' | 'custom';
  /** Local times as in datetime-local inputs, for the custom range. */
  from: string;
  to: string;
  user: string;
  type: string;
}

export const emptyFilter = (): Filter => ({ range: '', from: '', to: '', user: '', type: '' });

/** Whether it leaves anything out. */
export const isFiltered = (f: Filter) => !!(f.user || f.type || (f.range === 'custom' ? f.from || f.to : f.range));

export const serviceTypes: Record<string, string> = {
  terminal: t('终端 / SSH'), web: 'Web', mysql: 'MySQL', postgres: 'PostgreSQL', k8s: 'Kubernetes',
};

/** The range as times; to is exclusive. */
export function bounds(f: Filter): { from?: Date; to?: Date } {
  const now = new Date();
  const midnight = (daysAgo: number) => new Date(now.getFullYear(), now.getMonth(), now.getDate() - daysAgo);
  switch (f.range) {
    case 'hour': return { from: new Date(+now - 3600_000) };
    case 'today': return { from: midnight(0) };
    case 'week': return { from: midnight(6) };
    case 'month': return { from: midnight(29) };
    case 'custom': return {
      from: f.from ? new Date(f.from) : undefined,
      to: f.to ? new Date(+new Date(f.to) + 60_000) : undefined, // the chosen minute is included
    };
  }
  return {};
}

export function localInput(d: Date) {
  const two = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())}T${two(d.getHours())}:${two(d.getMinutes())}`;
}

/** What was done to files, in recordings. */
export const fileActions: Record<string, string> = { upload: t('上传'), download: t('下载'), mkdir: t('新建目录'), delete: t('删除') };
