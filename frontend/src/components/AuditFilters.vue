<script setup lang="ts">
import { emptyFilter, isFiltered, localInput, serviceTypes, type Filter } from '../filters';
import { t } from '../i18n';

defineProps<{ users: string[] }>();
const filter = defineModel<Filter>({ required: true });

function set(change: Partial<Filter>) {
  const f = { ...filter.value, ...change };
  if (change.range === 'custom' && !f.from && !f.to) f.from = localInput(new Date(new Date().setHours(0, 0)));
  filter.value = f;
}
const value = (e: Event) => (e.target as HTMLInputElement | HTMLSelectElement).value;
</script>

<template>
  <label class="cluster-filter">{{ t('时间') }}
    <select :value="filter.range" @change="set({ range: value($event) as Filter['range'] })">
      <option value="">{{ t('全部') }}</option>
      <option value="hour">{{ t('最近 1 小时') }}</option>
      <option value="today">{{ t('今天') }}</option>
      <option value="week">{{ t('最近 7 天') }}</option>
      <option value="month">{{ t('最近 30 天') }}</option>
      <option value="custom">{{ t('自定义') }}</option>
    </select>
  </label>
  <template v-if="filter.range === 'custom'">
    <label class="cluster-filter">{{ t('从') }}<input type="datetime-local" :value="filter.from" :max="filter.to || undefined" @change="set({ from: value($event) })" /></label>
    <label class="cluster-filter">{{ t('到') }}<input type="datetime-local" :value="filter.to" :min="filter.from || undefined" @change="set({ to: value($event) })" /></label>
  </template>
  <label class="cluster-filter">{{ t('用户') }}
    <select :value="filter.user" @change="set({ user: value($event) })">
      <option value="">{{ t('全部') }}</option>
      <option v-if="filter.user && !users.includes(filter.user)">{{ filter.user }}</option>
      <option v-for="u in users" :key="u">{{ u }}</option>
    </select>
  </label>
  <label class="cluster-filter">{{ t('服务类型') }}
    <select :value="filter.type" @change="set({ type: value($event) })">
      <option value="">{{ t('全部') }}</option>
      <option v-for="(label, id) in serviceTypes" :key="id" :value="id">{{ label }}</option>
    </select>
  </label>
  <button v-if="isFiltered(filter)" class="services-link" @click="filter = emptyFilter()">{{ t('重置筛选') }}</button>
</template>
