<script setup lang="ts">
import { Search } from 'lucide-vue-next';
defineProps<{ label: string }>();
const model = defineModel<string>({ required: true });
</script>

<template>
  <label class="search"><Search :size="16" /><input v-model="model" type="search" :placeholder="label" :aria-label="label" /></label>
</template>
