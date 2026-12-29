<script setup lang="ts">
import type { Component } from 'vue';
defineProps<{ icon: Component; section: string; title: string; description: string }>();
</script>

<template>
  <header class="page-header">
    <span class="page-icon"><component :is="icon" :size="22" /></span>
    <div>
      <p class="eyebrow">{{ section }}</p>
      <h1>{{ title }}</h1>
      <p class="muted">{{ description }}</p>
    </div>
    <div v-if="$slots.default" class="page-actions"><slot /></div>
  </header>
</template>
