<script setup lang="ts">
import { ref } from 'vue';
import Modal from './Modal.vue';
import type { Question } from '../dialogs';
import { t } from '../i18n';

const props = defineProps<{ question: Question }>();
const yes = ref(false);
</script>

<template>
  <!-- The browser closes the dialog for us, which also returns the focus. -->
  <Modal class="question" :title="question.title" @close="props.question.answer(yes)">
    <form method="dialog">
      <p class="muted">{{ question.text }}</p>
      <div class="buttons">
        <button :class="question.danger ? 'danger' : 'primary'" :autofocus="!question.danger" @click="yes = true">{{ question.action }}</button>
        <button v-if="!question.notice" class="secondary" :autofocus="question.danger">{{ t('取消') }}</button>
      </div>
    </form>
  </Modal>
</template>
