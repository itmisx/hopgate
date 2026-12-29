import { computed, onBeforeUnmount, ref } from 'vue';
import { openLink, type Message } from './link';
import type { TerminalTab } from './store';

/** The connection behind a tab that is not a terminal. */
export function useSession(tab: TerminalTab, on: { ready?: (m: Message) => void; message?: (m: any) => void; end?: () => void }) {
  const stage = ref<'connecting' | 'live' | 'lost' | 'ended'>('connecting');
  const message = ref('');
  const id = ref('');
  const link = openLink(tab, {
    start: () => ({ type: 'start' }),
    ready(m) {
      id.value = m.id!;
      message.value = m.message ?? '';
      stage.value = 'live';
      on.ready?.(m);
    },
    message: (m) => on.message?.(m),
    lost() { stage.value = 'lost'; },
    end(text) {
      stage.value = 'ended';
      message.value = text;
      on.end?.();
    },
  });
  function connect() {
    stage.value = 'connecting';
    link.connect();
  }
  connect();
  onBeforeUnmount(link.close);
  return { stage, message, id, connect, send: link.send, live: computed(() => stage.value === 'live') };
}
