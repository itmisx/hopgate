<script setup lang="ts">
import { Check, ChevronDown, X } from 'lucide-vue-next';
import { computed, nextTick, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue';
import { adminRole } from '../access';
import { api } from '../store';
import { t, tr } from '../i18n';

/** Names of roles, chosen from a list or typed: those of users who log in at another cluster are not known here. */
const model = defineModel<string[]>({ required: true });
const id = useId();
const box = ref<HTMLElement>();
const input = ref<HTMLInputElement>();
const list = ref<HTMLElement>();
const text = ref('');
const open = ref(false);
const active = ref(-1);

const roles = ref<{ name: string; description: string }[]>([]);
onMounted(async () => {
  try {
    const res = await api('roles');
    if (res.ok) roles.value = await res.json();
  } catch { /* names can be typed as well */ }
});
const known = computed(() => [
  { name: adminRole, hint: t('内置，系统管理员') },
  ...roles.value.map((r) => ({ name: r.name, hint: tr(r.description) })),
]);
const options = computed(() => {
  const q = text.value.trim();
  const found = known.value.filter((o) => o.name.toLowerCase().includes(q.toLowerCase()));
  return q && !known.value.some((o) => o.name === q) ? [...found, { name: q, hint: t('添加此名称') }] : found;
});
watch(text, () => { active.value = text.value.trim() ? 0 : -1; });

// The list is in the top layer, as the dialog would cut it off.
function place() {
  if (!list.value || !box.value) return;
  const r = box.value.getBoundingClientRect();
  const below = innerHeight - r.bottom - 12;
  const up = below < 200 && r.top > below;
  Object.assign(list.value.style, {
    left: `${r.left}px`, width: `${r.width}px`, maxHeight: `${Math.min(240, up ? r.top - 12 : below)}px`,
    top: up ? 'auto' : `${r.bottom + 4}px`, bottom: up ? `${innerHeight - r.top + 4}px` : 'auto',
  });
}
async function show() {
  if (open.value) return;
  open.value = true;
  await nextTick();
  list.value?.showPopover();
  place();
}
function hide() {
  open.value = false;
  active.value = -1;
}
watch([model, options], () => nextTick(place), { deep: true });
const onScroll = (e: Event) => { if (open.value && !list.value?.contains(e.target as Node)) place(); };
onMounted(() => { window.addEventListener('scroll', onScroll, true); window.addEventListener('resize', place); });
onBeforeUnmount(() => { window.removeEventListener('scroll', onScroll, true); window.removeEventListener('resize', place); });

const remove = (name: string) => { model.value = model.value.filter((r) => r !== name); };
function toggle(name: string) {
  if (model.value.includes(name)) remove(name);
  else model.value = [...model.value, name];
  text.value = '';
}
function addTyped() {
  const typed = text.value.split(/[,，、]/).map((r) => r.trim()).filter(Boolean);
  if (typed.length) model.value = [...new Set([...model.value, ...typed])];
  text.value = '';
}
function onInput() {
  if (/[,，、]/.test(text.value)) addTyped();
  show();
}
function onKey(e: KeyboardEvent) {
  if (e.isComposing) return;
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault();
    show();
    const n = options.value.length;
    if (n) active.value = e.key === 'ArrowDown' ? (active.value + 1) % n : (Math.max(active.value, 0) - 1 + n) % n;
    nextTick(() => list.value?.querySelector('.active')?.scrollIntoView({ block: 'nearest' }));
  } else if (e.key === 'Enter' && open.value) {
    e.preventDefault(); // not the form
    const o = options.value[active.value];
    if (o) toggle(o.name);
    else hide();
  } else if (e.key === 'Escape' && open.value) {
    e.preventDefault(); // not the dialog
    e.stopPropagation();
    text.value = '';
    hide();
  } else if (e.key === 'Backspace' && !text.value && model.value.length) {
    remove(model.value[model.value.length - 1]);
  }
}
function onBlur() {
  addTyped();
  hide();
}
</script>

<template>
  <div class="field">
    <label :for="id">{{ t('允许的角色（可选）') }}</label>
    <div ref="box" class="role-select" @mousedown.self.prevent="input!.focus(); show()">
      <span v-for="r in model" :key="r" class="badge">{{ r }}<button type="button" :aria-label="t('移除角色 {0}', r)" @click="remove(r)"><X :size="12" /></button></span>
      <input
        :id="id" ref="input" v-model="text" name="roles" role="combobox" autocomplete="off" spellcheck="false" aria-autocomplete="list" :aria-expanded="open" :aria-controls="`${id}-list`"
        :aria-activedescendant="active >= 0 ? `${id}-${active}` : undefined" :placeholder="model.length ? '' : t('选择或输入角色')"
        @focus="show" @click="show" @input="onInput" @keydown="onKey" @blur="onBlur"
      />
      <ChevronDown :size="16" aria-hidden="true" />
    </div>
    <div v-if="open" :id="`${id}-list`" ref="list" class="role-options" popover="manual" role="listbox" aria-multiselectable="true" :aria-label="t('角色|many')" @mousedown.prevent>
      <div v-for="(o, i) in options" :id="`${id}-${i}`" :key="o.name" role="option" :aria-selected="model.includes(o.name)" :class="{ active: i === active }" @click="toggle(o.name)">
        <Check :size="14" :class="{ off: !model.includes(o.name) }" /><span>{{ o.name }}</span><small>{{ o.hint }}</small>
      </div>
    </div>
  </div>
</template>
