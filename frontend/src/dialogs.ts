import { ref } from 'vue';
import { t } from './i18n';

export interface Question {
  id: number;
  title: string;
  text: string;
  /** What the button says that answers yes. */
  action: string;
  /** Something is lost for good. */
  danger?: boolean;
  /** There is nothing to decide. */
  notice?: boolean;
  answer: (yes: boolean) => void;
}

/** Open questions, shown by App.vue. The latest is on top. */
export const questions = ref<Question[]>([]);
let nextId = 1;

function open(q: Omit<Question, 'id' | 'answer'>) {
  return new Promise<boolean>((resolve) => {
    const id = nextId++;
    questions.value.push({ ...q, id, answer: (yes) => {
      questions.value = questions.value.filter((x) => x.id !== id);
      resolve(yes);
    } });
  });
}

/** Like confirm() of the browser, in the console's own style. */
export const confirmAction = (title: string, text: string, action: string, danger = false) => open({ title, text, action, danger });

/** Like alert() of the browser, for what went wrong. */
export const showError = (text: string) => open({ title: t('操作失败'), text, action: t('确定'), notice: true });

/** Answers no to everything, as nobody is left to ask. */
export const dismissAll = () => questions.value.forEach((q) => q.answer(false));
