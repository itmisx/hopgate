<script setup lang="ts">
import { Globe } from 'lucide-vue-next';
import { lang, languages, setLang, t, type Lang } from '../i18n';
</script>

<template>
  <label class="lang-select"><Globe :size="16" aria-hidden="true" />
    <select :value="lang" name="language" :aria-label="t('语言')" @change="setLang(($event.target as HTMLSelectElement).value as Lang)">
      <option v-for="l in languages" :key="l.id" :value="l.id" :lang="l.id">{{ l.name }}</option>
    </select>
  </label>
</template>
