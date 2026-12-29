import {
  Activity, Box, Cable, CalendarClock, CirclePlay, Cylinder, FileSliders, Folder, Gauge, HardDrive, HardDriveUpload, KeyRound, Layers, Layers2, LayoutGrid,
  Link, ListOrdered, Lock, Network, Puzzle, Route, Server, Shapes, Shield, ShieldCheck, TrendingUp, UserRound,
} from 'lucide-vue-next';
import type { Component } from 'vue';
import { api } from './store';
import { t, tr } from './i18n';

export interface Kind { group: string; version: string; resource: string; kind: string; namespaced: boolean; label?: string }

const kind = (label: string, gv: string, resource: string, name: string, namespaced = true): Kind => {
  const [group, version] = gv.includes('/') ? gv.split('/') : ['', gv];
  return { label, group, version, resource, kind: name, namespaced };
};

export const common: { title: string; kinds: Kind[] }[] = [
  { title: t('工作负载'), kinds: [
    kind('Pods', 'v1', 'pods', 'Pod'), kind('Deployments', 'apps/v1', 'deployments', 'Deployment'),
    kind('StatefulSets', 'apps/v1', 'statefulsets', 'StatefulSet'), kind('DaemonSets', 'apps/v1', 'daemonsets', 'DaemonSet'),
    kind('Jobs', 'batch/v1', 'jobs', 'Job'), kind('CronJobs', 'batch/v1', 'cronjobs', 'CronJob'),
  ] },
  { title: t('网络'), kinds: [kind('Services', 'v1', 'services', 'Service'), kind('Ingresses', 'networking.k8s.io/v1', 'ingresses', 'Ingress')] },
  { title: t('配置与存储'), kinds: [
    kind('ConfigMaps', 'v1', 'configmaps', 'ConfigMap'), kind('Secrets', 'v1', 'secrets', 'Secret'),
    kind('PVC', 'v1', 'persistentvolumeclaims', 'PersistentVolumeClaim'), kind('PV', 'v1', 'persistentvolumes', 'PersistentVolume', false),
  ] },
  { title: t('集群'), kinds: [kind('Nodes', 'v1', 'nodes', 'Node', false), kind('Namespaces', 'v1', 'namespaces', 'Namespace', false), kind('Events', 'v1', 'events', 'Event')] },
];

export const kindId = (k: Kind) => `${k.group}/${k.resource}`;

/** Whether Kubernetes itself brings the group. Others come from what is installed in it. */
const builtin = (group: string) => !group.includes('.') || group.endsWith('.k8s.io');

const icons: Record<string, Component> = {
  '/pods': Box, 'apps/deployments': Layers, 'apps/statefulsets': ListOrdered, 'apps/daemonsets': LayoutGrid, 'batch/jobs': CirclePlay, 'batch/cronjobs': CalendarClock,
  '/services': Network, 'networking.k8s.io/ingresses': Route,
  '/configmaps': FileSliders, '/secrets': KeyRound, '/persistentvolumeclaims': HardDriveUpload, '/persistentvolumes': HardDrive,
  '/nodes': Server, '/namespaces': Folder, '/events': Activity,
  // Not among the common ones:
  'events.k8s.io/events': Activity, 'apps/replicasets': Layers2, 'autoscaling/horizontalpodautoscalers': TrendingUp,
  '/endpoints': Cable, 'discovery.k8s.io/endpointslices': Cable, 'networking.k8s.io/ingressclasses': Route, 'networking.k8s.io/networkpolicies': Shield,
  '/serviceaccounts': UserRound, '/resourcequotas': Gauge, '/limitranges': Gauge, 'storage.k8s.io/storageclasses': Cylinder, 'coordination.k8s.io/leases': Lock,
  'rbac.authorization.k8s.io/roles': ShieldCheck, 'rbac.authorization.k8s.io/clusterroles': ShieldCheck,
  'rbac.authorization.k8s.io/rolebindings': Link, 'rbac.authorization.k8s.io/clusterrolebindings': Link,
  'apiextensions.k8s.io/customresourcedefinitions': Puzzle,
};
export const kindIcon = (k: Kind) => icons[kindId(k)] ?? (builtin(k.group) ? Shapes : Puzzle);

/** By API group: those of Kubernetes first, then what is installed in it. */
export function byGroup(kinds: Kind[]) {
  const groups = new Map<string, Kind[]>();
  for (const k of kinds) groups.set(k.group, [...(groups.get(k.group) ?? []), k]);
  return [...groups].map(([group, kinds]) => ({ group, kinds }))
    .sort((a, b) => Number(builtin(b.group)) - Number(builtin(a.group)) || a.group.localeCompare(b.group));
}

export function kubePath(k: Kind, namespace?: string, name?: string, sub?: string) {
  let p = k.group ? `apis/${k.group}/${k.version}` : `api/${k.version}`;
  if (k.namespaced && namespace) p += `/namespaces/${encodeURIComponent(namespace)}`;
  p += `/${k.resource}`;
  if (name) p += `/${encodeURIComponent(name)}`;
  return sub ? `${p}/${sub}` : p;
}

/** Requests to the API server; failures throw an Error with a text for the user. */
export function kubeClient(session: () => string) {
  async function request(path: string, init: RequestInit & { accept?: string; type?: string } = {}) {
    const headers: Record<string, string> = { Accept: init.accept ?? 'application/json' };
    if (init.type) headers['Content-Type'] = init.type;
    const res = await api(`kube/${session()}/${path}`, init, headers);
    if (res.ok) return res;
    const text = (await res.text()).trim();
    let message = text;
    try {
      message = JSON.parse(text).message || text;
    } catch { /* not a Status */ }
    throw new Error(tr(message) || t('请求失败（{0}）', res.status));
  }

  let all: Promise<Kind[]> | undefined;
  /** Every kind the server knows, including custom resources. */
  async function discover() {
    const groups: { version: string }[][] = (await (await request('apis')).json()).groups.map((g: { versions: { groupVersion: string }[]; preferredVersion: { groupVersion: string } }) =>
      [g.preferredVersion, ...g.versions.filter((v) => v.groupVersion !== g.preferredVersion.groupVersion)].map((v) => ({ version: v.groupVersion })));
    const versions = ['v1', ...groups.flat().map((v) => v.version)];
    const lists = await Promise.all(versions.map(async (gv) => {
      try {
        const l = await (await request(gv === 'v1' ? 'api/v1' : `apis/${gv}`)).json();
        const [group, version] = gv.includes('/') ? gv.split('/') : ['', gv];
        return (l.resources as { name: string; kind: string; namespaced: boolean; verbs: string[] }[])
          .filter((r) => !r.name.includes('/'))
          .map((r) => ({ group, version, resource: r.name, kind: r.kind, namespaced: r.namespaced, listable: r.verbs.includes('list') }));
      } catch {
        return []; // an aggregated API that is down
      }
    }));
    return lists.flat();
  }
  return { request, kinds: () => (all ??= discover().catch((e) => { all = undefined; throw e; })) };
}
