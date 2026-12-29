<script setup lang="ts">
import { ChevronsUpDown, LogOut } from 'lucide-vue-next';
import { onBeforeUnmount, onMounted, ref } from 'vue';
import { lang, languages, setLang, t } from '../i18n';
import { logout, session, theme, toggleTheme } from '../store';

const box = ref<HTMLDetailsElement>();
const themes = [{ id: 'dark', name: t('深色') }, { id: 'light', name: t('浅色') }];

const onClick = (e: MouseEvent) => { if (!box.value!.contains(e.target as Node)) box.value!.open = false; };
function onEscape() {
  if (!box.value!.open) return;
  box.value!.open = false;
  box.value!.querySelector('summary')!.focus();
}
onMounted(() => document.addEventListener('click', onClick));
onBeforeUnmount(() => document.removeEventListener('click', onClick));
</script>

<template>
  <details ref="box" class="user-menu" @keydown.esc="onEscape">
    <summary class="user" :title="session.username">
      <span class="avatar" aria-hidden="true">{{ session.username[0].toUpperCase() }}</span>
      <span class="user-name">{{ session.username }}</span>
      <ChevronsUpDown :size="14" aria-hidden="true" />
    </summary>
    <div class="user-popup">
      <p class="full-name">{{ session.username }}</p>
      <div class="choice"><span id="menu-lang">{{ t('语言') }}</span>
        <div class="segments" role="group" aria-labelledby="menu-lang">
          <button v-for="l in languages" :key="l.id" :lang="l.id" :aria-pressed="l.id === lang" @click="l.id !== lang && setLang(l.id)">{{ l.name }}</button>
        </div>
      </div>
      <div class="choice"><span id="menu-theme">{{ t('外观') }}</span>
        <div class="segments" role="group" aria-labelledby="menu-theme">
          <button v-for="x in themes" :key="x.id" :aria-pressed="x.id === theme" @click="x.id !== theme && toggleTheme()">{{ x.name }}</button>
        </div>
      </div>
      <button class="sign-out" @click="logout"><LogOut :size="16" />{{ t('退出登录') }}</button>
    </div>
  </details>
</template>
