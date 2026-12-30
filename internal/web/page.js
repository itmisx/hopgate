// Runs in the pages and workers of web services that share the console's
// address, before their own scripts. Requests carry their service in the query
// parameter _hg, see shared.go. Where the server could not tell from the Referer
// header, this adds the parameter. The server fills in LABEL.
(function run() {
  const root = self, key = '_hg', label = 'LABEL', once = Symbol.for('hopgate');
  if (root[once]) return;
  root[once] = true;
  const doc = root.document;
  const isBlob = root.location.protocol === 'blob:';
  const origin = isBlob ? root.origin : root.location.origin;
  const host = new URL(origin).host;

  // mark leaves alone what is not a request to this address.
  const mark = (url, kind = '') => {
    try {
      const u = new URL(url, doc ? doc.baseURI : isBlob ? origin : root.location.href);
      if (u.host !== host || !/^(https?|wss?):$/.test(u.protocol) || u.pathname.startsWith('/@hopgate/') || u.searchParams.has(key)) return url;
      const base = u.href.slice(0, u.href.length - u.hash.length);
      return base + (u.search ? '&' : base.endsWith('?') ? '' : '?') + key + '=' + label + kind + u.hash;
    } catch {
      return url;
    }
  };
  const isText = (v) => typeof v === 'string' || v instanceof URL;
  const markText = (v) => (isText(v) ? mark(v) : v);

  const wrap = (name, change) => {
    const Original = root[name];
    if (!Original) return;
    const Wrapped = new Proxy(Original, {
      construct: (target, args, self) => {
        if (args.length) args = [change(args[0]), ...args.slice(1)];
        return Reflect.construct(target, args, self === Wrapped ? target : self);
      },
    });
    Original.prototype.constructor = Wrapped;
    root[name] = Wrapped;
  };

  const openRequest = root.XMLHttpRequest && XMLHttpRequest.prototype.open;
  // Workers run this script as well. The server adds it to those it delivers.
  const worker = (url) => {
    if (!isText(url)) return url;
    if (!String(url).startsWith('blob:')) return mark(url, '.w');
    try {
      const x = new XMLHttpRequest();
      openRequest.call(x, 'GET', url, false);
      x.send();
      const blob = URL.createObjectURL(new Blob([`(${run})();\n`, x.responseText], { type: 'text/javascript' }));
      setTimeout(() => URL.revokeObjectURL(blob), 60_000);
      return blob;
    } catch {
      return url;
    }
  };

  wrap('WebSocket', markText);
  wrap('EventSource', markText);
  wrap('Request', markText);
  wrap('Worker', worker);
  wrap('SharedWorker', worker);
  const fetch = root.fetch;
  root.fetch = function (input, ...rest) { return fetch.call(root, markText(input), ...rest); };
  if (openRequest) XMLHttpRequest.prototype.open = function (method, url, ...rest) { return openRequest.call(this, method, mark(url), ...rest); };
  // A Request gets the parameter above, so what is stored under it has to be
  // looked up with the parameter as well. It also keeps services apart, as they
  // share their caches.
  for (const [type, names] of [[root.Cache, ['add', 'put', 'match', 'matchAll', 'delete', 'keys']], [root.CacheStorage, ['match']]]) {
    for (const name of type ? names : []) {
      const original = type.prototype[name];
      type.prototype[name] = function (...args) {
        if (args.length) args[0] = markText(args[0]);
        return original.apply(this, args);
      };
    }
  }
  const addAll = root.Cache?.prototype.addAll;
  if (addAll) Cache.prototype.addAll = function (list) { return addAll.call(this, Array.from(list, markText)); };
  if (!doc) return;

  for (const name of ['pushState', 'replaceState']) {
    const original = history[name];
    history[name] = function (state, title, url) { return original.call(this, state, title, url == null ? url : mark(url)); };
  }
  // The answer to a form has an address without the parameter.
  try {
    if (mark(root.location.href) !== root.location.href) history.replaceState(history.state, '', root.location.href);
  } catch { /* not allowed in a sandbox */ }

  const open = root.open;
  root.open = function (url, ...rest) { return open.call(this ?? root, url ? mark(url) : url, ...rest); };

  const link = (e) => {
    const a = e.composedPath().find((n) => n.tagName === 'A' && n.hasAttribute('href'));
    if (a && (a.relList.contains('noreferrer') || a.referrerPolicy)) {
      const to = mark(a.href);
      if (to !== a.href) a.href = to;
    }
  };
  root.addEventListener('pointerdown', link, true);
  root.addEventListener('click', link, true);

  const form = (f, button) => {
    const by = button?.hasAttribute('formaction') ? button : f;
    const attribute = by === f ? 'action' : 'formaction';
    const method = (button?.getAttribute('formmethod') ?? f.getAttribute('method') ?? 'get').toLowerCase();
    // Others put their fields in place of the query.
    if (method === 'post') by.setAttribute(attribute, mark(by.getAttribute(attribute) || root.location.href));
  };
  root.addEventListener('submit', (e) => form(e.target, e.submitter), true);
  const submit = HTMLFormElement.prototype.submit;
  HTMLFormElement.prototype.submit = function () { form(this); return submit.call(this); };

  // Services see only their own cookies.
  const prefix = key + '.' + label + '.';
  const cookie = Object.getOwnPropertyDescriptor(Document.prototype, 'cookie');
  Object.defineProperty(doc, 'cookie', {
    configurable: true,
    get: () => cookie.get.call(doc).split('; ').filter((c) => c.startsWith(prefix)).map((c) => c.slice(prefix.length)).join('; '),
    set: (v) => cookie.set.call(doc, prefix + String(v).trimStart().replace(/;\s*domain=[^;]*/i, '')),
  });
})();
