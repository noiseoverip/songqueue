(() => {
  'use strict';

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => {
    const out = [...root.querySelectorAll(sel)];
    if (root.matches && root.matches(sel)) out.unshift(root);
    return out;
  };
  const clamp = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
  const fmt = (sec) => {
    sec = Math.max(0, sec || 0);
    const m = Math.floor(sec / 60);
    return `${m}:${(sec - m * 60).toFixed(1).padStart(4, '0')}`;
  };

  // -------------------------------------------------------------------------
  // Toasts

  function toast(msg, kind = 'info') {
    const box = $('#toasts');
    if (!box) return;
    const el = document.createElement('div');
    el.className = `alert alert-${kind} text-sm`;
    el.textContent = msg;
    box.appendChild(el);
  }

  function watchToasts() {
    const box = $('#toasts');
    if (!box) return;
    const expire = (el) => {
      setTimeout(() => el.classList.add('fade'), 4500);
      setTimeout(() => el.remove(), 5000);
    };
    [...box.children].forEach(expire);
    new MutationObserver((muts) => muts.forEach((m) => m.addedNodes.forEach((n) => n.nodeType === 1 && expire(n))))
      .observe(box, { childList: true });
  }

  // -------------------------------------------------------------------------
  // Client side song cache (Cache Storage, entries expire after one week).
  // Songs are immutable per URL so a cached copy never goes stale.

  const CACHE_NAME = 'songqueue-audio-v1';
  const MAX_AGE_MS = 7 * 24 * 3600 * 1000;
  const hasCache = 'caches' in window;

  const SongCache = {
    inflight: new Map(),

    async get(src) {
      if (!hasCache) return null;
      const cache = await caches.open(CACHE_NAME);
      const res = await cache.match(src);
      if (!res) return null;
      const at = Number(res.headers.get('x-cached-at') || 0);
      if (Date.now() - at > MAX_AGE_MS) {
        await cache.delete(src);
        return null;
      }
      return res;
    },

    fetch(src) {
      if (!hasCache) return Promise.resolve(false);
      if (this.inflight.has(src)) return this.inflight.get(src);
      const p = (async () => {
        try {
          const res = await fetch(src, { credentials: 'same-origin' });
          if (!res.ok) throw new Error(`HTTP ${res.status}`);
          const blob = await res.blob();
          const cache = await caches.open(CACHE_NAME);
          await cache.put(src, new Response(blob, {
            headers: { 'content-type': 'audio/mpeg', 'x-cached-at': String(Date.now()) },
          }));
          markCached(src);
          return true;
        } catch (e) {
          console.warn('caching failed', src, e);
          return false;
        } finally {
          this.inflight.delete(src);
        }
      })();
      this.inflight.set(src, p);
      return p;
    },

    async objectURL(src) {
      const res = await this.get(src);
      return res ? URL.createObjectURL(await res.blob()) : null;
    },

    async prune() {
      if (!hasCache) return;
      const cache = await caches.open(CACHE_NAME);
      for (const req of await cache.keys()) {
        const res = await cache.match(req);
        if (!res || Date.now() - Number(res.headers.get('x-cached-at') || 0) > MAX_AGE_MS) {
          await cache.delete(req);
        }
      }
    },
  };

  function markCached(src) {
    $$(`.queue-item[data-src="${CSS.escape(src)}"]`).forEach((r) => r.classList.add('is-cached'));
  }

  async function refreshCached() {
    if (!hasCache) return;
    const srcs = new Set($$('.queue-item').map((r) => r.dataset.src));
    for (const src of srcs) if (await SongCache.get(src)) markCached(src);
  }

  // Download every song of the queue into the cache, one at a time, so the
  // project keeps playing even if the network drops.
  let prefetching = false;
  let prefetchAgain = false;
  async function prefetchAll() {
    if (!hasCache) return;
    if (prefetching) { prefetchAgain = true; return; }
    prefetching = true;
    try {
      do {
        prefetchAgain = false;
        const srcs = [...new Set($$('.queue-item').map((r) => r.dataset.src))];
        for (const src of srcs) {
          if (!(await SongCache.get(src))) await SongCache.fetch(src);
        }
      } while (prefetchAgain);
    } finally {
      prefetching = false;
    }
  }

  // -------------------------------------------------------------------------
  // Player: a single <audio> element routed through a Web Audio gain node so
  // volume can go above 100% and fades are sample accurate.

  function once(el, ev) {
    return new Promise((resolve, reject) => {
      const ok = () => { done(); resolve(); };
      const fail = () => { done(); reject(el.error || new Error('load failed')); };
      const done = () => { el.removeEventListener(ev, ok); el.removeEventListener('error', fail); };
      el.addEventListener(ev, ok);
      el.addEventListener('error', fail);
    });
  }

  function cfgFromRow(row) {
    const d = row.dataset;
    return {
      name: d.name,
      src: d.src,
      start: +d.start || 0,
      end: +d.end || 0,
      easeIn: +d.easeIn || 0,
      easeOut: +d.easeOut || 0,
      volume: (d.volume === undefined ? 100 : +d.volume) / 100,
    };
  }

  // iOS suspends Web Audio when the screen locks, silencing anything routed
  // through it, while a plain <audio> element keeps playing. So on iPhone/iPad
  // the element plays directly: trimming still works, but fades and volume
  // are skipped (iOS ignores audio.volume).
  const IOS = /iPad|iPhone|iPod/.test(navigator.userAgent)
    || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);

  const Player = {
    audio: new Audio(),
    plain: IOS,
    ctx: null,
    gain: null,
    token: 0,
    cur: null, // { entryId, preview, cfg }
    blobURL: null,
    endTimer: null,

    init() {
      const a = this.audio;
      a.preload = 'auto';
      a.addEventListener('playing', () => this.schedule());
      a.addEventListener('waiting', () => this.hold());
      a.addEventListener('timeupdate', () => this.checkEnd());
      // a jump in position invalidates the scheduled gain envelope
      a.addEventListener('seeking', () => this.hold());
      a.addEventListener('seeked', () => { if (!a.paused) this.schedule(); });
      a.addEventListener('ended', () => this.finish());
    },

    graph() {
      if (this.plain) return;
      if (!this.ctx) {
        const AC = window.AudioContext || window.webkitAudioContext;
        this.ctx = new AC();
        const source = this.ctx.createMediaElementSource(this.audio);
        this.gain = this.ctx.createGain();
        this.gain.gain.value = 0;
        source.connect(this.gain).connect(this.ctx.destination);
        // iOS moves the context to 'interrupted'/'suspended' on screen lock,
        // calls or app switches; bring it back as soon as it is allowed to run
        this.ctx.addEventListener('statechange', () => this.wake());
      }
      this.wake();
    },

    wake() {
      if (this.ctx && this.ctx.state !== 'running' && this.ctx.state !== 'closed') {
        this.ctx.resume().catch(() => {});
      }
    },

    // gain at song position t (seconds)
    envelope(t) {
      const c = this.cur.cfg;
      if (t < c.start || t > c.end) return 0;
      let g = c.volume;
      if (c.easeIn > 0) g *= Math.min(1, (t - c.start) / c.easeIn);
      if (c.easeOut > 0) g *= Math.min(1, (c.end - t) / c.easeOut);
      return Math.max(0, g);
    },

    halt() {
      clearTimeout(this.endTimer);
      this.audio.pause();
      if (this.gain) {
        this.gain.gain.cancelScheduledValues(0);
        this.gain.gain.value = 0;
      }
    },

    setSource(url, isBlob) {
      if (this.blobURL) URL.revokeObjectURL(this.blobURL);
      this.blobURL = isBlob ? url : null;
      this.audio.src = url;
    },

    playRow(row, opts = {}) {
      return this.play(cfgFromRow(row), { entryId: row.dataset.entryId, ...opts });
    },

    async play(cfg, { entryId = null, preview = false, from } = {}) {
      const token = ++this.token;
      this.graph(); // must run inside the click handler (autoplay policy)
      this.halt();
      if (!(cfg.end > cfg.start)) cfg.end = Number.MAX_VALUE;
      this.cur = { entryId, preview, cfg };
      renderPlaying();

      const pos = clamp(from ?? cfg.start, cfg.start, cfg.end);
      const blob = await SongCache.objectURL(cfg.src).catch(() => null);
      if (token !== this.token) {
        if (blob) URL.revokeObjectURL(blob);
        return;
      }
      if (!blob) SongCache.fetch(cfg.src); // stream now, cache in background
      const loaded = once(this.audio, 'loadedmetadata');
      this.setSource(blob || cfg.src, !!blob);
      try {
        await loaded;
        if (token !== this.token) return;
        if (cfg.end === Number.MAX_VALUE) cfg.end = this.audio.duration;
        this.audio.currentTime = pos;
        await this.audio.play();
      } catch (e) {
        if (token !== this.token) return;
        console.error(e);
        toast(`Cannot play “${cfg.name || 'song'}”: ${e.message || e}`, 'error');
        this.stop(false);
        return;
      }
      if ('mediaSession' in navigator) {
        navigator.mediaSession.metadata = new MediaMetadata({ title: cfg.name || 'SongQueue' });
      }
      if (!preview) {
        const next = nextRow(entryId);
        if (next) SongCache.fetch(next.dataset.src);
      }
    },

    // (re)schedule the gain envelope from the current position to the end
    schedule() {
      if (!this.cur) return;
      const c = this.cur.cfg;
      const pos = this.audio.currentTime;
      const remaining = c.end - pos;
      if (this.ctx) {
        const g = this.gain.gain;
        const now = this.ctx.currentTime;
        g.cancelScheduledValues(now);
        if (remaining > 0.02) {
          const n = clamp(Math.ceil(remaining * 20), 2, 40000);
          const curve = new Float32Array(n);
          for (let i = 0; i < n; i++) curve[i] = this.envelope(pos + (remaining * i) / (n - 1));
          g.setValueCurveAtTime(curve, now, remaining);
        }
      } else {
        this.audio.volume = clamp(c.volume, 0, 1); // no-op on iOS, harmless elsewhere
      }
      if (remaining <= 0.02) { this.finish(); return; }
      clearTimeout(this.endTimer);
      this.endTimer = setTimeout(() => this.checkEnd(true), remaining * 1000 + 30);
    },

    // playback stalled (buffering): freeze the gain until 'playing' fires again
    hold() {
      if (!this.cur || !this.ctx) return;
      clearTimeout(this.endTimer);
      const g = this.gain.gain;
      const now = this.ctx.currentTime;
      g.cancelScheduledValues(now);
      g.setValueAtTime(this.envelope(this.audio.currentTime), now);
    },

    checkEnd(fromTimer) {
      if (!this.cur) return;
      const left = this.cur.cfg.end - this.audio.currentTime;
      if (left <= 0.05) this.finish();
      else if (fromTimer && !this.audio.paused) {
        this.endTimer = setTimeout(() => this.checkEnd(true), left * 1000 + 30);
      }
    },

    finish() {
      if (!this.cur) return;
      const { entryId, preview } = this.cur;
      this.token++;
      this.halt();
      this.cur = null;
      renderPlaying();
      if (!preview && autoPlay()) {
        const next = nextRow(entryId);
        if (next) this.playRow(next);
      }
    },

    stop(fade = true) {
      if (!this.cur) return;
      const token = ++this.token;
      this.cur = null;
      clearTimeout(this.endTimer);
      renderPlaying();
      if (fade && this.ctx && !this.audio.paused) {
        const g = this.gain.gain;
        const now = this.ctx.currentTime;
        const v = g.value;
        g.cancelScheduledValues(now);
        g.setValueAtTime(v, now);
        g.linearRampToValueAtTime(0, now + 0.3);
        setTimeout(() => { if (token === this.token) this.audio.pause(); }, 320);
      } else {
        this.halt();
      }
    },

    // jump to song position t (seconds), kept inside the trimmed range
    seek(t) {
      if (!this.cur || this.audio.readyState < 1) return;
      const c = this.cur.cfg;
      if (!(c.end < Number.MAX_VALUE)) return;
      this.audio.currentTime = clamp(t, c.start, c.end);
    },

    next() {
      const cur = this.cur;
      if (!cur || cur.preview) return;
      const next = nextRow(cur.entryId);
      if (next) this.playRow(next);
      else this.stop();
    },
  };

  function autoPlay() {
    const cb = $('#settings input[name="autoPlay"]');
    return cb ? cb.checked : false;
  }

  function nextRow(entryId) {
    const rows = $$('#queue .queue-item');
    const i = rows.findIndex((r) => r.dataset.entryId === entryId);
    return i >= 0 ? rows[i + 1] || null : null;
  }

  // -------------------------------------------------------------------------
  // Playing indicator

  function renderPlaying() {
    const cur = Player.cur;
    $$('.queue-item').forEach((r) => {
      r.classList.toggle('playing', !!cur && r.dataset.entryId === cur.entryId);
    });
    const bar = $('#now-playing');
    if (bar) {
      bar.classList.toggle('hidden', !cur);
      if (cur) $('.np-name', bar).textContent = (cur.preview ? 'Preview: ' : '') + (cur.cfg.name || '');
    }
    if (cur && !ticking) {
      ticking = true;
      requestAnimationFrame(tick);
    }
  }

  let ticking = false;
  function tick() {
    const cur = Player.cur;
    if (!cur) {
      ticking = false;
      $$('.trim-playhead').forEach((p) => p.classList.add('hidden'));
      return;
    }
    const c = cur.cfg;
    const len = c.end - c.start;
    // while dragging a progress bar show where the song will jump to
    const pos = seekDrag ? c.start + seekDrag.frac * len : Player.audio.currentTime;
    const frac = len > 0 && len < Number.MAX_VALUE ? clamp((pos - c.start) / len, 0, 1) : 0;
    $$('.queue-item.playing .item-progress').forEach((p) => { p.value = frac; });
    const bar = $('#now-playing');
    if (bar) {
      $('.np-progress', bar).value = frac;
      $('.np-time', bar).textContent = c.end < Number.MAX_VALUE
        ? `${fmt(pos - c.start)} / ${fmt(len)}` : fmt(pos);
    }
    // playhead in the editor, if open for the song being played
    $$('.song-editor').forEach((form) => {
      const head = $('.trim-playhead', form);
      const show = form.dataset.entryId === cur.entryId && form.dataset.src === c.src;
      head.classList.toggle('hidden', !show);
      if (show) head.style.left = `${(pos / +form.dataset.duration) * 100}%`;
    });
    requestAnimationFrame(tick);
  }

  // -------------------------------------------------------------------------
  // Seeking: click or drag on a progress bar of the playing song. The bar
  // follows the pointer while dragging; the song jumps there on release.

  let seekDrag = null; // { bar, pointerId, frac, token }
  const seekFrac = (bar, clientX) => {
    const r = $('progress', bar).getBoundingClientRect();
    return r.width ? clamp((clientX - r.left) / r.width, 0, 1) : 0;
  };

  document.addEventListener('pointerdown', (e) => {
    const bar = e.target.closest('.seek');
    if (!bar || e.button !== 0 || seekDrag) return;
    const cur = Player.cur;
    if (!cur || !(cur.cfg.end < Number.MAX_VALUE)) return;
    e.preventDefault();
    bar.setPointerCapture(e.pointerId);
    bar.classList.add('seeking');
    seekDrag = { bar, pointerId: e.pointerId, frac: seekFrac(bar, e.clientX), token: Player.token };
  });
  document.addEventListener('pointermove', (e) => {
    if (seekDrag && e.pointerId === seekDrag.pointerId) seekDrag.frac = seekFrac(seekDrag.bar, e.clientX);
  });
  const endSeek = (e, apply) => {
    if (!seekDrag || e.pointerId !== seekDrag.pointerId) return;
    const { bar, frac, token } = seekDrag;
    seekDrag = null;
    bar.classList.remove('seeking');
    const cur = Player.cur;
    // ignore the release if another song started (or this one ended) meanwhile
    if (apply && cur && token === Player.token) Player.seek(cur.cfg.start + frac * (cur.cfg.end - cur.cfg.start));
  };
  document.addEventListener('pointerup', (e) => endSeek(e, true));
  document.addEventListener('pointercancel', (e) => endSeek(e, false));

  // -------------------------------------------------------------------------
  // Song editor (dialog)

  function initEditor(form) {
    const dur = +form.dataset.duration || 0;
    const f = (n) => form.elements[n];
    const trim = $('.trim', form);
    const poly = $('.trim-envelope polygon', form);

    const values = () => {
      let s = clamp(+f('start').value || 0, 0, dur);
      let e = clamp(+f('end').value || dur, 0, dur);
      if (e <= s) e = Math.min(dur, s + 0.1);
      return {
        start: s, end: e,
        easeIn: +f('easeIn').value || 0,
        easeOut: +f('easeOut').value || 0,
        volume: (+f('volume').value || 0) / 100,
      };
    };

    const render = () => {
      const v = values();
      const pct = (t) => (dur ? (t / dur) * 100 : 0);
      $('.trim-shade-left', form).style.width = `${pct(v.start)}%`;
      $('.trim-shade-right', form).style.width = `${100 - pct(v.end)}%`;
      $('[data-handle="start"]', form).style.left = `${pct(v.start)}%`;
      $('[data-handle="end"]', form).style.left = `${pct(v.end)}%`;
      $('.start-label', form).textContent = fmt(v.start);
      $('.end-label', form).textContent = fmt(v.end);
      $('.trim-length', form).textContent = fmt(v.end - v.start);
      $$('[data-out]', form).forEach((o) => { o.textContent = f(o.dataset.out).value; });
      // gain envelope: 0 at the bottom, 200% at the top
      const pts = [];
      const N = 120;
      for (let i = 0; i <= N; i++) {
        const t = v.start + ((v.end - v.start) * i) / N;
        let g = v.volume;
        if (v.easeIn > 0) g *= Math.min(1, (t - v.start) / v.easeIn);
        if (v.easeOut > 0) g *= Math.min(1, (v.end - t) / v.easeOut);
        pts.push(`${(pct(t) * 10).toFixed(1)},${(100 - (g / 2) * 100).toFixed(1)}`);
      }
      pts.push(`${(pct(v.end) * 10).toFixed(1)},100`, `${(pct(v.start) * 10).toFixed(1)},100`);
      poly.setAttribute('points', pts.join(' '));
    };

    // dragging the start/end handles (or clicking the bar moves the nearest)
    let dragging = null;
    const timeAt = (clientX) => {
      const r = trim.getBoundingClientRect();
      return clamp((clientX - r.left) / r.width, 0, 1) * dur;
    };
    const setFromDrag = (clientX) => {
      const t = timeAt(clientX);
      const v = values();
      if (dragging === 'start') f('start').value = clamp(t, 0, v.end - 0.1).toFixed(1);
      else f('end').value = clamp(t, v.start + 0.1, dur).toFixed(1);
      render();
    };
    trim.addEventListener('pointerdown', (e) => {
      const h = e.target.closest('[data-handle]');
      if (h) dragging = h.dataset.handle;
      else {
        const t = timeAt(e.clientX);
        const v = values();
        dragging = Math.abs(t - v.start) <= Math.abs(t - v.end) ? 'start' : 'end';
      }
      trim.setPointerCapture(e.pointerId);
      setFromDrag(e.clientX);
      e.preventDefault();
    });
    trim.addEventListener('pointermove', (e) => { if (dragging) setFromDrag(e.clientX); });
    const endDrag = () => { dragging = null; };
    trim.addEventListener('pointerup', endDrag);
    trim.addEventListener('pointercancel', endDrag);

    form.addEventListener('input', render);

    form.addEventListener('click', (e) => {
      const b = e.target.closest('[data-preview]');
      if (!b) return;
      const mode = b.dataset.preview;
      if (mode === 'stop') { Player.stop(); return; }
      const v = values();
      const cfg = { ...v, name: f('name').value, src: form.dataset.src };
      const from = mode === 'end' ? Math.max(v.start, v.end - v.easeOut - 5) : v.start;
      Player.play(cfg, { entryId: form.dataset.entryId, preview: true, from });
    });

    const dialog = form.closest('dialog');
    dialog.addEventListener('close', () => {
      if (Player.cur && Player.cur.preview) Player.stop();
      dialog.remove();
    });

    render();
  }

  // -------------------------------------------------------------------------
  // Wiring

  // Uploads go one file per request: Cloud Run caps a request at 32 MB, so
  // sending a whole batch in one request would fail for a handful of songs.
  function uploadOne(url, file, onProgress) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      xhr.open('POST', url);
      xhr.setRequestHeader('HX-Request', 'true');
      xhr.upload.addEventListener('progress', (e) => { if (e.lengthComputable) onProgress(e.loaded); });
      xhr.addEventListener('load', () => {
        if (xhr.status >= 200 && xhr.status < 300) resolve(xhr.responseText);
        else reject(new Error((xhr.responseText || `HTTP ${xhr.status}`).trim()));
      });
      xhr.addEventListener('error', () => reject(new Error('network error')));
      const fd = new FormData();
      fd.append('files', file, file.name);
      xhr.send(fd);
    });
  }

  function initUpload() {
    const form = $('#upload');
    if (!form) return;
    const input = $('input[type=file]', form);
    const zone = $('.dropzone', form);
    const progress = $('progress', form);
    const status = $('.upload-status', form);
    const maxBytes = +form.dataset.maxBytes || 0;
    let busy = false;
    const pending = [];

    async function run() {
      if (busy) return;
      busy = true;
      progress.classList.remove('hidden');
      status.classList.remove('hidden');
      try {
        while (pending.length) {
          const batch = pending.splice(0);
          const total = batch.reduce((n, f) => n + f.size, 0) || 1;
          let done = 0;
          for (const [i, file] of batch.entries()) {
            status.textContent = `Uploading ${i + 1} of ${batch.length}: ${file.name}`;
            progress.value = (done / total) * 100;
            if (maxBytes && file.size > maxBytes - 64 * 1024) {
              toast(`${file.name}: too large (max ${Math.floor(maxBytes / 1048576)} MB)`, 'error');
            } else {
              try {
                const html = await uploadOne(form.dataset.url, file, (loaded) => {
                  progress.value = ((done + loaded) / total) * 100;
                });
                htmx.swap('#queue', html, { swapStyle: 'outerHTML' });
              } catch (e) {
                toast(`${file.name}: ${e.message}`, 'error');
              }
            }
            done += file.size;
          }
        }
      } finally {
        busy = false;
        progress.classList.add('hidden');
        status.classList.add('hidden');
      }
    }

    const enqueue = (files) => {
      pending.push(...files);
      run();
    };

    form.addEventListener('submit', (e) => e.preventDefault());
    input.addEventListener('change', () => {
      if (input.files.length) enqueue([...input.files]);
      input.value = '';
    });
    ['dragenter', 'dragover'].forEach((ev) => zone.addEventListener(ev, (e) => {
      e.preventDefault();
      zone.classList.add('dragover');
    }));
    ['dragleave', 'drop'].forEach((ev) => zone.addEventListener(ev, () => zone.classList.remove('dragover')));
    zone.addEventListener('drop', (e) => {
      e.preventDefault();
      if (e.dataTransfer.files.length) enqueue([...e.dataTransfer.files]);
    });
  }

  function onLoad(root) {
    $$('.queue-list', root).forEach((list) => {
      Sortable.create(list, {
        handle: '.drag-handle',
        animation: 150,
        ghostClass: 'sortable-ghost',
        onEnd: (e) => { if (e.oldIndex !== e.newIndex) htmx.trigger('#queue', 'reorder'); },
      });
    });
    $$('dialog.modal', root).forEach((d) => {
      $$('.song-editor', d).forEach(initEditor);
      d.showModal();
    });
    if ($$('.queue-item', root).length) {
      renderPlaying();
      refreshCached().then(prefetchAll);
    }
  }

  document.addEventListener('click', (e) => {
    // close dropdown menus after picking an item
    if (e.target.closest('.dropdown-content button')) setTimeout(() => document.activeElement?.blur(), 0);

    const action = e.target.closest('[data-action]');
    if (action) {
      if (action.dataset.action === 'stop') Player.stop();
      if (action.dataset.action === 'next') Player.next();
      if (action.dataset.action === 'copy-link') {
        navigator.clipboard.writeText(location.href).then(() => toast('Project link copied', 'success'));
      }
      return;
    }

    const row = e.target.closest('.queue-item');
    if (!row || e.target.closest('.no-play')) return;
    if (Player.cur && !Player.cur.preview && Player.cur.entryId === row.dataset.entryId) Player.stop();
    else Player.playRow(row);
  });

  // right click on a song opens its menu
  document.addEventListener('contextmenu', (e) => {
    const row = e.target.closest('.queue-item');
    if (!row) return;
    e.preventDefault();
    $('.menu-button', row).focus();
  });

  // Space stops the current song (when not typing)
  document.addEventListener('keydown', (e) => {
    if (e.code !== 'Space' || e.target.closest('input, textarea, button, [contenteditable], dialog')) return;
    if (Player.cur) { e.preventDefault(); Player.stop(); }
  });

  document.addEventListener('htmx:responseError', (e) => {
    const xhr = e.detail.xhr;
    toast((xhr.responseText || `Request failed (${xhr.status})`).trim(), 'error');
  });
  document.addEventListener('htmx:sendError', () => toast('Network error – is the server reachable?', 'error'));

  if ('mediaSession' in navigator) {
    // lock-screen play: resume a song the OS paused (e.g. after a call)
    navigator.mediaSession.setActionHandler('play', () => {
      if (Player.cur && Player.audio.paused) {
        Player.wake();
        Player.audio.play().catch(() => {});
      }
    });
    navigator.mediaSession.setActionHandler('pause', () => Player.stop());
    navigator.mediaSession.setActionHandler('stop', () => Player.stop());
    navigator.mediaSession.setActionHandler('nexttrack', () => Player.next());
  }

  // Tell iOS (Safari 16.4+) this page plays music, like a media app: keeps
  // audio going with the screen locked and ignores the silent switch.
  if (navigator.audioSession) {
    try { navigator.audioSession.type = 'playback'; } catch (_) {}
  }
  const wakeAudio = () => { if (Player.cur) Player.wake(); };
  document.addEventListener('visibilitychange', wakeAudio);
  window.addEventListener('pageshow', wakeAudio);
  window.addEventListener('focus', wakeAudio);

  Player.init();
  window.SongQueue = { Player, SongCache }; // handy for debugging
  document.addEventListener('DOMContentLoaded', () => {
    watchToasts();
    initUpload();
    SongCache.prune();
  });
  htmx.onLoad(onLoad);
})();
