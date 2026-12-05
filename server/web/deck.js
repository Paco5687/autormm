// autormm dashboard — the parts that make it a place rather than a page: the
// fleet map, the live feed, the launcher, and the dock.
//
// Loaded after app.js and fed by it. Nothing here asks the hub for anything:
// every picture is drawn from the poll the cards already made, so the map can
// never disagree with the card beneath it and costs no extra request.
(() => {
  'use strict';

  const $ = id => document.getElementById(id);
  const SVGNS = 'http://www.w3.org/2000/svg';
  const HOVER = window.matchMedia('(hover: hover)').matches;

  function svgEl(tag, attrs, parent) {
    const el = document.createElementNS(SVGNS, tag);
    for (const k in attrs) el.setAttribute(k, attrs[k]);
    if (parent) parent.appendChild(el);
    return el;
  }
  function clipText(s, n) { s = String(s || ''); return s.length > n ? s.slice(0, n - 1) + '…' : s; }
  function hostName(h) { return h.hostname || h.agent_id; }
  function stateOf(h) { return !h.online ? 'off' : (h.alerts || []).length ? 'warn' : 'on'; }
  function checkName(c) { return c.name || c.address || c.url || c.mac || 'device'; }

  // ------------------------------------------------------------------------
  // The fleet map.
  //
  // Agents dial out to the hub and the hub probes the devices, so a star with
  // the hub in the middle is the real topology and not an illustration of one.
  // Hosts sit on the outer orbit, devices and apps on an inner one.
  //
  // Positions are by name, never by state: a host that goes offline must stay
  // where it was, because "the one at the top right went red" is only something
  // you can say if it did not also move.
  //
  // The drawing is persistent. Rebuilding it on every poll would restart every
  // animation three seconds in — the sweep would never get round — so nodes
  // are made once and then only have their attributes changed.
  // ------------------------------------------------------------------------
  const orbitEl = $('orbit');
  const orbit = {
    hosts: [], checks: [], key: '', geo: null,
    nodes: new Map(), devs: new Map(), svg: null, sweep: null, ping: null, tip: null,
    focus: null,
  };

  // Equal steps along the curve, not equal angles: on an ellipse equal angles
  // crowd the two ends and leave the top and bottom sparse, and the ends are
  // exactly where the labels need room.
  function ellipsePoints(rx, ry, n, phase) {
    const S = 720, cum = [0];
    let px = 0, py = -ry, len = 0;
    for (let i = 1; i <= S; i++) {
      const t = -Math.PI / 2 + (i / S) * 2 * Math.PI;
      const x = rx * Math.cos(t), y = ry * Math.sin(t);
      len += Math.hypot(x - px, y - py);
      cum.push(len); px = x; py = y;
    }
    const out = [];
    let j = 0;
    for (let k = 0; k < n; k++) {
      const target = ((k + (phase || 0)) / n) * len;
      while (j < S - 1 && cum[j + 1] < target) j++;
      const f = (target - cum[j]) / ((cum[j + 1] - cum[j]) || 1);
      const t = -Math.PI / 2 + ((j + f) / S) * 2 * Math.PI;
      out.push({ x: rx * Math.cos(t), y: ry * Math.sin(t) });
    }
    return out;
  }
  function perimeter(a, b) { return Math.PI * (3 * (a + b) - Math.sqrt((3 * a + b) * (a + 3 * b))); }

  function sortedHosts(hosts) {
    return [...hosts].sort((a, b) =>
      String(hostName(a)).localeCompare(String(hostName(b))) || String(a.agent_id).localeCompare(String(b.agent_id)));
  }
  function sortedChecks(checks) {
    // Devices first, then apps, each by name: the two kinds form two arcs of
    // the inner orbit rather than being shuffled together.
    return [...checks].sort((a, b) =>
      (a.kind === 'app') - (b.kind === 'app') || String(checkName(a)).localeCompare(String(checkName(b))));
  }

  function geometry() {
    const W = orbitEl.clientWidth, H = orbitEl.clientHeight;
    if (!W || !H) return null;
    const n = orbit.hosts.length, cx = W / 2, cy = H / 2;

    // Names beside the nodes if they fit, and not otherwise: a label that
    // overlaps its neighbour is worse than one you tap to read.
    let padX = Math.min(124, Math.max(70, W * 0.17)), padY = 38;
    let rx = Math.max(50, W / 2 - padX), ry = Math.max(36, H / 2 - padY);
    let labels = n > 0 && n * 86 <= perimeter(rx, ry);
    if (!labels) {
      padX = 26; padY = 22;
      rx = Math.max(50, W / 2 - padX); ry = Math.max(36, H / 2 - padY);
    }
    // A second orbit when one cannot hold them without touching.
    const per = perimeter(rx, ry);
    const two = !labels && n * 30 > per;
    const outer = two ? Math.ceil(n * 0.6) : n;
    const pts = ellipsePoints(rx, ry, outer, 0)
      .concat(two ? ellipsePoints(rx * 0.66, ry * 0.66, n - outer, 0.5) : []);

    const hubR = Math.max(13, Math.min(22, ry * 0.2));
    const dk = two ? 0.36 : 0.46;
    const m = orbit.checks.length;
    const drx = Math.max(hubR + 22, rx * dk), dry = Math.max(hubR + 14, ry * dk);
    const dpts = m ? ellipsePoints(drx, dry, m, 0.5) : [];
    return { W, H, cx, cy, rx, ry, labels, pts, hubR, drx, dry, dpts, two, nodeR: two ? 7 : (labels ? 11 : 9) };
  }

  function orbitKey(g) {
    return [g.W, g.H, g.labels, g.two,
      orbit.hosts.map(h => h.agent_id + ':' + hostName(h)).join(','),
      orbit.checks.map(c => c.id + ':' + (c.kind || '')).join(',')].join('|');
  }

  function buildOrbit(g) {
    orbitEl.textContent = '';
    orbit.nodes.clear(); orbit.devs.clear();

    // The sweep is a circle, rotated, then squashed to the orbit's ellipse —
    // done in HTML so the cone can be a real conic gradient.
    const sw = document.createElement('div');
    sw.className = 'o-sweep';
    const d = g.rx * 2;
    sw.style.cssText = `left:${g.cx - g.rx}px;top:${g.cy - g.rx}px;width:${d}px;height:${d}px;` +
      `transform:scaleY(${(g.ry / g.rx).toFixed(4)})`;
    orbitEl.appendChild(sw);
    orbit.sweep = sw;

    const svg = svgEl('svg', { class: 'orbit-svg', viewBox: `0 0 ${g.W} ${g.H}`, 'aria-hidden': 'false' }, orbitEl);
    orbit.svg = svg;

    const disc = svgEl('g', { transform: `translate(${g.cx},${g.cy})` }, svg);
    svgEl('ellipse', { class: 'o-ring', rx: g.rx, ry: g.ry }, disc);
    if (g.two) svgEl('ellipse', { class: 'o-ring dash', rx: g.rx * 0.66, ry: g.ry * 0.66 }, disc);
    if (g.dpts.length) svgEl('ellipse', { class: 'o-ring dash', rx: g.drx, ry: g.dry }, disc);
    svgEl('line', { class: 'o-axis', x1: -g.rx, y1: 0, x2: g.rx, y2: 0 }, disc);
    svgEl('line', { class: 'o-axis', x1: 0, y1: -g.ry, x2: 0, y2: g.ry }, disc);
    // Ticks round the rim, the way a bearing ring has them.
    for (let i = 0; i < 36; i++) {
      const t = (i / 36) * 2 * Math.PI, long = i % 3 === 0 ? 7 : 3.5;
      const c = Math.cos(t), s = Math.sin(t);
      svgEl('line', {
        class: 'o-tick', x1: g.rx * c, y1: g.ry * s,
        x2: (g.rx + long) * c, y2: (g.ry + long * (g.ry / g.rx)) * s,
      }, disc);
    }

    const links = svgEl('g', {}, svg);
    const devLayer = svgEl('g', {}, svg);
    const nodeLayer = svgEl('g', {}, svg);

    // The hub, drawn last so links run under it.
    const hub = svgEl('g', { transform: `translate(${g.cx},${g.cy})` }, svg);
    orbit.ping = svgEl('circle', { class: 'hub-ping', r: g.hubR }, hub);
    svgEl('circle', { class: 'hub-ring', r: g.hubR + 6 }, hub);
    svgEl('circle', { class: 'hub-body', r: g.hubR }, hub);
    svgEl('circle', { class: 'hub-core', r: Math.max(2.5, g.hubR * 0.22) }, hub);
    const hl = svgEl('text', { class: 'hub-label', y: g.hubR + 16 }, hub);
    hl.textContent = 'HUB';
    const ht = svgEl('title', {}, hub);
    ht.textContent = 'This hub';

    orbit.hosts.forEach((h, i) => {
      const p = g.pts[i];
      if (!p) return;
      const x = g.cx + p.x, y = g.cy + p.y;
      const dist = Math.hypot(p.x, p.y) || 1, ux = p.x / dist, uy = p.y / dist;
      const r = g.nodeR;

      // Two lines per link: a faint one that is always there, and the moving
      // dashes on top of it.
      const lk = svgEl('g', { class: 'o-lk' }, links);
      const ends = {
        x1: x - ux * (r + 3), y1: y - uy * (r + 3),
        x2: g.cx + ux * (g.hubR + 8), y2: g.cy + uy * (g.hubR + 8),
      };
      svgEl('line', { class: 'o-link', ...ends }, lk);
      const flow = svgEl('line', { class: 'o-flow', ...ends }, lk);

      const node = svgEl('g', {
        class: 'o-node', transform: `translate(${x.toFixed(1)},${y.toFixed(1)})`,
        tabindex: '0', role: 'button',
      }, nodeLayer);
      const inner = svgEl('g', { class: 'n-in' }, node);
      svgEl('circle', { class: 'n-hit', r: Math.max(r + 9, 20) }, inner);
      svgEl('circle', { class: 'n-halo', r: r + 2 }, inner);
      svgEl('circle', { class: 'n-bg', r }, inner);
      const arc = svgEl('circle', {
        class: 'n-arc', r, pathLength: '100', transform: 'rotate(-90)', 'stroke-dasharray': '0 100',
      }, inner);
      svgEl('circle', { class: 'n-core', r: Math.max(2.2, r * 0.34) }, inner);

      let name = null, sub = null;
      if (g.labels) {
        // Outward from the hub: beside the node at the ends of the ellipse,
        // above or below it across the top and bottom.
        const side = Math.abs(p.x / g.rx) > 0.52;
        const anchor = side ? (p.x > 0 ? 'start' : 'end') : 'middle';
        const lx = side ? (p.x > 0 ? r + 8 : -(r + 8)) : 0;
        const ly = side ? -2 : (p.y > 0 ? r + 16 : -(r + 19));
        name = svgEl('text', { class: 'n-name', x: lx, y: ly, 'text-anchor': anchor }, node);
        sub = svgEl('text', { class: 'n-sub', x: lx, y: ly + 12, 'text-anchor': anchor }, node);
      }
      const id = h.agent_id;
      // A finger cannot hover, so on a touch screen the first tap is the
      // hover — it says which host this is — and the second one opens it. With
      // a mouse the name is already showing by the time the button goes down.
      let touch = false;
      node.addEventListener('pointerdown', e => { touch = e.pointerType === 'touch'; });
      node.addEventListener('click', e => {
        e.stopPropagation();
        if (touch && orbit.focus !== id) { setFocus(id, true); return; }
        setFocus(null);
        if (typeof openDetail === 'function') openDetail(id);
      });
      node.addEventListener('keydown', e => {
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); openDetail(id); }
      });
      node.addEventListener('pointerenter', e => { if (e.pointerType !== 'touch') setFocus(id, true); });
      node.addEventListener('pointerleave', () => setFocus(null));
      node.addEventListener('focus', () => { if (!touch) setFocus(id, true); });
      node.addEventListener('blur', () => { if (!touch) setFocus(null); });

      orbit.nodes.set(id, { node, lk, flow, arc, name, sub, x, y });
    });

    orbit.checks.forEach((c, i) => {
      const p = g.dpts[i];
      if (!p) return;
      const x = g.cx + p.x, y = g.cy + p.y;
      svgEl('line', { class: 'o-spoke', x1: g.cx, y1: g.cy, x2: x, y2: y }, links);
      const dv = svgEl('g', {
        class: 'o-dev' + (c.kind === 'app' ? ' is-app' : ''),
        transform: `translate(${x.toFixed(1)},${y.toFixed(1)})`, tabindex: '0', role: 'button',
      }, devLayer);
      svgEl('circle', { class: 'n-hit', r: 13 }, dv);
      // A diamond for hardware, a ring for something with a web page.
      if (c.kind === 'app') svgEl('circle', { class: 'd-shape', r: 3.4 }, dv);
      else svgEl('rect', { class: 'd-shape', x: -3.2, y: -3.2, width: 6.4, height: 6.4, transform: 'rotate(45)' }, dv);
      const id = c.id;
      dv.addEventListener('click', e => { e.stopPropagation(); setFocus(null); hideTip(); pointAtCheck(id); });
      dv.addEventListener('keydown', e => {
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pointAtCheck(id); }
      });
      dv.addEventListener('pointerenter', e => { if (e.pointerType !== 'touch') showDevTip(id); });
      dv.addEventListener('pointerleave', hideTip);
      dv.addEventListener('focus', () => showDevTip(id));
      dv.addEventListener('blur', hideTip);
      orbit.devs.set(id, { el: dv, x, y });
    });

    const tip = document.createElement('div');
    tip.className = 'orbit-tip hidden';
    // Pressable only where it was raised by a tap; see the node's click.
    tip.addEventListener('click', e => {
      e.stopPropagation();
      const id = orbit.focus;
      setFocus(null);
      if (id && typeof openDetail === 'function') openDetail(id);
    });
    orbitEl.appendChild(tip);
    orbit.tip = tip;
  }
  // A tap on the empty part of the map puts a raised name away again.
  orbitEl.addEventListener('click', () => setFocus(null));

  // How hard a link is working, as one of four speeds.
  function flowClass(bytes) {
    if (bytes >= 5e6) return 's3';
    if (bytes >= 2e5) return 's2';
    if (bytes >= 2e3) return 's1';
    return '';
  }

  function paintOrbit() {
    if (!orbitEl || $('fleet').classList.contains('no-orbit') || !orbit.hosts.length) return;
    const g = geometry();
    if (!g) return;
    const key = orbitKey(g);
    if (key !== orbit.key) { orbit.key = key; orbit.geo = g; buildOrbit(g); }

    for (const h of orbit.hosts) {
      const n = orbit.nodes.get(h.agent_id);
      if (!n) continue;
      const st = stateOf(h), m = h.metrics;
      const cls = st === 'off' ? ' is-off' : st === 'warn' ? ' is-warn' : '';
      const focused = orbit.focus === h.agent_id ? ' focus' : '';
      n.node.setAttribute('class', 'o-node' + cls + focused);
      n.lk.setAttribute('class', 'o-lk' + cls + focused);
      const cpu = m ? Math.max(0, Math.min(100, m.cpu_percent || 0)) : 0;
      n.arc.setAttribute('stroke-dasharray', `${cpu.toFixed(1)} 100`);
      n.arc.setAttribute('class', 'n-arc' + (cpu >= 85 ? ' hot' : cpu >= 70 ? ' warm' : '') + (cpu < 0.5 ? ' zero' : ''));
      const fc = 'o-flow ' + (m ? flowClass((m.net_recv || 0) + (m.net_sent || 0)) : '');
      // Only when it changes: writing the same class back still restarts the
      // animation in some engines, and that is the stutter this avoids.
      if (n.flow.getAttribute('class') !== fc.trim()) n.flow.setAttribute('class', fc.trim());
      if (n.name) {
        n.name.textContent = clipText(hostName(h), 16);
        n.sub.textContent = st === 'off' ? 'offline'
          : st === 'warn' ? `${(h.alerts || []).length} alert${(h.alerts || []).length > 1 ? 's' : ''}`
          : m ? `cpu ${cpu.toFixed(0)}%` : 'waiting';
      }
      n.node.setAttribute('aria-label',
        `${hostName(h)}, ${st === 'off' ? 'offline' : st === 'warn' ? 'alerting' : 'online'}` +
        (m ? `, CPU ${cpu.toFixed(0)} percent` : '') + '. Open details.');
    }
    for (const c of orbit.checks) {
      const d = orbit.devs.get(c.id);
      if (!d) continue;
      const base = 'o-dev' + (c.kind === 'app' ? ' is-app' : '');
      d.el.setAttribute('class', base + (!c.checked ? ' is-new' : c.up ? '' : ' is-off'));
      d.el.setAttribute('aria-label',
        `${checkName(c)}, ${!c.checked ? 'not checked yet' : c.up ? 'reachable' : 'unreachable'}. Show its card.`);
    }
    $('lgDev').classList.toggle('hidden', orbit.checks.length === 0);
    if (orbit.focus) placeHostTip(orbit.focus);
  }

  // ---- pointing at things ----
  //
  // Hovering a node lights its card and hovering a card lights its node. The
  // two are the same host drawn twice, and saying so is most of what makes the
  // map readable.
  function setFocus(id, withTip) {
    if (orbit.focus === id) return;
    const was = orbit.focus;
    orbit.focus = id;
    for (const k of [was, id]) {
      if (!k) continue;
      const n = orbit.nodes.get(k);
      if (n) { n.node.classList.toggle('focus', k === id); n.lk.classList.toggle('focus', k === id); }
      const card = document.querySelector(`.card[data-agent="${CSS.escape(k)}"]`);
      if (card) card.classList.toggle('focus', k === id);
    }
    if (id && withTip) placeHostTip(id); else hideTip();
  }

  function tipAt(x, y, build) {
    const tip = orbit.tip;
    if (!tip) return;
    tip.textContent = '';
    build(tip);
    tip.classList.remove('hidden');
    // Beside the node, on whichever side has the room, and never off the edge.
    const W = orbitEl.clientWidth, H = orbitEl.clientHeight;
    const tw = tip.offsetWidth, th = tip.offsetHeight;
    let left = x > W / 2 ? x - tw - 18 : x + 18;
    let top = y - th / 2;
    left = Math.max(4, Math.min(W - tw - 4, left));
    top = Math.max(4, Math.min(H - th - 4, top));
    tip.style.left = left + 'px';
    tip.style.top = top + 'px';
  }
  function hideTip() { if (orbit.tip) orbit.tip.classList.add('hidden'); }

  function tipRows(tip, title, state, k, rows) {
    const b = document.createElement('b');
    b.textContent = title;
    const s = document.createElement('span');
    s.className = 'tp-state';
    s.textContent = state;
    tip.style.setProperty('--k', k);
    tip.append(b, s);
    if (rows.length) {
      const dl = document.createElement('dl');
      for (const [key, val] of rows) {
        const dt = document.createElement('dt'); dt.textContent = key;
        const dd = document.createElement('dd'); dd.textContent = val;
        dl.append(dt, dd);
      }
      tip.appendChild(dl);
    }
  }

  function placeHostTip(id) {
    const n = orbit.nodes.get(id), h = orbit.hosts.find(x => x.agent_id === id);
    if (!n || !h) return hideTip();
    const st = stateOf(h), m = h.metrics;
    const rows = [];
    if (m) {
      rows.push(['cpu', m.cpu_percent.toFixed(0) + '%'], ['mem', m.mem_percent.toFixed(0) + '%'],
        ['net', `↓${fmtBytes(m.net_recv)} ↑${fmtBytes(m.net_sent)}`]);
    } else if (!h.online && h.last_seen) {
      rows.push(['seen', fmtAgo(h.last_seen)]);
    }
    for (const a of (h.alerts || []).slice(0, 3)) rows.push(['alert', a]);
    tipAt(n.x, n.y, tip => {
      tipRows(tip, hostName(h),
        st === 'off' ? 'offline' : st === 'warn' ? 'alerting' : 'online',
        st === 'off' ? 'var(--bad)' : st === 'warn' ? 'var(--warn)' : 'var(--ok)', rows);
      tip.classList.toggle('tappable', !HOVER);
      if (!HOVER) {
        const open = document.createElement('span');
        open.className = 'tp-open';
        open.textContent = 'Open ›';
        tip.appendChild(open);
      }
    });
  }

  function showDevTip(id) {
    const d = orbit.devs.get(id), c = orbit.checks.find(x => x.id === id);
    if (!d || !c) return;
    d.el.classList.add('focus');
    if (orbit.tip) orbit.tip.classList.remove('tappable');
    const rows = [];
    if (c.checked && c.up && c.latency_ms) rows.push(['ping', Math.round(c.latency_ms) + ' ms']);
    if (c.address || c.ip) rows.push(['addr', c.ip || c.address]);
    tipAt(d.x, d.y, tip => tipRows(tip, checkName(c),
      (c.kind === 'app' ? 'app · ' : 'device · ') + (!c.checked ? 'not checked yet' : c.up ? 'reachable' : 'unreachable'),
      !c.checked ? 'var(--muted)' : c.up ? 'var(--accent-2)' : 'var(--bad)', rows));
    d.el.addEventListener('pointerleave', () => d.el.classList.remove('focus'), { once: true });
    d.el.addEventListener('blur', () => d.el.classList.remove('focus'), { once: true });
  }

  // A device has no detail sheet of its own; its card is the detail. So the
  // map takes you to the card and lights it long enough to be found.
  function pointAtCheck(id) {
    const card = document.querySelector(`.netcard[data-check="${CSS.escape(id)}"]`);
    if (!card) return;
    card.scrollIntoView({ behavior: 'smooth', block: 'center' });
    card.classList.add('flash');
    setTimeout(() => card.classList.remove('flash'), 2200);
  }

  // Cards to nodes. Delegated, because cards come and go with the poll.
  const gridEl = $('grid');
  if (HOVER) {
    gridEl.addEventListener('pointerover', e => {
      const card = e.target.closest('.card');
      setFocus(card ? card.dataset.agent : null, false);
    });
    gridEl.addEventListener('pointerleave', () => setFocus(null));
    // The light that follows the pointer across a card.
    gridEl.addEventListener('pointermove', e => {
      const card = e.target.closest('.card');
      if (!card) return;
      const r = card.getBoundingClientRect();
      card.style.setProperty('--mx', (e.clientX - r.left) + 'px');
      card.style.setProperty('--my', (e.clientY - r.top) + 'px');
    });
  }

  // Hiding the map is remembered: on a phone it is most of the first screen,
  // and someone who wants the cards first should only have to say so once.
  const ORBIT_KEY = 'autormm_map';
  const fleetEl = $('fleet');
  const orbitToggle = $('orbitToggle');
  function setOrbitShown(shown) {
    fleetEl.classList.toggle('no-orbit', !shown);
    orbitToggle.setAttribute('aria-expanded', shown ? 'true' : 'false');
    orbitToggle.title = shown ? 'Hide the map' : 'Show the map';
    if (shown) { orbit.key = ''; paintOrbit(); }
    // The host grid balances its columns by measuring; the page just changed
    // shape under it.
    if (typeof layoutGrid === 'function') layoutGrid();
  }
  orbitToggle.addEventListener('click', () => {
    const shown = fleetEl.classList.contains('no-orbit');
    try { localStorage.setItem(ORBIT_KEY, shown ? '1' : '0'); } catch (_) {}
    setOrbitShown(shown);
  });
  let stored = null;
  try { stored = localStorage.getItem(ORBIT_KEY); } catch (_) {}
  if (stored === '0') setOrbitShown(false);

  if (window.ResizeObserver) new ResizeObserver(() => paintOrbit()).observe(orbitEl);
  else window.addEventListener('resize', paintOrbit);

  // ------------------------------------------------------------------------
  // The live feed: what changed while this page was open.
  //
  // Worked out from the difference between one poll and the next. The first
  // poll is a baseline and reports nothing — otherwise opening the page would
  // announce every host as having just arrived.
  // ------------------------------------------------------------------------
  const feed = { events: [], prevHosts: null, prevChecks: null, unseen: 0, lastTick: 0 };
  const tickerEl = $('ticker'), feedEl = $('feed'), lineEl = $('tickerLine'), countEl = $('tickerCount');

  function clock(t) {
    const d = new Date(t), p = n => String(n).padStart(2, '0');
    return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
  }
  function pushEvent(level, text, id) {
    feed.events.unshift({ t: Date.now(), level, text, id: id || '' });
    if (feed.events.length > 60) feed.events.pop();
    if (feedEl.classList.contains('hidden')) feed.unseen++;
  }

  function diffHosts(hosts) {
    const now = new Map(hosts.map(h => [h.agent_id, h]));
    const prev = feed.prevHosts;
    feed.prevHosts = new Map(hosts.map(h => [h.agent_id, { online: h.online, alerts: [...(h.alerts || [])], name: hostName(h) }]));
    if (!prev) return false;
    let changed = false;
    for (const [id, h] of now) {
      const was = prev.get(id), name = hostName(h);
      if (!was) { pushEvent('info', `${name} joined the fleet`, id); changed = true; continue; }
      if (was.online && !h.online) { pushEvent('bad', `${name} went offline`, id); changed = true; }
      if (!was.online && h.online) { pushEvent('ok', `${name} is back online`, id); changed = true; }
      // The hub lists "offline" among a host's alerts. Going offline and coming
      // back are already said above, in better words, so that one is left out
      // here rather than reported twice.
      const real = list => new Set((list || []).filter(a => !/^offline$/i.test(a)));
      const before = real(was.alerts), after = real(h.alerts);
      for (const a of after) if (!before.has(a)) { pushEvent('warn', `${name}: ${a}`, id); changed = true; }
      // Only while it is online: a host that drops takes its alerts with it,
      // and "cleared" would be the wrong word for that.
      if (h.online) for (const a of before) if (!after.has(a)) { pushEvent('ok', `${name}: cleared — ${a}`, id); changed = true; }
    }
    for (const [id, was] of prev) {
      if (!now.has(id)) { pushEvent('info', `${was.name} was removed`); changed = true; }
    }
    return changed;
  }

  function diffChecks(checks) {
    const prev = feed.prevChecks;
    feed.prevChecks = new Map(checks.map(c => [c.id, { up: !!c.up, checked: !!c.checked, name: checkName(c) }]));
    if (!prev) return false;
    let changed = false;
    for (const c of checks) {
      const was = prev.get(c.id);
      // A check that has never run has no state to have changed from.
      if (!was || !was.checked || !c.checked) continue;
      if (was.up && !c.up) { pushEvent('bad', `${checkName(c)} stopped answering`); changed = true; }
      if (!was.up && c.up) { pushEvent('ok', `${checkName(c)} is answering again`); changed = true; }
    }
    return changed;
  }

  function renderTicker(flash) {
    const ev = feed.events[0];
    if (ev) {
      lineEl.textContent = `${clock(ev.t)}  ${ev.text}`;
      lineEl.style.color = ev.level === 'bad' ? 'var(--bad)' : ev.level === 'warn' ? 'var(--warn)'
        : ev.level === 'ok' ? 'var(--ok)' : '';
    } else {
      const nh = orbit.hosts.length, nc = orbit.checks.length;
      lineEl.textContent = `watching ${nh} host${nh === 1 ? '' : 's'}` +
        (nc ? ` and ${nc} device${nc === 1 ? '' : 's'}` : '') + ' — nothing has changed';
      lineEl.style.color = '';
    }
    countEl.textContent = feed.unseen > 99 ? '99+' : String(feed.unseen);
    countEl.classList.toggle('hidden', feed.unseen === 0);
    if (flash) {
      lineEl.classList.remove('flash');
      void lineEl.offsetWidth; // restart the animation
      lineEl.classList.add('flash');
    }
    if (!feedEl.classList.contains('hidden')) renderFeed();
  }

  function renderFeed() {
    feedEl.textContent = '';
    if (!feed.events.length) {
      const e = document.createElement('div');
      e.className = 'feed-empty';
      e.textContent = 'Nothing has changed since this page was opened. Hosts going offline, coming back, ' +
        'and alerts starting or clearing will be listed here as they happen.';
      feedEl.appendChild(e);
      return;
    }
    for (const ev of feed.events) {
      const row = document.createElement('div');
      row.className = 'fd ' + ev.level;
      if (ev.id && orbit.hosts.some(h => h.agent_id === ev.id)) {
        row.dataset.id = ev.id;
        row.title = 'Open this host';
      }
      const t = document.createElement('span'); t.className = 'fd-t'; t.textContent = clock(ev.t);
      const m = document.createElement('span'); m.className = 'fd-m'; m.textContent = ev.text;
      row.append(t, m);
      feedEl.appendChild(row);
    }
  }

  tickerEl.addEventListener('click', () => {
    const open = feedEl.classList.toggle('hidden') === false;
    tickerEl.setAttribute('aria-expanded', open ? 'true' : 'false');
    if (open) { feed.unseen = 0; renderFeed(); }
    renderTicker(false);
  });
  feedEl.addEventListener('click', e => {
    const row = e.target.closest('.fd[data-id]');
    if (row && typeof openDetail === 'function') openDetail(row.dataset.id);
  });

  // ------------------------------------------------------------------------
  // The link: is the page still hearing from the hub.
  // ------------------------------------------------------------------------
  const pill = $('linkPill'), linkText = $('linkText'), pollFill = $('pollFill');
  const dot = pill.querySelector('.lp-dot');
  let wasDown = false;

  function link(ok, ms) {
    pill.classList.toggle('live', !!ok);
    pill.classList.toggle('down', !ok);
    orbitEl.classList.toggle('is-down', !ok);
    if (ok) {
      linkText.textContent = 'live · ' + Math.max(1, Math.round(ms || 0)) + ' ms';
      pill.title = 'Hearing from the hub — last answer took ' + Math.round(ms || 0) + ' ms';
      // One pulse per answer, at the hub and in the bar.
      dot.classList.remove('beat'); void dot.offsetWidth; dot.classList.add('beat');
      if (orbit.ping) { orbit.ping.classList.remove('go'); void orbit.ping.getBoundingClientRect(); orbit.ping.classList.add('go'); }
      if (wasDown) { pushEvent('ok', 'connection to the hub restored'); renderTicker(true); }
    } else {
      linkText.textContent = 'no signal';
      pill.title = 'The hub is not answering. Figures on this page are the last ones received.';
      if (!wasDown) { pushEvent('bad', 'lost connection to the hub'); renderTicker(true); }
    }
    wasDown = !ok;
    // Refill toward the next poll.
    pollFill.classList.remove('run'); void pollFill.offsetWidth; pollFill.classList.add('run');
  }

  // ------------------------------------------------------------------------
  // The launcher.
  //
  // Every host and every action in one list. The actions are not reimplemented
  // here: each one presses the button that already does it, so there is one
  // code path per action and this can never drift from the bar.
  // ------------------------------------------------------------------------
  const ACTIONS = [
    { btn: 'enrollBtn', label: 'Add a host', hint: 'Install the agent on a machine and connect it here', icon: 'i-host', group: 'add', kw: 'new enroll install agent machine computer' },
    { btn: 'appAdd', label: 'Add an app', hint: 'Anything you self-host with a web page', icon: 'i-app', group: 'add', kw: 'new service website url' },
    { btn: 'netAdd', label: 'Add a network device', hint: 'A switch, printer or appliance that cannot run an agent', icon: 'i-device', group: 'add', kw: 'new monitor snmp printer switch router ups' },
    { btn: 'fleetBtn', label: 'Fleet actions', hint: 'Patch, reboot or set alerting policy across many hosts', icon: 'i-bolt', kw: 'bulk patch update reboot policy all' },
    { btn: 'scriptsBtn', label: 'Scripts & schedules', hint: 'Write, run and schedule scripts', icon: 'i-script', kw: 'cron run command library' },
    { btn: 'auditBtn', label: 'Activity', hint: 'Who did what, to which host, from where', icon: 'i-clock', kw: 'audit log history sign-ins' },
    { btn: 'topoBtn', label: 'Network map', hint: 'How everything is connected', icon: 'i-map', kw: 'topology switches cables' },
    { btn: 'trafficBtn', label: 'Traffic', hint: 'Which ports are carrying the traffic right now', icon: 'i-pulse', kw: 'bandwidth ports throughput' },
    { btn: 'syslogBtn', label: 'Device logs', hint: 'What the devices are saying — syslog', icon: 'i-log', kw: 'syslog messages' },
    { btn: 'discoverBtn', label: 'Discover devices', hint: 'Find what is answering on the hub\'s networks', icon: 'i-radar', kw: 'scan sweep arp find' },
    { btn: 'updatesBtn', label: 'Updates', hint: 'Update the hub and push updates to hosts', icon: 'i-refresh', kw: 'version upgrade release' },
    { btn: 'acctBtn', label: 'Accounts', hint: 'Add an account or change a password', icon: 'i-user', kw: 'users password login' },
    { btn: 'tokenBtn', label: 'Sign in / out', hint: 'Sign out of this dashboard', icon: 'i-key', kw: 'logout token session' },
  ];

  const pal = $('palette'), palInput = $('palInput'), palList = $('palList');
  const palState = { rows: [], sel: 0, only: '', actionsFirst: false };

  function icon(id) {
    const s = svgEl('svg', { class: 'ic' });
    svgEl('use', { href: '#' + id }, s);
    return s;
  }
  function matches(q, hay) {
    if (!q) return true;
    hay = hay.toLowerCase();
    return q.split(/\s+/).every(t => hay.includes(t));
  }

  function buildRows(q) {
    q = q.trim().toLowerCase();
    const hosts = [], acts = [], things = [];
    if (!palState.only) {
      const rank = h => (!h.online ? 0 : (h.alerts || []).length ? 1 : 2);
      const all = (typeof lastHosts !== 'undefined' && lastHosts) || [];
      for (const h of [...all].sort((a, b) => rank(a) - rank(b) || String(hostName(a)).localeCompare(String(hostName(b))))) {
        if (matches(q, `${hostName(h)} ${h.platform || ''} ${h.os || ''} ${h.tags || ''}`)) hosts.push({ type: 'host', h });
      }
      for (const c of orbit.checks) {
        if (matches(q, `${checkName(c)} ${c.address || ''} ${c.web || ''} ${c.tags || ''}`)) things.push({ type: 'check', c });
      }
    }
    for (const a of ACTIONS) {
      if (palState.only && a.group !== palState.only) continue;
      if (matches(q, `${a.label} ${a.hint} ${a.kw}`)) acts.push({ type: 'action', a });
    }
    const groups = palState.only ? [['', acts]]
      : (palState.actionsFirst && !q)
        ? [['Actions', acts], ['Hosts', hosts], ['Apps & devices', things]]
        : [['Hosts', hosts], ['Actions', acts], ['Apps & devices', things]];
    return groups.filter(([, rows]) => rows.length);
  }

  function renderPalette() {
    const groups = buildRows(palInput.value);
    palList.textContent = '';
    palState.rows = [];
    if (!groups.length) {
      const e = document.createElement('div');
      e.className = 'pal-empty';
      e.textContent = 'Nothing matches “' + palInput.value.trim() + '”.';
      palList.appendChild(e);
      return;
    }
    for (const [title, rows] of groups) {
      if (title) {
        const g = document.createElement('div');
        g.className = 'pal-group';
        g.textContent = title;
        palList.appendChild(g);
      }
      for (const r of rows) {
        const el = r.type === 'host' ? hostRow(r.h) : r.type === 'check' ? checkRow(r.c) : actionRow(r.a);
        el.setAttribute('role', 'option');
        const idx = palState.rows.length;
        el.addEventListener('pointermove', () => { if (palState.sel !== idx) selectRow(idx, false); });
        palState.rows.push(el);
        palList.appendChild(el);
      }
    }
    selectRow(Math.min(palState.sel, palState.rows.length - 1), false);
  }

  function rowShell(tag, iconNode, name, hint) {
    const el = document.createElement(tag);
    el.className = 'pal-row';
    const ic = document.createElement('span'); ic.className = 'pal-ic'; ic.appendChild(iconNode);
    const main = document.createElement('span'); main.className = 'pal-main';
    const n = document.createElement('div'); n.className = 'pal-name'; n.textContent = name;
    const h = document.createElement('div'); h.className = 'pal-hint'; h.textContent = hint;
    main.append(n, h);
    el.append(ic, main);
    return el;
  }

  function hostRow(h) {
    const st = stateOf(h);
    // The platform marks are fixed strings from app.js, not anything a host
    // sent, which is the only reason they may be set as markup.
    const mark = document.createElement('span');
    mark.className = 'osic';
    const svgText = typeof osMark === 'function' ? osMark(h.os) : '';
    if (svgText) mark.innerHTML = svgText;
    const hint = st === 'off' ? `offline · last seen ${fmtAgo(h.last_seen)}`
      : st === 'warn' ? (h.alerts || []).join(' · ')
      : `${h.platform || h.os || ''}${h.metrics ? ` · cpu ${h.metrics.cpu_percent.toFixed(0)}% · mem ${h.metrics.mem_percent.toFixed(0)}%` : ''}`;
    const el = rowShell('div', svgText ? mark : icon('i-host'), hostName(h), hint);
    if (st !== 'on') el.classList.add(st === 'off' ? 'is-off' : 'is-warn');
    el._run = () => { closePalette(); openDetail(h.agent_id); };
    el.addEventListener('click', el._run);

    const acts = document.createElement('span');
    acts.className = 'pal-acts';
    const mk = (label, ic, enabled, why, fn) => {
      const b = document.createElement('button');
      b.className = 'pal-act';
      b.type = 'button';
      b.disabled = !enabled;
      b.title = enabled ? label : why;
      b.setAttribute('aria-label', `${label} — ${hostName(h)}`);
      b.appendChild(icon(ic));
      b.addEventListener('click', e => { e.stopPropagation(); closePalette(); fn(h); });
      return b;
    };
    acts.append(
      mk('Terminal', 'i-terminal', h.online && h.can_exec, 'Shell access is not available on this host', startTerminal),
      mk('Remote desktop', 'i-screen', h.online && h.can_stream, 'Screen streaming is not available on this host', startRemote));
    el.appendChild(acts);
    return el;
  }

  function checkRow(c) {
    const isApp = c.kind === 'app';
    const hint = (isApp ? 'app' : 'device') + ' · ' +
      (!c.checked ? 'not checked yet' : c.up ? 'reachable' : 'unreachable') +
      (c.web ? ' · opens ' + c.web.replace(/^https?:\/\//, '') : '');
    // A real link where there is somewhere to go: an anchor opens a tab and is
    // never mistaken for a popup, which a scripted window.open can be.
    const el = rowShell(c.web ? 'a' : 'div', icon(isApp ? 'i-app' : 'i-device'), checkName(c), hint);
    if (c.checked && !c.up) el.classList.add('is-off');
    if (c.web) {
      el.href = c.web; el.target = '_blank'; el.rel = 'noopener noreferrer';
      el._run = () => { el.click(); };
      el.addEventListener('click', () => setTimeout(closePalette, 0));
    } else {
      el._run = () => { closePalette(); pointAtCheck(c.id); };
      el.addEventListener('click', el._run);
    }
    return el;
  }

  function actionRow(a) {
    const el = rowShell('div', icon(a.icon), a.label, a.hint);
    el._run = () => { closePalette(); const b = $(a.btn); if (b) b.click(); };
    el.addEventListener('click', el._run);
    return el;
  }

  function selectRow(i, scroll) {
    palState.sel = Math.max(0, i);
    palState.rows.forEach((r, k) => {
      r.classList.toggle('sel', k === palState.sel);
      r.setAttribute('aria-selected', k === palState.sel ? 'true' : 'false');
    });
    const cur = palState.rows[palState.sel];
    if (cur && scroll) cur.scrollIntoView({ block: 'nearest' });
  }

  function openPalette(opts) {
    // Nothing to jump to, and nothing the actions could do, before sign-in.
    if (!$('loginModal').classList.contains('hidden')) return;
    opts = opts || {};
    palState.only = opts.only || '';
    palState.actionsFirst = !!opts.actionsFirst;
    palState.sel = 0;
    palState.returnTo = document.activeElement;
    palInput.value = '';
    palInput.placeholder = opts.only === 'add' ? 'What are you adding?' : 'Jump to a host or an action…';
    pal.classList.remove('hidden');
    renderPalette();
    // Not on a touch screen unless it was asked for: focusing the field raises
    // the keyboard, which covers the very list the menu was opened to read.
    if (opts.focus !== false) palInput.focus();
    else palInput.blur();
  }
  function closePalette() {
    if (!paletteOpen()) return;
    // Focus is given back, not left behind. A hidden field that still holds
    // it swallows the next keystroke — including the one that reopens this.
    palInput.blur();
    pal.classList.add('hidden');
    const back = palState.returnTo;
    palState.returnTo = null;
    if (back && back !== document.body && back.isConnected && typeof back.focus === 'function') {
      try { back.focus({ preventScroll: true }); } catch (_) {}
    }
  }
  function paletteOpen() { return !pal.classList.contains('hidden'); }

  palInput.addEventListener('input', () => { palState.sel = 0; renderPalette(); });
  pal.addEventListener('click', e => { if (e.target === pal) closePalette(); });
  $('palClose').addEventListener('click', closePalette);
  $('palBtn').addEventListener('click', () => openPalette());

  // Captured, and ahead of app.js's own Escape handler: Escape with the
  // launcher open should close the launcher, not the host sheet beneath it.
  document.addEventListener('keydown', e => {
    if (paletteOpen()) {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); closePalette(); }
      else if (e.key === 'ArrowDown') { e.preventDefault(); selectRow((palState.sel + 1) % Math.max(1, palState.rows.length), true); }
      else if (e.key === 'ArrowUp') { e.preventDefault(); selectRow((palState.sel - 1 + palState.rows.length) % Math.max(1, palState.rows.length), true); }
      else if (e.key === 'Enter') {
        // A button inside a row keeps its own Enter.
        if (e.target.closest && e.target.closest('.pal-act')) return;
        e.preventDefault();
        const cur = palState.rows[palState.sel];
        if (cur && cur._run) cur._run();
      }
      return;
    }
    const typing = /^(INPUT|TEXTAREA|SELECT)$/.test((e.target.tagName || '')) || e.target.isContentEditable;
    if ((e.key === 'k' || e.key === 'K') && (e.ctrlKey || e.metaKey)) { e.preventDefault(); openPalette(); }
    else if (e.key === '/' && !typing && !e.ctrlKey && !e.metaKey && !e.altKey) { e.preventDefault(); openPalette(); }
  }, true);

  // There is no Escape key on glass.
  if (!HOVER) { $('palClose').textContent = '✕'; $('palClose').setAttribute('aria-label', 'Close'); }

  // The shortcut as this machine spells it.
  if (/Mac|iPhone|iPad/.test(navigator.platform || '')) {
    const k = document.querySelector('#palBtn kbd');
    if (k) k.textContent = '⌘K';
  }

  // ---- the add menu ----
  const addToggle = $('addToggle'), addPop = $('addPop');
  function setAddOpen(open) {
    addPop.classList.toggle('hidden', !open);
    addToggle.setAttribute('aria-expanded', open ? 'true' : 'false');
  }
  addToggle.addEventListener('click', e => { e.stopPropagation(); setAddOpen(addPop.classList.contains('hidden')); });
  addPop.addEventListener('click', () => setAddOpen(false));
  document.addEventListener('click', e => { if (!e.target.closest('#addMenu')) setAddOpen(false); });
  document.addEventListener('keydown', e => { if (e.key === 'Escape') setAddOpen(false); });

  // ---- the dock ----
  $('dock').addEventListener('click', e => {
    const b = e.target.closest('button[data-dock]');
    if (!b) return;
    const press = id => { const t = $(id); if (t) t.click(); };
    switch (b.dataset.dock) {
      case 'add': openPalette({ only: 'add', focus: false }); break;
      case 'fleet': press('fleetBtn'); break;
      case 'scripts': press('scriptsBtn'); break;
      case 'audit': press('auditBtn'); break;
      default: openPalette({ actionsFirst: true, focus: false });
    }
  });

  // ------------------------------------------------------------------------
  // What app.js calls.
  // ------------------------------------------------------------------------
  window.deck = {
    hosts(list) {
      orbit.hosts = sortedHosts(list || []);
      const changed = diffHosts(list || []);
      paintOrbit();
      renderTicker(changed);
      if (paletteOpen() && !palInput.value) {
        // Keep the open list honest without moving the selection under a
        // finger: only the hints change between polls.
        const sel = palState.sel;
        renderPalette();
        selectRow(Math.min(sel, palState.rows.length - 1), false);
      }
    },
    checks(list) {
      orbit.checks = sortedChecks(list || []);
      const changed = diffChecks(list || []);
      paintOrbit();
      if (changed) renderTicker(true);
    },
    link,
    openPalette,
  };

  // app.js may have finished a poll before this script ran.
  if (typeof lastHosts !== 'undefined' && lastHosts && lastHosts.length) window.deck.hosts(lastHosts);
})();
