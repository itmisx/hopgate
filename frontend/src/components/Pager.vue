<script lang="ts">
import { ref, watch } from 'vue';

const sizes = [20, 50, 100, 200];
const saved = Number(localStorage.getItem('page-size'));
/** How many entries the lists show at a time, the same for all of them. */
export const pageSize = ref(sizes.includes(saved) ? saved : 50);
watch(pageSize, (n) => localStorage.setItem('page-size', String(n)));
</script>

<script setup lang="ts">
import { ChevronLeft, ChevronRight, ChevronsLeft } from 'lucide-vue-next';
import { computed } from 'vue';
import { t } from '../i18n';

/** more: there are more entries than total, but nobody has counted them. */
const props = defineProps<{ total: number; more?: boolean; last: boolean; disabled?: boolean }>();
const page = defineModel<number>('page', { required: true }); // from 1
const pages = computed(() => Math.max(page.value, Math.ceil(props.total / pageSize.value)));
</script>

<template>
  <nav class="pager" :aria-label="t('分页')">
    <label>{{ t('每页') }} <select v-model.number="pageSize" :disabled="disabled"><option v-for="n in sizes" :key="n" :value="n">{{ n }}</option></select> {{ t('条') }}</label>
    <span class="muted">{{ more ? t('超过 {0} 条', total) : t('共 {0} 条', total) }}</span>
    <button class="icon" :title="t('第一页')" :aria-label="t('第一页')" :disabled="disabled || page === 1" @click="page = 1"><ChevronsLeft :size="15" /></button>
    <button class="icon" :title="t('上一页')" :aria-label="t('上一页')" :disabled="disabled || page === 1" @click="page--"><ChevronLeft :size="15" /></button>
    <span aria-live="polite">{{ more ? t('第 {0} 页', page) : t('第 {0} / {1} 页', page, pages) }}</span>
    <button class="icon" :title="t('下一页')" :aria-label="t('下一页')" :disabled="disabled || last" @click="page++"><ChevronRight :size="15" /></button>
  </nav>
</template>
