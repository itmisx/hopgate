import { messages, parts, wholes } from './en';

/**
 * The console's language. The texts are written in Chinese where they are used
 * and looked up by it, so Chinese needs no dictionary. Changing the language
 * reloads the page: nothing has to react to it.
 */
export type Lang = 'zh' | 'en';

const saved = localStorage.getItem('lang');
export const lang: Lang = saved === 'zh' || saved === 'en' ? saved : /^zh\b/i.test(navigator.language) ? 'zh' : 'en';
const english = lang === 'en';

/** Swedish dates are 2006-01-02, which reads the same everywhere. */
export const dateLocale = english ? 'sv-SE' : 'zh-CN';
/** Between the items of a list. */
export const comma = english ? ', ' : '、';

document.documentElement.lang = english ? 'en' : 'zh-CN';
remember(lang);

/** Tells the server too, for the few pages that it writes itself. */
function remember(l: Lang) {
  document.cookie = `hopgate_lang=${l}; path=/; max-age=31536000; samesite=lax`;
}

/** Each in itself, for those who cannot read the current one. */
export const languages: { id: Lang; name: string }[] = [{ id: 'zh', name: '简体中文' }, { id: 'en', name: 'English' }];

export function setLang(next: Lang) {
  localStorage.setItem('lang', next);
  remember(next);
  location.reload();
}

const fill = (text: string, args: unknown[]) => text.replace(/\{(\d)\}/g, (_, i) => String(args[i] ?? ''));

/**
 * A text of the console, with {0}, {1}… replaced by args. What follows a | is
 * not shown: it tells apart what is the same in Chinese only.
 */
export function t(text: keyof typeof messages, ...args: unknown[]): string {
  return fill(english ? messages[text] : text.replace(/\|\w+$/, ''), args);
}

const han = /[\p{Script=Han}、]/u;
const pattern = (text: string) => text.split(/\{\d\}/).map((s) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'));
const order = (text: string) => [...text.matchAll(/\{(\d)\}/g)].map((m) => +m[1]);

interface Rule { find: RegExp; order: number[]; text: string }
let wholeRules: Rule[] | undefined;
let partRules: Rule[] | undefined;

function apply(rule: Rule, groups: string[]) {
  const args: string[] = [];
  rule.order.forEach((n, i) => { args[n] = tr(groups[i]); });
  return fill(rule.text, args);
}

/**
 * A text from a server, which always writes Chinese: also from other clusters
 * and in old logs. What is not known is left as it is.
 */
export function tr(text: string): string;
export function tr(text: string | undefined): string | undefined;
export function tr(text: string | undefined): string | undefined {
  if (!english || !text || !han.test(text)) return text;
  if (Object.hasOwn(wholes, text)) return wholes[text];
  wholeRules ??= Object.entries(wholes).filter(([k]) => k.includes('{'))
    .map(([k, v]) => ({ find: new RegExp(`^${pattern(k).join('([^]*?)')}$`), order: order(k), text: v }));
  for (const rule of wholeRules) {
    const m = rule.find.exec(text);
    if (m) return apply(rule, m.slice(1));
  }
  // Errors have others in them. The longest first, so that none breaks another.
  partRules ??= Object.entries(parts).sort(([a], [b]) => b.length - a.length)
    .map(([k, v]) => ({ find: new RegExp(pattern(k).join('([^\\n]*?)'), 'g'), order: order(k), text: v }));
  for (const rule of partRules) {
    if (!han.test(text!)) break;
    text = text!.replace(rule.find, (_, ...rest) => apply(rule, rest.slice(0, rule.order.length)));
  }
  return text;
}

/** Translates only what the server adds to a text that it cut short. */
export const trNote = (text: string) => (english ? text.replace(/(?<=…)（[^（）]*）$/, (note) => wholes[note] ?? tr(note)) : text);
