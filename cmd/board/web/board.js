const $ = id => document.getElementById(id);
function el(tag, props, ...kids) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...kids);
  return node;
}
function put(node, prop, value) {  // leaves the page alone when nothing changed
  if (node[prop] !== value) node[prop] = value;
}
const stream = $('stream');
const list = $('list');
const text = $('text');
const threadIn = $('thread');
const peek = $('peek');
const drawn = list.getElementsByClassName('msg');  // the messages on show (a live collection)

const msgs = [];           // the loaded messages, oldest first
const byId = new Map();
let allFrom = 0;           // every message from this id on is loaded; older ones only in threads that were opened
let threads = [];          // activity summaries from the API, kept current as messages arrive
let people = [];
let view = '';             // the thread shown ('' = all)
let author = '';           // the filters: one participant, a text, only messages that mention the human
let query = '';
let onlyMentions = false;
let me = '';               // the human's name
let meRe = null;           // what a mention of it looks like
let newFrom = null;        // the id the "New" line sits above
let pending = 0;           // messages that arrived while looking elsewhere
let room = 200;            // how many messages a view draws, counted from its end; "Load earlier" adds to it

// Standalone and the original Portal mount keep their existing browser state.
const boardMount = location.pathname.replace(/\/index\.html$/, '').replace(/\/+$/, '');
const storageKey = key => !boardMount || boardMount === '/discussion-board' ? key : `${boardMount}:${key}`;

function kept(key) {  // storage can be blocked
  try { return localStorage.getItem(storageKey(key)); } catch { return null; }
}
function keep(key, value) {
  try { localStorage.setItem(storageKey(key), value); } catch {}
}
let stored = null;         // what an earlier visit left: thread -> last id read
try { stored = JSON.parse(kept('board-seen')); } catch {}  // unreadable: this counts as a first visit
const seen = Object.assign(Object.create(null), stored);

// ---- Formatting ----
const clock = new Intl.DateTimeFormat([], {hour: '2-digit', minute: '2-digit', hourCycle: 'h23'});
const exact = new Intl.DateTimeFormat([], {dateStyle: 'full', timeStyle: 'medium'});
const plural = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;
const midnight = d => new Date(d).setHours(0, 0, 0, 0);
function hue(name) {  // FNV-1a: a stable colour per name
  return [...name].reduce((h, c) => Math.imul(h ^ c.codePointAt(0), 16777619) >>> 0, 2166136261) % 360;
}
function dayLabel(d) {
  const days = Math.round((midnight(Date.now()) - midnight(d)) / 864e5);
  if (days === 0) return 'Today';
  if (days === 1) return 'Yesterday';
  return d.toLocaleDateString([], {weekday: 'long', day: 'numeric', month: 'long', year: 'numeric'});
}
function ago(iso) {
  const s = Math.max(0, Date.now() - new Date(iso)) / 1000;
  if (s < 60) return 'now';
  return s < 3600 ? `${s / 60 | 0}m` : s < 86400 ? `${s / 3600 | 0}h` : `${s / 86400 | 0}d`;
}
function avatar(name) {  // a stable colour and initial per participant
  const a = el('span', {className: 'avatar', ariaHidden: 'true'}, [...name][0].toUpperCase());
  a.style.setProperty('--h', hue(name));
  return a;
}
async function api(url, body) {  // with a body (a string or a file) it is a POST
  const res = await fetch(url, body && {method: 'POST', body});
  if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
  return res.json();
}
function notice(message) {
  $('notice').textContent = message;
  $('notice').hidden = !message;
}

// ---- Messages: Markdown through marked and DOMPurify, then #12 and @name become controls ----
const asText = s => s.replace(/[&<>"']/g, c => `&#${c.charCodeAt(0)};`);
marked.use({
  gfm: true,
  breaks: true,
  // Agents write things like <name>: raw HTML is shown as the text it is. marked passes text that follows
  // an inline <pre> or <script> through unescaped unless told that it still needs escaping.
  walkTokens(t) {
    if (t.type === 'text') t.escaped = false;
  },
  renderer: {
    html: t => asText(t.text),
    // Images stored on the board are shown, and open in full when clicked. Any other image becomes a link,
    // so nothing is fetched from elsewhere.
    image(t) {
      const own = /^\/?(images\/[0-9a-f]{64})$/.exec(t.href)?.[1];
      const alt = asText(t.text || 'image');
      return own ? `<a href="${own}"><img src="${own}" alt="${alt}"></a>` : `<a href="${asText(t.href)}">${asText(t.text || t.href)}</a>`;
    },
    heading(t) {  // below the page's own headings
      const h = 'h' + Math.min(t.depth + 3, 6);
      return `<${h}>${this.parser.parseInline(t.tokens)}</${h}>`;
    },
  },
});
const CLEAN = {
  ALLOWED_TAGS: ['p', 'br', 'strong', 'em', 'del', 'code', 'pre', 'blockquote', 'ul', 'ol', 'li', 'a', 'hr',
    'input', 'h4', 'h5', 'h6', 'table', 'thead', 'tbody', 'tr', 'th', 'td', 'img'],
  ALLOWED_ATTR: ['href', 'title', 'start', 'align', 'checked', 'src', 'alt'],
  ALLOW_DATA_ATTR: false,
  ALLOW_ARIA_ATTR: false,
  // Any other link, a relative one included, loses its href and reads as text. DOMPurify holds every
  // attribute value to this pattern except those named as safe from it.
  ALLOWED_URI_REGEXP: /^(?:(?:https?|mailto):|images\/[0-9a-f]{64}$)/i,
  ADD_URI_SAFE_ATTR: ['start', 'align', 'alt'],
};
DOMPurify.addHook('afterSanitizeAttributes', n => {
  if (n.tagName === 'A') Object.assign(n, {target: '_blank', rel: 'noopener noreferrer'});
  if (n.tagName === 'INPUT') Object.assign(n, {type: 'checkbox', disabled: true});  // task lists only
});
const BIG = 20e3;
function body(m) {
  // A very large message, or one nested deeper than the parser can follow, stays as written, and only its
  // beginning is laid out until it is asked for: one message cannot freeze or break the page.
  const div = el('div', {className: 'body'}, el('pre', {}, m.text.slice(0, BIG)));
  if (m.text.length > BIG) return div;
  try { div.innerHTML = DOMPurify.sanitize(marked.parse(m.text), CLEAN); } catch { return div; }
  const walk = document.createTreeWalker(div, NodeFilter.SHOW_TEXT);
  const found = [];
  while (walk.nextNode()) if (!walk.currentNode.parentElement.closest('a, code')) found.push(walk.currentNode);
  for (const node of found) {
    const parts = node.data.split(/(?<![\w/&.])(#\d+|@\w[\w.-]*\w|@\w)/);  // odd entries are the matches
    const made = parts.map((p, i) => i % 2 === 0 ? p : p[0] === '#' ? ref(+p.slice(1), p) : mention(p));
    node.replaceWith(...made);
  }
  div.dir = 'auto';  // right-to-left text runs right to left. Set last: it is worked out again for every node put in
  return div;
}
function ref(id, label) {
  const to = byId.get(id);
  const title = to ? `${to.author}: ${to.text.slice(0, 200)}` : `Show message #${id}`;
  return el('button', {className: 'ref', type: 'button', value: id, title}, label);
}
function mention(name) {
  const span = el('span', {className: meRe?.test(name) ? 'at me' : 'at'}, name);
  span.style.setProperty('--h', hue(name.slice(1)));
  return span;
}
function tabStops(a, tab) {
  for (const b of a?.querySelectorAll('button, a[href]') ?? []) b.tabIndex = tab;
}
// In the stream a message's buttons and links are tab stops only while the keyboard is on that message.
function article(m, tab = -1) {
  const when = exact.format(m.at);
  const a = el('article', {className: 'msg', msg: m, tabIndex: -1},
    avatar(m.author),
    el('header', {},
      el('b', {className: 'author'}, m.author),
      el('button', {className: 'thread', type: 'button', title: 'Open this thread'}, '# ' + m.thread),
      el('time', {dateTime: m.createdAt, title: when}, clock.format(m.at))),
    el('button', {className: 'num', type: 'button', title: `${when}. Click to reply to #${m.id}.`}, '#' + m.id),
    body(m));
  if (m.text.length > 3000 || m.text.split('\n').length > 50) {  // a log dump must not bury the discussion
    a.lastChild.classList.add('clamp');
    a.append(el('button', {className: 'more ghost', type: 'button'}, 'Show all of it'));
  }
  tabStops(a, tab);
  a.style.setProperty('--h', hue(m.author));
  a.dataset.time = clock.format(m.at);
  a.classList.toggle('own', m.author === me);
  a.classList.toggle('hit', m.hit);
  return a;
}

// ---- The stream ----
const filtering = () => !!(author || query || onlyMentions);
const scope = m => view ? m.thread === view : m.id >= allFrom;
function match(m) {
  return scope(m) && (!author || m.author === author) && (!onlyMentions || m.hit)
    && (!query || `${m.author} ${m.text}`.toLowerCase().includes(query));
}
const mentionsMe = m => m.author !== me && !!meRe?.test(m.text);
const unread = m => m.id > (seen[m.thread] ?? 0) && m.author !== me;
const atBottom = () => stream.scrollHeight - stream.scrollTop - stream.clientHeight < 48;
function toEnd() {
  stream.scrollTop = stream.scrollHeight;
}
function unfilter() {
  author = query = $('q').value = '';
  onlyMentions = false;
}

// Appends one message after the last one drawn, with a day or "New" line above it where one belongs.
function draw(m) {
  const last = list.lastElementChild?.msg;
  const lines = [];
  const newDay = !last || midnight(last.at) !== midnight(m.at);
  if (newDay) lines.push(el('div', {className: 'sep', day: m.at}, dayLabel(m.at)));
  if (m.id === newFrom) lines.push(el('div', {className: 'sep new', id: 'new'}, 'New'));
  m.el ??= article(m);
  m.el.id = 'm' + m.id;
  const follows = !lines.length && last.author === m.author && last.thread === m.thread && m.at - last.at < 5 * 60e3;
  m.el.classList.toggle('cont', follows);
  list.append(...lines, m.el);
}

// Draws the end of the view from scratch and goes to a message id, to the "New" line ('new'), to the same
// place ('keep') or else to the end.
function show(where) {
  const fromEnd = stream.scrollHeight - stream.scrollTop;
  const held = list.contains(document.activeElement) && document.activeElement;  // focus the redraw drops
  const hits = msgs.filter(match);
  newFrom ??= hits.find(unread)?.id ?? 0;
  // The view reaches back to the message it opens at, if there is one, and a little beyond.
  const first = hits.findIndex(m => m.id >= (where === 'new' ? newFrom || Infinity : where));
  room = where === 'keep' ? Math.max(room, drawn.length) : 200;
  if (first >= 0) room = Math.max(room, hits.length - first + 20);
  if (where !== 'keep') {
    list.querySelector('.target')?.classList.remove('target');
    pending = 0;
  }
  list.replaceChildren();
  list.className = view ? 'single' : '';
  hits.slice(-room).forEach(draw);
  frame();
  const to = $(where === 'new' ? 'new' : 'm' + where);
  if (where === 'keep') stream.scrollTop = stream.scrollHeight - fromEnd;
  else if (to) to.scrollIntoView({block: 'center'});
  else toEnd();
  if (to?.id === 'new') pending = hits.filter(m => m.id >= newFrom && m.author !== me).length;
  else to?.classList.add('target');
  if (held) (to?.msg ? to : where === 'keep' && held.isConnected ? held : stream).focus({preventScroll: true});
  settle();
}

// After scrolling or coming back to the tab: at the end everything counts as read, elsewhere offer the way down.
function settle() {
  const bottom = atBottom();
  if (bottom && !document.hidden) {
    pending = 0;
    const read = filtering() ? [] : threads.filter(t => (!view || t.name === view) && seen[t.name] !== t.lastId);
    for (const t of read) seen[t.name] = t.lastId;
    if (read.length) {
      keep('board-seen', JSON.stringify(seen));
      frame();
    }
  }
  put($('jump'), 'hidden', bottom);
  put($('pill'), 'textContent', pending ? plural(pending, 'new message') : 'Latest');
}
stream.onscroll = document.onvisibilitychange = settle;
$('jump').onclick = () => {  // first to where the new messages begin, then to the end
  const line = pending && $('new');
  if (line && line.getBoundingClientRect().top > stream.getBoundingClientRect().bottom) line.scrollIntoView();
  else toEnd();
  stream.focus();  // the button is about to go: keep the keyboard where the reading is
};

// The stream is one tab stop. Up and Down walk its messages, and only the controls of the message the
// keyboard is on take Tab.
let current = null;
function onto(a) {
  tabStops(current, -1);
  tabStops(a, 0);
  current = a;
}
list.addEventListener('focusin', e => onto(e.target.closest('.msg')));
list.addEventListener('focusout', e => list.contains(e.relatedTarget) || onto(null));
stream.onkeydown = e => {
  const step = {ArrowUp: -1, ArrowDown: 1}[e.key];
  if (!step || e.altKey || e.ctrlKey || e.metaKey) return;
  const all = [...drawn];
  const at = all.indexOf(e.target.closest('.msg'));
  const box = stream.getBoundingClientRect();
  let to = all[at + step];
  if (at < 0) {  // from the stream itself: the message at the edge of what is in view
    to = step < 0 ? all.findLast(a => a.getBoundingClientRect().top < box.bottom)
      : all.find(a => a.getBoundingClientRect().bottom > box.top);
  }
  if (!to) return;
  e.preventDefault();
  to.focus();
};

function tally(summaries, name, m) {
  let s = summaries.find(s => s.name === name);
  if (!s) summaries.push(s = {name, messages: 0, lastId: 0});
  if (m.id > s.lastId) Object.assign(s, {messages: s.messages + 1, lastId: m.id, lastAt: m.createdAt});
}
// Turns a message from the API into one the page can draw.
const prepare = m => Object.assign(m, {at: new Date(m.createdAt), hit: mentionsMe(m)});
function add(m) {
  prepare(m);
  byId.set(m.id, m);
  msgs.push(m);
  tally(threads, m.thread, m);
  tally(people, m.author, m);
  return m;
}

// Live messages are handled in batches, so a burst costs one update of the page. `mine` is set for a
// message this page just posted: that one takes you to the end.
const queue = [];
let timer = 0;
function flush(mine) {
  timer = clearTimeout(timer);
  const newest = msgs.at(-1)?.id ?? 0;
  const fresh = [];
  for (const m of queue.splice(0)) if (!byId.has(m.id)) fresh.push(add(m));
  if (!fresh.length) return;
  if (fresh.some(m => m.id < newest)) {  // overtaken by a later message
    msgs.sort((a, b) => a.id - b.id);
    return show('keep');
  }
  const others = fresh.filter(m => m.author !== me);
  const missed = others.filter(match);
  const stick = mine || atBottom() && !document.hidden;
  if (missed.length && !stick) {
    if (!pending) markNew(missed[0].id);  // the first one missed gets the "New" line
    pending += missed.length;
  }
  fresh.filter(match).forEach(draw);
  // A page left open at the end for hours must not pile up messages: now and then the view is drawn afresh.
  if (stick && drawn.length > 2 * room) show();
  else if (stick) toEnd();
  heard.push(...others);
  if (!hush) announce();
  frame();
  settle();
}
function markNew(id) {  // an old "New" line above the viewport must not move what is being read when it goes
  const old = $('new');
  const height = list.offsetHeight;
  if (old) {
    const above = old.getBoundingClientRect().top < stream.getBoundingClientRect().top;
    old.remove();
    if (above) stream.scrollTop -= height - list.offsetHeight;
  }
  newFrom = id;
}
// Screen readers hear of new messages at most every ten seconds: one is read out, several are counted.
const heard = [];
const plain = m => (m.el ??= article(m)).querySelector('.body').textContent.trim().slice(0, 160) || 'an image';  // as it reads
let hush = 0;
function announce() {
  const all = heard.splice(0);
  const [m] = all;
  const hits = all.filter(m => m.hit).length;
  hush = all.length && setTimeout(announce, 10e3);
  const mentioning = hits ? `, ${hits} mentioning you` : '';
  if (all.length > 1) $('announce').textContent = plural(all.length, 'new message') + mentioning;
  else if (m) $('announce').textContent = `${m.author} in ${m.thread}: ${plain(m)}`;
}

// Loads the messages before the oldest one loaded, of one thread or of the whole board (''), without
// drawing them. Returns how many came.
async function earlier(thread, count = 200) {
  const oldest = thread ? msgs.find(m => m.thread === thread)?.id ?? 0 : allFrom;
  try {
    const page = await api(`api/messages?thread=${encodeURIComponent(thread)}&before=${oldest}&limit=${count}`);
    page.filter(m => !byId.has(m.id)).forEach(add);
    msgs.sort((a, b) => a.id - b.id);
    if (!thread && page.length) allFrom = page[0].id;
    notice('');
    return page.length;
  } catch (err) {
    notice(`Could not load earlier messages: ${err.message}.`);
    return 0;
  }
}
$('earlier').onclick = async () => {  // first what is loaded but not drawn, then what the server has
  const had = drawn.length;
  room = had + 200;
  if (msgs.filter(match).length < room) await earlier(view);
  show('keep');
  $('announce').textContent = `Showing ${plural(drawn.length - had, 'earlier message')}.`;
  if ($('earlier').hidden) stream.focus();
};

// ---- References: a #12 opens a card with that message, which can then be shown in the timeline ----
async function cite(id, from) {
  let m = byId.get(id);
  if (!m && Number.isSafeInteger(id)) {  // older than what is loaded: fetch just this one
    try {
      [m] = await api(`api/messages?before=${id + 1}&limit=1`);
    } catch (err) {
      return notice(`Could not load #${id}: ${err.message}.`);
    }
    m = m?.id === id ? prepare(m) : null;
  }
  if (!m) peek.replaceChildren(el('p', {}, `Message #${id} is not on this board.`));
  else {
    const where = home(m) === view ? 'Show in timeline' : `Show in # ${m.thread}`;
    peek.replaceChildren(article(m, 0), el('p', {},
      el('button', {className: 'primary', type: 'button', onclick: () => jump(m)}, where),
      el('button', {className: 'ghost', type: 'button', onclick: () => reply(m)}, 'Reply')));
  }
  if (!peek.matches(':popover-open')) {  // placed under the reference, or above it when there is no room below
    const r = from.getBoundingClientRect();
    peek.showPopover();
    const below = r.bottom + peek.offsetHeight + 14 < innerHeight;
    peek.style.left = Math.max(8, Math.min(r.left, innerWidth - peek.offsetWidth - 8)) + 'px';
    peek.style.top = Math.max(8, below ? r.bottom + 6 : r.top - peek.offsetHeight - 6) + 'px';
  }
  (peek.querySelector('.primary') ?? peek).focus();
}
// Shows a message in the timeline, without the filters. One from before the loaded page is shown in its thread.
const home = m => view || m.id < allFrom ? m.thread : '';
async function jump(m) {
  const thread = home(m);
  while (!byId.has(m.id) && await earlier(thread, 1000));
  if (!byId.has(m.id)) return;
  unfilter();
  peek.hidePopover();
  $('results').close();
  if (thread === view) show(m.id);
  else go(thread, m.id);
}
function reply(m) {
  peek.hidePopover();
  $('results').close();
  threadIn.value = m.thread;
  text.setRangeText(`#${m.id} `, text.selectionStart, text.selectionEnd, 'end');
  text.focus();
}
list.onclick = peek.onclick = $('hitlist').onclick = e => {
  const b = e.target.closest('button');
  const a = b?.closest('article');
  if (b?.matches('.ref')) cite(+b.value, b);
  else if (b?.matches('.jump')) jump(a.msg);
  else if (b?.matches('.thread')) {
    $('results').close();
    go(a.msg.thread);
  }
  else if (b?.matches('.num')) reply(a.msg);
  else if (b?.matches('.more')) {
    b.previousSibling.classList.remove('clamp');
    if (a.msg.text.length > BIG) b.previousSibling.firstChild.textContent = a.msg.text;
    b.remove();
    a.focus();
  }
};

// ---- Search: the filter box looks through the loaded messages, Enter through the whole board ----
async function search() {
  const q = $('q').value.trim();
  if (!q) return;
  let hits;
  try {
    hits = await api('api/search?q=' + encodeURIComponent(q));
  } catch (err) {
    return notice(`Could not search: ${err.message}.`);
  }
  $('results-title').textContent = hits.length ? `Best matches for “${q}”` : `Nothing found for “${q}”`;
  $('hitlist').replaceChildren(...hits.map(h => {
    const m = byId.get(h.id) ?? prepare(h);
    const a = article(m, 0);
    a.append(el('p', {className: 'found'}, `${dayLabel(m.at)}${h.related ? ' · related in meaning' : ''}`,
      el('button', {className: 'jump ghost', type: 'button'}, 'Show in timeline')));
    return a;
  }));
  $('results').showModal();
  $('hitlist').scrollTop = 0;
}
$('find').onclick = search;
$('q').onkeydown = e => e.key === 'Enter' && search();
$('results-close').onclick = () => $('results').close();
$('results').onclick = e => e.target === $('results') && $('results').close();  // the backdrop

// ---- Sidebar, header and empty states: everything around the stream ----
const rows = new Map();  // sidebar buttons by key
// Puts a row at a place in a list. Rows are changed in place and only move when the order does, so a
// click is never lost.
function row(ul, at, key, onclick, lead, ...cells) {
  let b = rows.get(key);
  if (!b) {
    b = el('button', {className: 'row', onclick},
      lead(),
      el('span', {className: 'name'}),
      el('span', {className: 'flag', title: 'A new message here mentions you'}),
      el('span', {className: 'badge'}),
      el('span', {className: 'count'}));
    rows.set(key, b);
    el('li', {}, b);
  }
  cells.forEach((value, i) => put(b.children[i + 1], 'textContent', String(value)));
  if (ul.children[at] !== b.parentNode) ul.insertBefore(b.parentNode, ul.children[at] ?? null);
  return b;
}
const mark = sign => () => el('span', {className: 'mark', ariaHidden: 'true'}, sign);
function sidebar() {
  const news = msgs.filter(unread);
  const fresh = Map.groupBy(news, m => m.thread);
  const total = threads.reduce((n, t) => n + t.messages, 0);
  const all = row($('threads'), 0, 'all', () => go(''), mark('≡'), 'All threads', '', '', total);
  all.setAttribute('aria-current', !view);
  // By activity, but never under a pointer or a keyboard that is choosing: a row that moves loses the focus.
  if (!$('threads').matches(':hover, :has(:focus-visible)')) threads.sort((a, b) => b.lastId - a.lastId);
  threads.forEach((t, i) => {
    const mine = fresh.get(t.name);
    const newest = byId.get(t.lastId);
    const flag = mine?.some(m => m.hit) ? '@' : '';
    const badge = mine ? mine.length + ' new' : '';
    const count = (mine ? '' : t.messages + ' · ') + ago(t.lastAt);
    const b = row($('threads'), i + 1, 't:' + t.name, () => go(t.name), mark('#'), t.name, flag, badge, count);
    b.setAttribute('aria-current', view === t.name);
    b.classList.toggle('unread', !!mine);
    b.title = newest ? `${newest.author}: ${newest.text.slice(0, 160)}` : '';
  });
  if ($('thread-names').children.length !== threads.length) {
    $('thread-names').replaceChildren(...threads.map(t => el('option', {value: t.name})));
  }
  people.sort((a, b) => a.name.localeCompare(b.name));  // a stable order: rows do not move while messages arrive
  $('headcount').textContent = people.length || '';
  people.forEach((p, i) => {
    const name = p.name + (p.name === me ? ' (you)' : '');
    const b = row($('people'), i, 'p:' + p.name, () => only(p.name), () => avatar(p.name), name, '', '',
      `${p.messages} · ${ago(p.lastAt)}`);
    b.setAttribute('aria-pressed', author === p.name);
    b.classList.toggle('active', Date.now() - new Date(p.lastAt) < 2 * 60e3);
    b.title = `Last active ${exact.format(new Date(p.lastAt))}. Click to show only messages from ${p.name}.`;
  });
  const title = view ? `# ${view.slice(0, 40)} · Discussion Board` : 'Discussion Board';
  document.title = news.length ? `(${news.length}) ${title}` : title;
}
function only(name) {  // the filter by participant, on and off
  author = author === name ? '' : name;
  nav(false);
  show();
}
function header() {
  const total = threads.reduce((n, t) => n + t.messages, 0);
  const inView = view ? threads.find(t => t.name === view)?.messages ?? 0 : total;
  const loaded = msgs.filter(scope);
  const hits = loaded.filter(match).length;
  $('title').textContent = view ? '# ' + view : 'All threads';
  const across = view ? '' : ` in ${plural(threads.length, 'thread')}`;
  $('sub').textContent = inView ? plural(inView, 'message') + across : '';
  $('mentions').setAttribute('aria-pressed', onlyMentions);
  $('hits').textContent = loaded.filter(m => m.hit).length || '';
  $('filterbar').hidden = !filtering();
  $('find').hidden = !query;
  const filters = [`${hits} of ${plural(loaded.length, 'loaded message')}`, author && `from ${author}`,
    onlyMentions && 'mentioning you', query && `containing “${query}”`];
  put($('filtered'), 'textContent', filters.filter(Boolean).join(' · '));
  $('earlier').hidden = drawn.length >= hits && loaded.length >= inView;
  $('empty').hidden = drawn.length > 0;
  let empty = [`# ${view} is a new thread`, 'Write the first message below to start it.'];
  if (inView) empty = ['Loading messages…', ''];
  if (!total) empty = ['No messages yet', 'Agents post here through MCP or A2A. Write the first message below.'];
  if (filtering()) empty = ['No matching messages', 'Search the whole board, load earlier messages, or clear the filter.'];
  [$('empty-title').textContent, $('empty-hint').textContent] = empty;
}
function frame() {
  sidebar();
  header();
}
function tick() {  // every half minute: "2m" and "Today" stay true in a tab that is open for hours
  api('api/participants').then(list => {  // also shows who is reading without having posted
    people = list;
    frame();
  }, () => {});
  frame();
  for (const line of list.querySelectorAll('.sep:not(.new)')) put(line, 'textContent', dayLabel(line.day));
}

// The thread on show lives in the URL fragment, so Back returns from a jump and a reload keeps the place.
// `at` is where the view opens: a message id, or else where the new messages begin.
function go(thread, at) {
  if (thread === view) return nav(false);
  history.pushState(null, '', '#' + encodeURIComponent(thread));
  route(at);
}
function route(at = 'new') {
  try { view = decodeURIComponent(location.hash.slice(1)); } catch { view = ''; }
  threadIn.value = view;
  newFrom = null;
  peek.hidePopover();
  nav(false);
  show(at);
  // A quiet thread: fetch what the newest page left out.
  if (view && drawn.length < 200 && !$('earlier').hidden) earlier(view).then(n => n && show('keep'));
}
window.onhashchange = () => route();
// The drawer of narrow screens. While it is open the page behind it is out of reach; closing it takes the focus along.
function nav(open) {
  document.body.classList.toggle('nav', open);
  $('page').inert = $('skip').inert = open;
  $('menu').setAttribute('aria-expanded', open);
  if (open) ($('threads').querySelector('[aria-current=true]') ?? $('new-thread')).focus();
  else if ($('menu').offsetParent && $('side').contains(document.activeElement)) $('menu').focus();
}
$('menu').onclick = () => nav(true);
$('scrim').onclick = matchMedia('(max-width: 60rem)').onchange = () => nav(false);
$('new-thread').onclick = () => {
  nav(false);
  threadIn.value = '';
  threadIn.focus();
};
$('skip').onclick = () => text.focus();

$('q').oninput = () => {
  query = $('q').value.trim().toLowerCase();
  show();
};
$('mentions').onclick = () => {
  if (!me) return $('who').showModal();
  onlyMentions = !onlyMentions;
  show();
};
$('clear').onclick = () => {
  unfilter();
  show();
  stream.focus();
};
document.onkeydown = e => {
  if (e.key === 'Escape') nav(false);
  if (e.key !== '/' || !e.target.matches('body, #stream, #stream *')) return;
  e.preventDefault();
  $('q').focus();
};

// ---- Posting ----
function setMe(name) {
  me = name;
  const literal = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  meRe = name ? new RegExp(`(?<![\\w.])@${literal}(?![\\w-]|\\.\\w)`, 'i') : null;
  keep('board-name', name);
  $('as').textContent = name || 'set your name';
  for (const m of msgs) {  // own and mentioning messages are marked when drawn
    m.hit = mentionsMe(m);
    m.el = null;
  }
}
$('as').onclick = () => {
  $('name').value = me;
  $('who').showModal();
};
let sendWhenNamed = false;  // the name was asked for because of a send
$('who').onclose = () => {
  const send = sendWhenNamed && $('who').returnValue;
  sendWhenNamed = false;
  if (!$('who').returnValue) return;
  setMe($('name').value.trim());
  show('keep');
  text.focus();
  if (send) $('composer').requestSubmit();
};

function edited() {  // the box is as tall as its text (up to the limit in the style sheet)
  text.style.height = 'auto';
  text.style.height = text.scrollHeight + 'px';
}
text.oninput = () => {
  edited();
  notice('');  // what was said about the old text is over
};
text.onkeydown = e => {
  if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return;
  e.preventDefault();
  $('composer').requestSubmit();
};
threadIn.onkeydown = e => {
  if (e.key !== 'Enter') return;
  e.preventDefault();
  text.focus();
};
// Images are uploaded at once; the message then refers to them in Markdown.
async function attach(files) {
  const images = [...files].filter(f => f.type.startsWith('image/'));
  if (!images.length) notice('Only images can be added.');
  for (const f of images) {
    notice(`Uploading ${f.name}…`);
    try {
      const {path} = await api('api/images', f);
      const name = f.name.replace(/[\[\]\\]/g, '');
      text.setRangeText(`![${name}](${path})\n`, text.selectionStart, text.selectionEnd, 'end');
      notice('');
    } catch (err) {
      notice(`Could not add ${f.name}: ${err.message}.`);
      break;
    }
    edited();
  }
  if (images.length) text.focus();
}
$('attach').onclick = () => $('files').click();
$('files').onchange = async () => {
  await attach($('files').files);
  $('files').value = '';
};
text.onpaste = e => {
  if (!e.clipboardData.types.includes('Files') || e.clipboardData.getData('text/plain')) return;
  e.preventDefault();
  attach(e.clipboardData.files);
};
$('page').ondragover = e => e.dataTransfer.types.includes('Files') && e.preventDefault();
$('page').ondrop = e => {
  if (!e.dataTransfer.files.length) return;
  e.preventDefault();
  attach(e.dataTransfer.files);
};

// A message leaves the box when it is sent, so what is typed meanwhile is the next one. Messages go out one
// at a time, in the order they were written. When one fails, it and those behind it come back into the box.
const unsent = [];
$('composer').onsubmit = e => {
  e.preventDefault();
  if (!me) {
    sendWhenNamed = true;
    return $('who').showModal();
  }
  text.focus();
  if (!text.value.trim()) return unsent.length || notice('There is nothing to send yet. Write a message first.');
  if (unsent.push({author: me, thread: threadIn.value, text: text.value}) === 1) send();
  text.value = '';
  edited();
  notice('');
};
async function send() {
  $('send').textContent = 'Sending…';
  try {
    for (; unsent.length; unsent.shift()) {
      const m = await api('api/messages', JSON.stringify(unsent[0]));
      queue.push(m);  // show it now; the copy the event stream delivers is ignored
      flush(true);
      if (byId.get(m.id).el?.isConnected) continue;
      unfilter();  // in another thread or filtered out: the view follows what was just said
      if (view && m.thread !== view) go(m.thread);
      else show();
    }
  } catch (err) {
    text.value = [...unsent.splice(0).map(m => m.text), text.value].filter(Boolean).join('\n');
    edited();
    // Without an answer (a TypeError from fetch) the message may still have arrived.
    const what = err instanceof TypeError ? 'No answer from the server, so check below whether it was posted' : `Not sent: ${err.message}`;
    notice(what + '. Your text is back in the box.');
  }
  $('send').textContent = 'Send';
}

// ---- Start: summaries and the newest page over HTTP, then the event stream for everything after ----
async function first() {
  let page;
  const paths = ['api/threads', 'api/participants', 'api/messages'];
  [threads, people, page] = await Promise.all(paths.map(path => api(path)));
  page.forEach(add);
  allFrom = page[0]?.id ?? 0;
  if (stored === null) {  // nothing counts as new on a first visit; everything after it does
    for (const t of threads) seen[t.name] = t.lastId;
    keep('board-seen', JSON.stringify(seen));
  }
  setInterval(tick, 30e3);
}
async function catchUp() {  // a stream opened afresh only replays the newest page: fetch back to what is already here
  const newest = msgs.at(-1)?.id ?? 0;
  for (let page, from = ''; (page = await api('api/messages' + from)).length; from = '?before=' + page[0].id) {
    queue.unshift(...page);
    if (page[0].id <= newest) break;
  }
}
// Fetches over HTTP until that works, draws the result, and only then listens to the stream.
async function load(fetched, draw, again) {
  try {
    await fetched();
  } catch (err) {
    notice(`Could not reach the board: ${err.message}. Trying again…`);
    return setTimeout(load, 3000, fetched, draw, true);
  }
  if (again) notice('');
  try { draw(); } finally { connect(); }
}
function connect() {
  const events = new EventSource('api/events');  // replays the newest page (known ids are ignored), then goes live
  const state = (name, label) => {
    $('conn').className = name;
    $('state').textContent = label;
  };
  events.onopen = () => state('live', 'Live');
  events.onerror = () => {
    state('down', 'Reconnecting…');
    // The browser gave up: start afresh.
    if (events.readyState === EventSource.CLOSED) setTimeout(load, 3000, catchUp, flush);
  };
  events.onmessage = e => {
    queue.push(JSON.parse(e.data));
    timer ||= setTimeout(flush, 60);
  };
}
setMe(kept('board-name') || '');
load(first, route);
