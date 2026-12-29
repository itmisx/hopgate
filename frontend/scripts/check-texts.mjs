// Finds texts that would stay Chinese in the English console: those written
// into the sources without t(), and those of the server that en.ts lacks.
// It also finds translations that nothing uses. The compiler checks the rest.
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';

const root = new URL('..', import.meta.url).pathname;
const han = /\p{Script=Han}/u;
const walk = (dir) => readdirSync(dir).flatMap((f) => (statSync(join(dir, f)).isDirectory() ? walk(join(dir, f)) : join(dir, f)));
const problems = [];

const [messages, server] = readFileSync(join(root, 'src/en.ts'), 'utf8').split('/** Texts from servers that are translated only');
const used = new Set();
for (const file of walk(join(root, 'src'))) {
  if (!/\.(vue|ts)$/.test(file) || /\/(en|i18n)\.ts$/.test(file)) continue;
  const rest = readFileSync(file, 'utf8').replace(/(?<![\w.$])t\(\s*'((?:[^'\\]|\\.)*)'/g, (_, key) => {
    used.add(key.replaceAll('&quot;', '"'));
    return 't(';
  });
  rest.split('\n').forEach((line, i) => { if (han.test(line) && !line.endsWith('// i18n: a value')) problems.push(`${file}:${i + 1}: not translated: ${line.trim()}`); });
}
for (const [, key] of messages.matchAll(/^ {2}'((?:[^'\\]|\\.)*)':/gm)) if (!used.has(key)) problems.push(`src/en.ts: not used: ${key}`);

// Written by the server itself (proxy.go), into recordings and archives, or
// only a separator.
const elsewhere = [/^\[已拦截\] 当前账号缺少权限：%s$/, /web\/proxy\.go$/, /^> 切换到数据库 $/, /^\(%d 行，%d 毫秒\)$/, /^错误：$/, /^（翻页，从第 %d 行起）$/, /^：(符号链接|不是普通文件)$/, /^未打包的文件\.txt$/];
const known = [...server.matchAll(/^ {2}'((?:[^'\\]|\\.)*)':/gm)].map(([, key]) => key).join('\n');
let sources = [];
try { sources = walk(join(root, '../internal')); } catch { /* only the console is here */ }
for (const file of sources) {
  if (!file.endsWith('.go') || file.endsWith('_test.go') || elsewhere[1].test(file)) continue;
  for (const [, text] of readFileSync(file, 'utf8').replace(/^\s*\/\/.*$/gm, '').matchAll(/"((?:[^"\\\n]|\\.)*)"/g)) {
    if (!han.test(text) || elsewhere.some((e) => e.test(text))) continue;
    // Examples at the end are not part of the text, nor is what was cut short.
    for (const part of text.split(/"?%[a-z]"?/).map((s) => s.replace(/^…|[\x00-\x7f]+$/g, ''))) if (han.test(part) && !known.includes(part)) problems.push(`${file}: not in en.ts: ${text}`);
  }
}

if (problems.length) {
  console.error(problems.join('\n'));
  process.exit(1);
}
