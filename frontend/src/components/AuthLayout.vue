<script setup lang="ts">
import { Database, Globe, Server, ShipWheel, Waypoints } from 'lucide-vue-next';
import LangSelect from './LangSelect.vue';
import { t } from '../i18n';

/**
 * What is seen before the console: clusters in internal networks, each linked to
 * the one in the cloud that this page belongs to. Links are not passed on, so there is only
 * one level of them. That one has services of its own too. It is only a picture. What there really is must not show
 * before a login.
 */
defineProps<{ state: 'idle' | 'busy' | 'refused' | 'open' }>();

const sites = [
  { place: t('办公室'), y: 390, services: [{ icon: Globe, name: t('内网网页') }, { icon: Server, name: t('服务器') }, { icon: Database, name: 'MySQL' }] },
  { place: t('机房'), y: 610, services: [{ icon: Server, name: t('服务器') }, { icon: Database, name: 'PostgreSQL' }, { icon: ShipWheel, name: 'Kubernetes' }] },
];

const row = 40; // between services
const pitch = 24; // between links where they arrive
const gateY = 500; // halfway between the sites
const hub = { x: 836, size: 88 };

/** From a cluster to the current one. They turn by 45° and arrive side by side. */
const links = sites.map((site, i) => {
  const to = gateY + (i - .5) * pitch;
  const turn = 780;
  return `H${turn - Math.abs(site.y - to)}L${turn} ${to}H${hub.x}`;
});

/** From a service to its cluster, and all the way to the gate. */
const lanes = sites.flatMap((site, s) => site.services.map((service, j) => {
  const y = site.y + (j - 1) * row;
  const spoke = `M236 ${y}H${372 - Math.abs(y - site.y)}L372 ${site.y}`;
  return { ...service, x: 80, port: 236, y, spoke, length: 100, path: `${spoke}${links[s]}H${hub.x + hub.size / 2}V${gateY}H994` };
}));

/** Services of the current cluster itself, below it. Their way is shorter. */
const own = [{ icon: Server, name: t('服务器') }, { icon: ShipWheel, name: 'Kubernetes' }];
const middle = hub.x + hub.size / 2;
lanes.push(...own.map((service, j) => {
  const y = 630 + j * row;
  const spoke = `M836 ${y}H${middle - 12}L${middle} ${y - 12}V${gateY + hub.size / 2}`;
  return { ...service, x: 706, port: 836, y, spoke, length: 38, path: `${spoke}V${gateY}H994` };
}));

/** The same for small screens. */
const small = [246, 334].map((x) => ({ x, path: `M${x} 40V${108 - Math.abs(x - 290)}L290 108V152` }));
</script>

<template>
  <main class="auth" :class="state">
    <section class="auth-field">
      <div class="auth-stage">
        <div class="brand"><Waypoints :size="26" /><span>HopGate</span></div>
        <p class="auth-tagline"><span>{{ t('打开浏览器，') }}</span><span>{{ t('安全访问内网资源') }}</span></p>
        <svg class="auth-map" viewBox="0 0 1000 900" aria-hidden="true">
          <g class="border"><path d="M574 318V734" /><text x="588" y="730">{{ t('内网边界，仅向外连接') }}</text></g>
          <text x="588" :y="sites[0].y - 14">{{ t('主动连接，TLS 加密') }}</text>
          <path v-for="(d, i) in links" :key="i" class="lane link" pathLength="100" :d="`M430 ${sites[i].y}${d}`" :style="{ '--i': i }" />
          <path class="lane link" pathLength="100" :d="`M${hub.x + hub.size} ${gateY}H994`" style="--i: 5" />
          <g v-for="(l, i) in lanes" :key="i" :style="{ '--i': i, '--at': `${1.8 + (i * 3.7) % 9}s` }">
            <component :is="l.icon" class="icon" :x="l.x" :y="l.y - 9" :size="18" :stroke-width="1.75" />
            <text :x="l.x + 30" :y="l.y + 5">{{ l.name }}</text>
            <path class="lane" pathLength="100" :d="l.spoke" />
            <path class="pulse" :pathLength="l.length" :d="l.path" />
            <path class="lit" pathLength="100" :d="l.path" />
            <circle class="port" :cx="l.port" :cy="l.y" r="3.5" />
          </g>
          <g v-for="s in sites" :key="s.y" class="node">
            <rect x="370" :y="s.y - 30" width="60" height="60" rx="12" />
            <Waypoints x="386" :y="s.y - 14" :size="28" />
            <text x="370" :y="s.y - 42">HopGate<tspan class="place" dx="8">{{ s.place }}</tspan></text>
          </g>
          <g class="node current">
            <rect :x="hub.x" :y="gateY - hub.size / 2" :width="hub.size" :height="hub.size" rx="16" />
            <Waypoints :x="hub.x + 23" :y="gateY - 21" :size="42" />
            <foreignObject :x="hub.x + hub.size / 2 - 110" :y="gateY - hub.size / 2 - 36" width="220" height="28"><div class="self-name">HopGate<span class="place">{{ t('云上') }}</span><span class="tag">{{ t('当前') }}</span></div></foreignObject>
          </g>
          <g class="gate"><path :d="`M997 ${gateY - 58}v58`" /><path :d="`M997 ${gateY}v58`" /></g>
        </svg>
      </div>
      <svg class="auth-strip" viewBox="0 0 390 156" preserveAspectRatio="xMaxYMid meet" aria-hidden="true">
        <g v-for="(d, i) in small" :key="i" :style="{ '--i': i }">
          <path class="lane" pathLength="100" :d="d.path" /><path class="lit" pathLength="100" :d="d.path" />
          <g class="node"><rect :x="d.x - 14" y="22" width="28" height="28" rx="6" /><Waypoints :x="d.x - 7" y="29" :size="14" /></g>
        </g>
        <g class="node current"><rect x="272" y="88" width="36" height="36" rx="8" /><Waypoints x="281" y="97" :size="18" /></g>
        <g class="gate"><path d="M256 154.5H290" /><path d="M290 154.5H324" /></g>
      </svg>
    </section>
    <section class="auth-entry">
      <LangSelect />
      <div class="auth-entry-body"><slot /></div>
    </section>
  </main>
</template>

<style scoped>
.auth {
  --lane: #333d6e; --label: #a9b3dc; --bright: #e4e9ff; --pulse: #8fa3f5; --lit: #c3ceff;
  display: grid; grid-template-columns: min(100% - 400px, max(55%, 100dvh * 10 / 9)) 1fr; min-height: 100dvh; background: var(--panel);
}
:root[data-theme='light'] .auth { --lane: #a9b5e2; --label: #47527f; --bright: #1b2350; --pulse: #4a5fc4; --lit: #3a4fb8; }

.auth-field { position: relative; overflow: hidden; background: var(--bg); }
.auth-stage { position: absolute; top: 50%; right: 0; width: min(100%, 100dvh * 10 / 9); aspect-ratio: 10 / 9; transform: translateY(-50%); container-type: inline-size; }
.auth-map { position: absolute; inset: 0; width: 100%; height: 100%; }
.brand { position: absolute; top: 7%; left: 8%; padding: 0; color: var(--bright); font-size: max(17px, 1.9cqw); }
.auth-tagline { position: absolute; top: 15.5%; left: 8%; color: var(--bright); font-size: max(26px, 4.2cqw); font-weight: 600; line-height: 1.35; letter-spacing: -.01em; }
.auth-tagline span { display: block; }

text { fill: var(--label); font-size: 16px; }
.icon { color: var(--label); }
.lane, .pulse, .lit, .border path, .gate path { fill: none; stroke-width: 2; stroke-linejoin: round; }
.lane { stroke: var(--lane); stroke-dasharray: 100; animation: draw 1.4s cubic-bezier(.5, 0, .2, 1) backwards; animation-delay: calc(var(--i) * 45ms); }
.port { fill: var(--bg); stroke: var(--pulse); stroke-width: 2; }
.link { stroke-width: 3; animation-duration: .9s; animation-delay: calc(.35s + var(--i) * .15s); }
.node rect { fill: var(--panel); stroke: var(--pulse); stroke-width: 2; }
.node svg { color: var(--pulse); }
.node text { fill: var(--bright); font-weight: 500; }
.current rect { fill: var(--accent-bg); stroke-width: 2.5; }
.current svg { color: var(--bright); }
.node .place { fill: var(--label); color: var(--label); font-weight: 400; }
.self-name { display: flex; align-items: center; justify-content: center; gap: 8px; height: 28px; color: var(--bright); font-size: 16px; font-weight: 500; line-height: 1; white-space: nowrap; }
.self-name .tag { padding: 4px 7px; background: var(--accent-bg); border: 1px solid var(--pulse); border-radius: 5px; font-size: 13px; }
.border path { stroke: var(--label); stroke-width: 1.5; stroke-dasharray: 2 7; opacity: .7; }

/* Links are made from the inside, so that is the way things move. */
.pulse { stroke: var(--pulse); stroke-width: 3; stroke-linecap: round; stroke-dasharray: 2.5 197.5; stroke-dashoffset: 3; animation: travel 9s linear infinite; animation-delay: var(--at); }
/* Once somebody is let in, it is the other way round. */
.lit { stroke: var(--lit); stroke-width: 3; stroke-dasharray: 100 200; stroke-dashoffset: -101; }
.open .lit { stroke-dashoffset: 0; transition: stroke-dashoffset .55s cubic-bezier(.4, 0, .3, 1); transition-delay: calc(var(--i) * 12ms); }
.open .pulse { display: none; }
.node rect { transition: stroke .3s .3s; }
.current rect { transition-delay: .1s; }
.open .node rect { stroke: var(--lit); }

.gate path { stroke: var(--pulse); stroke-width: 5; transition: transform .35s ease-out, stroke .2s; }
.busy .gate path { animation: wait .7s ease-in-out infinite alternate; }
.refused .gate path { stroke: var(--danger); }
.open .auth-map .gate path { stroke: var(--lit); transform: translateY(-46px); }
.open .auth-map .gate path + path { transform: translateY(46px); }
.open .auth-strip .gate path { stroke: var(--lit); transform: translateX(-26px); }
.open .auth-strip .gate path + path { transform: translateX(26px); }

@keyframes draw { from { stroke-dashoffset: 100; } to { stroke-dashoffset: 0; } }
@keyframes travel { from { stroke-dashoffset: 3; } 55%, to { stroke-dashoffset: -102; } }
@keyframes wait { to { opacity: .35; } }

.auth-strip { display: none; }
.auth-entry { position: relative; display: grid; align-content: center; justify-items: center; padding: 72px 32px; }
.auth-entry-body { display: grid; gap: 20px; width: min(340px, 100%); }
.auth-entry-body :deep(h1) { font-size: 24px; }
.auth-entry-body :deep(form) { display: grid; gap: 18px; }
.auth-entry-body :deep(form label) { display: grid; gap: 6px; color: var(--muted); }
.auth-entry-body :deep(form input) { width: 100%; height: 42px; padding: 0 12px; background: var(--card); border: 1px solid var(--line); border-radius: 6px; color: var(--text); }
.auth-entry-body :deep(form input:focus) { border-color: var(--accent); outline: 1px solid var(--accent); outline-offset: 0; }
.auth-entry-body :deep(:is(.primary, .secondary)) { height: 42px; }

@media (max-width: 960px) {
  .auth { grid-template-columns: 1fr; grid-template-rows: 156px 1fr; }
  .auth-stage { inset: 0; width: auto; aspect-ratio: auto; transform: none; }
  .auth-map, .auth-tagline { display: none; }
  .brand { top: 24px; left: 24px; font-size: 18px; }
  .auth-strip { position: absolute; inset: 0; display: block; width: 100%; height: 100%; }
  .auth-entry { align-content: start; padding: 72px 24px 32px; }
}
@media (prefers-reduced-motion: reduce) {
  .lane, .busy .gate path { animation: none; }
  .pulse { display: none; }
  .open .lit, .gate path, .node rect { transition: none; }
}
</style>
