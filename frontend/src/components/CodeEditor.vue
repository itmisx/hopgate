<script setup lang="ts">
import { autocompletion, closeBrackets, completionKeymap } from '@codemirror/autocomplete';
import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands';
import { MySQL, PostgreSQL, sql, type SQLNamespace } from '@codemirror/lang-sql';
import { yaml } from '@codemirror/lang-yaml';
import { bracketMatching, ensureSyntaxTree, syntaxHighlighting } from '@codemirror/language';
import { highlightSelectionMatches, searchKeymap } from '@codemirror/search';
import { Compartment, EditorState } from '@codemirror/state';
import { drawSelection, EditorView, keymap, lineNumbers, placeholder } from '@codemirror/view';
import { classHighlighter } from '@lezer/highlight';
import { onBeforeUnmount, onMounted, ref, watch } from 'vue';

const props = defineProps<{ lang: 'mysql' | 'postgres' | 'yaml'; schema?: SQLNamespace; defaultSchema?: string; hint?: string; label: string; readOnly?: boolean }>();
const text = defineModel<string>({ required: true });
const emit = defineEmits<{ run: []; runCurrent: []; format: []; selected: [text: string] }>();

const box = ref<HTMLElement>();
const language = new Compartment();
const lang = () => props.lang === 'yaml' ? yaml()
  : sql({ dialect: props.lang === 'mysql' ? MySQL : PostgreSQL, schema: props.schema, defaultSchema: props.defaultSchema, upperCaseKeywords: true });
let view: EditorView | undefined;

onMounted(() => {
  view = new EditorView({
    parent: box.value,
    state: EditorState.create({
      doc: text.value,
      extensions: [
        keymap.of([
          { key: 'Mod-Enter', run: () => (emit('run'), true) },
          ...(props.lang === 'yaml' ? [] : [{ key: 'Mod-Shift-Enter', run: () => (emit('runCurrent'), true) }, { key: 'Mod-Shift-f', run: () => (emit('format'), true) }]),
        ]),
        lineNumbers(), history(), drawSelection(), bracketMatching(), closeBrackets(), autocompletion(), highlightSelectionMatches(),
        keymap.of([...completionKeymap, ...searchKeymap, ...historyKeymap, ...defaultKeymap, indentWithTab]),
        syntaxHighlighting(classHighlighter), language.of(lang()), EditorState.readOnly.of(props.readOnly), placeholder(props.hint ?? ''),
        EditorView.contentAttributes.of({ 'aria-label': props.label }),
        EditorView.updateListener.of((u) => {
          if (u.docChanged) text.value = u.state.doc.toString();
          if (u.selectionSet || u.docChanged) {
            const { from, to } = u.state.selection.main;
            emit('selected', u.state.sliceDoc(from, to));
          }
        }),
      ],
    }),
  });
});
onBeforeUnmount(() => view?.destroy());
watch(text, (t) => { if (view && t !== view.state.doc.toString()) view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: t } }); });
watch(() => [props.schema, props.defaultSchema], () => view?.dispatch({ effects: language.reconfigure(lang()) }));

/** The SQL statement at the cursor, or else the one before it. */
function statement() {
  if (!view) return '';
  const { state } = view;
  const { head } = state.selection.main;
  const all = ensureSyntaxTree(state, state.doc.length, 500)?.topNode.getChildren('Statement') ?? [];
  const s = all.find((n) => n.from <= head && head <= n.to) ?? all.filter((n) => n.to < head).pop() ?? all[0];
  return s ? state.sliceDoc(s.from, s.to).trim() : '';
}
/** Changes the selection, or everything if there is none. Can be undone. */
function transform(f: (s: string) => string) {
  if (!view) return;
  const { from, to, empty } = view.state.selection.main;
  const [start, end] = empty ? [0, view.state.doc.length] : [from, to];
  const old = view.state.sliceDoc(start, end);
  const insert = f(old);
  if (insert !== old) view.dispatch({ changes: { from: start, to: end, insert }, selection: empty ? { anchor: Math.min(from, insert.length) } : { anchor: start, head: start + insert.length }, scrollIntoView: true });
  view.focus();
}
/** Adds text at the end and selects it. */
function append(s: string) {
  if (!view) return;
  const { doc } = view.state;
  const kept = doc.toString().trimEnd();
  const gap = kept ? (kept.endsWith(';') ? '\n\n' : ';\n\n') : '';
  view.dispatch({ changes: { from: kept.length, to: doc.length, insert: gap + s }, selection: { anchor: kept.length + gap.length, head: kept.length + gap.length + s.length }, scrollIntoView: true });
  view.focus();
}
defineExpose({ focus: () => view?.focus(), statement, transform, append });
</script>

<template><div ref="box" class="code" /></template>
