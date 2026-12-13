// regpanel UI — без зависимостей и без inline-скриптов (совместимо со строгим CSP).
// Весь пользовательский контент выводится через textContent: XSS через имена
// репозиториев, теги или содержимое манифестов невозможен.
"use strict";

(() => {
  const $ = (sel) => document.querySelector(sel);
  const $$ = (sel) => document.querySelectorAll(sel);
  const el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined && text !== null) e.textContent = String(text);
    return e;
  };

  const store = {
    get(k, d) { try { const v = localStorage.getItem("regpanel." + k); return v === null ? d : v; } catch { return d; } },
    set(k, v) { try { localStorage.setItem("regpanel." + k, v); } catch { /* приватный режим */ } },
  };

  // ---------------------------------------------------------------- i18n

  const LANGS = ["en", "ru", "zh"];
  // Пока не получено /api/info: либо сохранённый в браузере выбор, либо en.
  // В init язык уточняется (приоритет: localStorage > ui.language конфига).
  let lang = LANGS.includes(store.get("lang", "")) ? store.get("lang", "") : "en";
  // t — перевод по ключу с фолбэком на en (на сам ключ — нет: пустая строка
  // заметнее, чем «сырой ключ» в интерфейсе). Параметры — {name} в тексте.
  function t(key, params) {
    const dict = (window.REGPANEL_I18N || {})[lang] || {};
    let s = dict[key];
    if (s === undefined) s = (window.REGPANEL_I18N || {}).en[key];
    if (s === undefined) return "";
    if (params) for (const [k, v] of Object.entries(params)) s = s.replaceAll("{" + k + "}", String(v));
    return s;
  }
  // applyStaticI18n — разовая перерисовка static-текстов разметки (data-i18n*).
  // При смене языка страница перезагружается, поэтому частичного перевода не бывает.
  function applyStaticI18n() {
    $$("[data-i18n]").forEach((n) => { n.textContent = t(n.dataset.i18n); });
    $$("[data-i18n-placeholder]").forEach((n) => { n.setAttribute("placeholder", t(n.dataset.i18nPlaceholder)); });
    $$("[data-i18n-title]").forEach((n) => { n.setAttribute("title", t(n.dataset.i18nTitle)); });
    $$("[data-i18n-aria]").forEach((n) => { n.setAttribute("aria-label", t(n.dataset.i18nAria)); });
  }

  const state = {
    info: null,
    registry: "",
    repos: [],
    tags: new Map(),      // repo -> string[] | Promise | Error
    expanded: new Set(),
    filter: "",
    selected: null,       // {repo, ref}
    view: null,           // последний manifestView
    tab: "overview",
    parent: null,         // индекс, из которого открыт дочерний манифест
  };

  // ---------------------------------------------------------------- утилиты

  const fmtSize = (n) => {
    if (n === undefined || n === null || n < 0) return "—";
    const u = ["B", "KiB", "MiB", "GiB", "TiB"];
    let i = 0, v = n;
    while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
    return (i ? v.toFixed(v < 10 ? 2 : 1) : v) + " " + u[i];
  };
  const shortDigest = (d) => (d || "").replace(/^sha(256|512):/, "").slice(0, 12);
  const shortMT = (mt) => (mt || "")
    .replace("application/vnd.oci.image.", "oci.")
    .replace("application/vnd.docker.distribution.", "docker.")
    .replace("application/vnd.docker.image.rootfs.", "docker.")
    .replace("application/vnd.docker.container.image.", "docker.config.")
    .replace("application/vnd.", "");
  const fmtDate = (s) => {
    if (!s) return "—";
    const d = new Date(s);
    return isNaN(d) ? s : d.toLocaleString(lang === "zh" ? "zh-CN" : lang);
  };
  const isDigest = (r) => /^sha(256|512):/.test(r);

  function status(text) { $("#status-text").textContent = text || ""; }

  function toast(msg, kind = "") {
    const node = el("div", "toast " + kind, msg);
    $("#toasts").appendChild(node);
    setTimeout(() => node.remove(), kind === "err" ? 9000 : 4000);
  }

  async function api(path, params) {
    const url = new URL(path, location.origin);
    if (params) for (const [k, v] of Object.entries(params)) if (v) url.searchParams.set(k, v);
    const res = await fetch(url, { headers: { Accept: "application/json" }, credentials: "same-origin" });
    let body = null;
    try { body = await res.json(); } catch { /* не JSON */ }
    if (!res.ok) throw new Error((body && body.error) || `${res.status} ${res.statusText}`);
    return body;
  }

  const regPath = (p) => `/api/registries/${encodeURIComponent(state.registry)}/${p}`;

  // Изменяющий запрос: обязательный CSRF-заголовок, JSON-ответ, разбор ошибки.
  async function apiMutate(method, path, params) {
    const url = new URL(regPath(path), location.origin);
    if (params) for (const [k, v] of Object.entries(params)) if (v) url.searchParams.set(k, v);
    const res = await fetch(url, {
      method,
      headers: { Accept: "application/json", "X-Regpanel-Request": "1" },
      credentials: "same-origin",
    });
    let body = null;
    try { body = await res.json(); } catch { /* не JSON */ }
    if (!res.ok) throw new Error((body && body.error) || `${res.status} ${res.statusText}`);
    return body;
  }

  // apiStream — изменяющий POST с NDJSON-стримом прогресса (copy/pull).
  // События {"stage":"blob|skip|manifest",...}; финал done {result} / error.
  async function apiStream(path, { params, payload, signal, onEvent }) {
    const url = new URL(regPath(path), location.origin);
    if (params) for (const [k, v] of Object.entries(params)) if (v) url.searchParams.set(k, v);
    const res = await fetch(url, {
      method: "POST",
      headers: { Accept: "application/x-ndjson", "Content-Type": "application/json", "X-Regpanel-Request": "1" },
      credentials: "same-origin",
      body: payload ? JSON.stringify(payload) : null,
      signal,
    });
    if (!res.ok) {
      let body = null;
      try { body = await res.json(); } catch { /* не JSON */ }
      throw new Error((body && body.error) || `${res.status} ${res.statusText}`);
    }
    const reader = res.body.getReader();
    const dec = new TextDecoder();
    let buf = "";
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += dec.decode(value, { stream: true });
      let nl;
      while ((nl = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, nl).trim();
        buf = buf.slice(nl + 1);
        if (!line) continue;
        const ev = JSON.parse(line);
        if (ev.stage === "done") return ev.result;
        if (ev.stage === "error") throw new Error(ev.error);
        if (onEvent) onEvent(ev);
      }
    }
    throw new Error(t("stream.noResult"));
  }

  // runCopyPull запускает копирование/импорт с лентой прогресса: счётчики
  // событий, таймер, отмена (abort закрывает соединение и прерывает операцию
  // на сервере). Возвращает дескриптор с abort() для кнопки «Отмена» и Esc.
  function runCopyPull({ path, params, payload, message, progress, onDone }) {
    const ctrl = new AbortController();
    const counters = { blob: 0, skip: 0, manifest: 0 };
    let bytes = 0;
    const t0 = Date.now();
    const fmtTime = (ms) => {
      const s = Math.floor(ms / 1000);
      return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
    };
    const render = () => {
      message.textContent = t("progress.counters", {
        blob: counters.blob, skip: counters.skip,
        manifests: counters.manifest ? t("progress.manifests", { n: counters.manifest }) : "",
        size: fmtSize(bytes), time: fmtTime(Date.now() - t0),
      });
    };
    const stop = () => {
      clearInterval(timer);
      if (progress) progress.classList.add("hidden");
    };
    if (progress) progress.classList.remove("hidden");
    render();
    const timer = setInterval(render, 1000);
    apiStream(path, {
      params, payload, signal: ctrl.signal,
      onEvent: (ev) => {
        if (ev.stage in counters) counters[ev.stage]++;
        if (ev.stage === "blob" && ev.size) bytes += ev.size;
        render();
      },
    })
      .then((body) => { stop(); onDone(body); })
      .catch((err) => {
        stop();
        if (err && err.name === "AbortError") return; // отменено пользователем
        message.textContent = t("error.prefix", { msg: err.message });
      });
    return { abort: () => { stop(); ctrl.abort(); } };
  }

  function download(path, params) {
    const url = new URL(regPath(path), location.origin);
    for (const [k, v] of Object.entries(params)) if (v) url.searchParams.set(k, v);
    const a = el("a");
    a.href = url.toString();
    a.download = "";
    a.rel = "noopener";
    document.body.appendChild(a);
    a.click();
    a.remove();
    toast(t("toast.downloaded", { name: params.ref || params.digest || "" }));
  }

  async function copy(text, what) {
    try {
      if (navigator.clipboard && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
      } else {
        const ta = el("textarea");
        ta.value = text;
        ta.setAttribute("readonly", "");
        ta.className = "hidden-copy";
        document.body.appendChild(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
      }
      toast(t("toast.copyOk", { what: what || text }), "ok");
    } catch (e) {
      toast(t("toast.copyFail", { msg: e.message }), "err");
    }
  }

  const currentReg = () => (state.info?.registries || []).find((r) => r.name === state.registry);
  const pullRef = (repo, ref) => `${currentReg()?.pullHost || ""}/${repo}${isDigest(ref) ? "@" : ":"}${ref}`;

  // ---------------------------------------------------------------- тема

  const themes = ["auto", "light", "dark"];
  const themeName = (name) => ({
    auto: t("theme.auto"), light: t("theme.light"), dark: t("theme.dark"),
  })[name];
  function applyTheme(name) {
    document.documentElement.dataset.theme = name;
    document.querySelectorAll("#btn-theme .ti").forEach((g) => g.classList.toggle("hidden", !g.classList.contains("ti-" + name)));
    $("#btn-theme").title = t("theme.title", { theme: themeName(name) });
  }
  $("#btn-theme").addEventListener("click", () => {
    const cur = document.documentElement.dataset.theme;
    const next = themes[(themes.indexOf(cur) + 1) % themes.length];
    store.set("theme", next);
    applyTheme(next);
  });

  // Переключатель языка в шапке: текущий код как текст, клик — сохранить выбор
  // и перезагрузить страницу (надёжнее инкрементальной перерисовки: все строки
  // читаются один раз, частичного перевода не бывает). localStorage синхронен.
  const langLabel = (l) => (l === "zh" ? "中" : l.toUpperCase());
  function applyLang() {
    document.documentElement.lang = lang;
    $("#btn-lang").textContent = langLabel(lang);
    $("#btn-lang").title = t("lang.title", { name: t("lang.name." + lang) });
  }
  $("#btn-lang").addEventListener("click", () => {
    const next = LANGS[(LANGS.indexOf(lang) + 1) % LANGS.length];
    store.set("lang", next);
    location.reload();
  });

  // ---------------------------------------------------------------- дерево

  const MAX_ROWS = 3000;

  function matches(repo) {
    const f = state.filter;
    if (!f) return { repo: true, tags: null };
    const repoHit = repo.toLowerCase().includes(f);
    const tags = state.tags.get(repo);
    const tagHits = Array.isArray(tags) ? tags.filter((t) => t.toLowerCase().includes(f)) : [];
    return { repo: repoHit || tagHits.length > 0, tags: repoHit ? null : tagHits };
  }

  function renderTree() {
    const tree = $("#tree");
    tree.textContent = "";
    let rows = 0, shown = 0;
    for (const repo of state.repos) {
      const m = matches(repo);
      if (!m.repo) continue;
      shown++;
      if (rows > MAX_ROWS) continue;
      const li = el("li");
      li.setAttribute("role", "treeitem");
      const open = state.expanded.has(repo) || (m.tags && m.tags.length > 0);
      li.setAttribute("aria-expanded", open ? "true" : "false");
      const row = el("div", "row-item repo");
      row.tabIndex = 0;
      row.dataset.kind = "repo";
      row.dataset.repo = repo;
      row.appendChild(el("span", "caret", open ? "▾" : "▸"));
      row.appendChild(el("span", "name", repo));
      const tags = state.tags.get(repo);
      if (Array.isArray(tags)) row.appendChild(el("span", "badge", tags.length));
      li.appendChild(row);
      rows++;
      if (open) {
        const ul = el("ul");
        ul.setAttribute("role", "group");
        if (Array.isArray(tags)) {
          const list = m.tags || tags;
          if (list.length === 0) ul.appendChild(el("li", "row-item note", t("note.noTags")));
          for (const t of list) {
            if (rows > MAX_ROWS) break;
            const tr = el("li", "row-item tag");
            tr.setAttribute("role", "treeitem");
            tr.tabIndex = 0;
            tr.dataset.kind = "tag";
            tr.dataset.repo = repo;
            tr.dataset.ref = t;
            tr.appendChild(el("span", "name", t));
            if (state.selected && state.selected.repo === repo && state.selected.ref === t) tr.classList.add("selected");
            ul.appendChild(tr);
            rows++;
          }
        } else if (tags instanceof Error) {
          ul.appendChild(el("li", "row-item note", t("note.error", { msg: tags.message })));
        } else {
          ul.appendChild(el("li", "row-item note", t("note.loading")));
        }
        li.appendChild(ul);
      }
      tree.appendChild(li);
    }
    $("#repo-count").textContent = state.filter ? `${shown} / ${state.repos.length}` : String(state.repos.length);
    const empty = $("#list-empty");
    if (shown === 0) {
      empty.textContent = state.repos.length ? t("list.noMatches") : t("list.registryEmpty");
      empty.classList.remove("hidden");
    } else empty.classList.add("hidden");
    if (rows > MAX_ROWS) tree.appendChild(el("li", "row-item note", t("list.rowsLimit", { n: MAX_ROWS })));
  }

  async function loadTags(repo, force) {
    const cur = state.tags.get(repo);
    if (!force && (Array.isArray(cur) || cur instanceof Promise)) return cur;
    const reg = state.registry;
    const p = api(regPath("tags"), { repo }).then((r) => {
      if (reg !== state.registry) return;
      const tags = r.tags.slice().sort(tagSort);
      state.tags.set(repo, tags);
      renderTree();
      return tags;
    }).catch((e) => {
      state.tags.set(repo, e);
      renderTree();
    });
    state.tags.set(repo, p);
    return p;
  }

  // latest сверху, далее — по убыванию «версионной» сортировки.
  function tagSort(a, b) {
    if (a === "latest") return -1;
    if (b === "latest") return 1;
    return b.localeCompare(a, undefined, { numeric: true, sensitivity: "base" });
  }

  function toggleRepo(repo, open) {
    const isOpen = state.expanded.has(repo);
    if (open === undefined) open = !isOpen;
    if (open) { state.expanded.add(repo); loadTags(repo); } else state.expanded.delete(repo);
    renderTree();
    focusRow(`.row-item.repo[data-repo="${CSS.escape(repo)}"]`);
  }

  function focusRow(sel) {
    const r = $("#tree").querySelector(sel);
    if (r) r.focus({ preventScroll: false });
  }

  async function loadCatalog() {
    if (!state.registry) return;
    status(t("status.loadingCatalog"));
    $("#tree").textContent = "";
    $("#tree").appendChild(el("li", "row-item note", t("note.loading")));
    const reg = state.registry;
    try {
      const r = await api(regPath("repositories"));
      if (reg !== state.registry) return;
      state.repos = r.repositories.slice().sort();
      status(t("status.repoCount", { n: state.repos.length }));
      renderTree();
    } catch (e) {
      state.repos = [];
      renderTree();
      status(t("status.catalogError"));
      toast(t("toast.catalog", { msg: e.message }), "err");
    }
  }

  async function ping() {
    const dot = $("#reg-status");
    dot.className = "status-dot";
    try {
      const r = await api(regPath("ping"));
      dot.className = "status-dot " + (r.ok ? "ok" : "err");
      dot.title = r.ok ? t("ping.ok") : r.error;
    } catch (e) {
      dot.className = "status-dot err";
      dot.title = e.message;
    }
  }

  function selectRegistry(name) {
    state.registry = name;
    store.set("registry", name);
    state.repos = [];
    state.tags.clear();
    state.expanded.clear();
    state.selected = null;
    state.view = null;
    const ro = currentReg()?.readOnly;
    $("#btn-upload").disabled = !!ro;
    $("#btn-upload").title = ro ? t("upload.titleRo") : t("upload.title");
    $("#btn-pull").disabled = !!ro || !pullEnabled;
    $("#btn-pull").title = ro ? t("upload.titleRo") : (pullEnabled ? t("pull.title") : t("pull.titleDisabled"));
    renderEmptyDetails();
    ping();
    loadCatalog();
  }

  // ---------------------------------------------------------------- сведения

  function renderEmptyDetails() {
    const d = $("#details");
    d.textContent = "";
    d.appendChild(el("div", "empty", t("details.empty")));
  }

  async function openRef(repo, ref, parent) {
    state.selected = { repo, ref };
    state.parent = parent || null;
    renderTree();
    const d = $("#details");
    d.textContent = "";
    d.appendChild(el("div", "empty", t("details.loadingManifest")));
    const reg = state.registry;
    try {
      const v = await api(regPath("manifest"), { repo, ref });
      if (reg !== state.registry || state.selected?.ref !== ref) return;
      state.view = v;
      if (state.tab === "config" && v.kind !== "image") state.tab = "overview";
      renderDetails();
    } catch (e) {
      d.textContent = "";
      d.appendChild(el("div", "error-box", `${repo}:${ref} — ${e.message}`));
    }
  }

  function kv(pairs) {
    const dl = el("dl", "kv");
    for (const [k, v] of pairs) {
      if (v === undefined || v === null || v === "") continue;
      dl.appendChild(el("dt", "", k));
      const dd = el("dd");
      if (v instanceof Node) dd.appendChild(v); else dd.textContent = String(v);
      dl.appendChild(dd);
    }
    return dl;
  }

  function mono(text) { return el("span", "mono", text); }

  function chips(list) {
    const f = document.createDocumentFragment();
    for (const x of list) f.appendChild(el("span", "chip mono", x));
    return f;
  }

  function renderDetails() {
    const v = state.view;
    const d = $("#details");
    d.textContent = "";

    const crumbs = el("div", "crumbs");
    crumbs.appendChild(el("span", "", state.registry));
    crumbs.appendChild(el("span", "", "/"));
    crumbs.appendChild(el("span", "", v.repository));
    if (state.parent) {
      crumbs.appendChild(el("span", "", "·"));
      const back = el("a", "", t("backToIndex", { id: isDigest(state.parent) ? shortDigest(state.parent) : state.parent }));
      back.addEventListener("click", () => openRef(v.repository, state.parent));
      crumbs.appendChild(back);
    }
    d.appendChild(crumbs);

    const h = el("h1", "title");
    h.appendChild(document.createTextNode(v.repository + (isDigest(v.reference) ? "@" : ":")));
    h.appendChild(el("span", "ref", isDigest(v.reference) ? shortDigest(v.reference) : v.reference));
    d.appendChild(h);

    const tb = el("div", "toolbar");
    const btn = (label, fn, primary) => { const b = el("button", "btn" + (primary ? " primary" : ""), label); b.addEventListener("click", fn); tb.appendChild(b); return b; };
    if (v.kind === "image" || v.kind === "index") btn(t("btn.downloadImage"), () => download("download/image", { repo: v.repository, ref: v.reference }), true);
    btn(t("btn.downloadManifest"), () => download("download/manifest", { repo: v.repository, ref: v.reference }));
    btn(t("btn.copyPull"), () => copy("docker pull " + v.pullRef, t("copy.what.pull")));
    btn(t("btn.copyDigest"), () => copy(v.digest, t("copy.what.digest")));
    d.appendChild(tb);

    const tabs = el("div", "tabs");
    const tabDefs = [["overview", t("tab.overview")], ["manifest", t("tab.manifest")]];
    if (v.kind === "image") tabDefs.push(["config", t("tab.config")]);
    for (const [id, label] of tabDefs) {
      const tab = el("button", "tab" + (state.tab === id ? " active" : ""), label);
      tab.addEventListener("click", () => { state.tab = id; renderDetails(); });
      tabs.appendChild(tab);
    }
    d.appendChild(tabs);

    if (state.tab === "manifest") { d.appendChild(jsonView(v.manifest)); return; }
    if (state.tab === "config") {
      if (v.config) d.appendChild(jsonView(v.config));
      else d.appendChild(el("div", "error-box", v.configError || t("config.unavailable")));
      return;
    }

    const kind = { image: t("kind.image"), index: t("kind.index"), schema1: t("kind.schema1"), unknown: t("kind.unknown") }[v.kind];
    const pairs = [
      ["Digest", mono(v.digest)],
      [t("kv.type"), kind],
      ["Media type", mono(v.mediaType)],
      [t("kv.manifestSize"), fmtSize(v.size)],
      [t("kv.pull"), mono(v.pullRef)],
    ];
    if (v.kind === "image") pairs.push([t("kv.layerSize"), t("kv.layerSizeValue", { size: fmtSize(v.totalSize), n: v.layers.length })]);
    let cfg = null;
    if (v.config && typeof v.config === "object") {
      cfg = v.config;
      const c = cfg.config || {};
      pairs.push([t("kv.platform"), [cfg.os, cfg.architecture, cfg.variant].filter(Boolean).join("/")]);
      pairs.push([t("kv.created"), fmtDate(cfg.created)]);
      if (cfg.author) pairs.push([t("kv.author"), cfg.author]);
      if (c.User) pairs.push([t("kv.user"), c.User]);
      if (c.WorkingDir) pairs.push([t("kv.workingDir"), mono(c.WorkingDir)]);
      if (c.Entrypoint) pairs.push(["Entrypoint", mono(JSON.stringify(c.Entrypoint))]);
      if (c.Cmd) pairs.push(["Cmd", mono(JSON.stringify(c.Cmd))]);
      if (c.ExposedPorts) pairs.push([t("kv.exposedPorts"), chips(Object.keys(c.ExposedPorts))]);
    } else if (v.configError) {
      pairs.push([t("kv.config"), v.configError]);
    }
    d.appendChild(kv(pairs));

    if (v.kind === "index") {
      d.appendChild(el("div", "section-title", t("section.platforms")));
      const gt = table([t("th.platform"), t("th.digest"), t("th.type"), t("th.size")]);
      for (const p of v.platforms || []) {
        const tr = el("tr", "clickable" + (p.attestation ? " dim" : ""));
        tr.tabIndex = 0;
        tr.dataset.kind = "platform";
        tr.dataset.digest = p.digest;
        tr.dataset.platform = p.attestation ? "" : p.platform;
        tr.appendChild(el("td", "", p.attestation ? t("platform.attestation") : p.platform || "—"));
        tr.appendChild(el("td", "mono", shortDigest(p.digest)));
        tr.appendChild(el("td", "mono", shortMT(p.mediaType)));
        tr.appendChild(el("td", "num", fmtSize(p.size)));
        tr.addEventListener("dblclick", () => openRef(v.repository, p.digest, v.reference));
        tr.addEventListener("keydown", (e) => { if (e.key === "Enter") openRef(v.repository, p.digest, v.reference); });
        gt.tBodies[0].appendChild(tr);
      }
      d.appendChild(gt);
      d.appendChild(el("div", "muted small", t("hint.platforms")));
    }

    if (v.kind === "image") {
      if (cfg?.config?.Env?.length) {
        d.appendChild(el("div", "section-title", t("section.env")));
        const pre = el("pre", "json", cfg.config.Env.join("\n"));
        d.appendChild(pre);
      }
      const labels = cfg?.config?.Labels;
      if (labels && Object.keys(labels).length) {
        d.appendChild(el("div", "section-title", t("section.labels")));
        const lt = table([t("th.key"), t("th.value")]);
        for (const k of Object.keys(labels).sort()) {
          const tr = el("tr");
          tr.appendChild(el("td", "mono", k));
          tr.appendChild(el("td", "mono", labels[k]));
          lt.tBodies[0].appendChild(tr);
        }
        d.appendChild(lt);
      }
      d.appendChild(el("div", "section-title", t("section.layers")));
      const lt2 = table(["#", t("th.digest"), t("th.type"), t("th.size")]);
      const rows = [];
      if (v.configDescriptor) rows.push({ i: "cfg", d: v.configDescriptor, kind: "config" });
      v.layers.forEach((l, i) => rows.push({ i: i + 1, d: l, kind: "layer" }));
      for (const r of rows) {
        const tr = el("tr", "clickable" + (r.kind === "config" ? " dim" : ""));
        tr.tabIndex = 0;
        tr.dataset.kind = r.kind;
        tr.dataset.digest = r.d.digest;
        tr.dataset.mediaType = r.d.mediaType;
        tr.appendChild(el("td", "num", r.i));
        tr.appendChild(el("td", "mono", shortDigest(r.d.digest)));
        tr.appendChild(el("td", "mono", shortMT(r.d.mediaType)));
        tr.appendChild(el("td", "num", fmtSize(r.d.size)));
        tr.title = r.d.digest;
        lt2.tBodies[0].appendChild(tr);
      }
      d.appendChild(lt2);

      const hist = (cfg?.history || []);
      if (hist.length) {
        const det = el("details");
        det.appendChild(el("summary", "section-title", t("section.history", { n: hist.length })));
        const ht = table([t("kv.created"), t("th.command")]);
        for (const hst of hist) {
          const tr = el("tr", hst.empty_layer ? "dim" : "");
          tr.appendChild(el("td", "", fmtDate(hst.created)));
          tr.appendChild(el("td", "mono", (hst.created_by || hst.comment || "").replace(/^\/bin\/sh -c (#\(nop\) )?/, "")));
          ht.tBodies[0].appendChild(tr);
        }
        det.appendChild(ht);
        d.appendChild(det);
      }
    }
  }

  function table(headers) {
    const tb = el("table", "grid");
    const tr = el("tr");
    headers.forEach((h, i) => tr.appendChild(el("th", i === headers.length - 1 && h === t("th.size") ? "num" : "", h)));
    tb.createTHead().appendChild(tr);
    tb.appendChild(el("tbody"));
    return tb;
  }

  // Подсветка JSON через DOM-узлы (без innerHTML).
  function jsonView(obj) {
    const pre = el("pre", "json");
    const text = typeof obj === "string" ? obj : JSON.stringify(obj, null, 2);
    if (text.length > 400000) { pre.textContent = text; return pre; }
    const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)/g;
    let last = 0, m;
    while ((m = re.exec(text))) {
      if (m.index > last) pre.appendChild(document.createTextNode(text.slice(last, m.index)));
      if (m[1]) {
        pre.appendChild(el("span", m[2] ? "j-key" : "j-str", m[1]));
        if (m[2]) pre.appendChild(document.createTextNode(m[2]));
      } else if (m[3]) pre.appendChild(el("span", "j-lit", m[3]));
      else pre.appendChild(el("span", "j-num", m[4]));
      last = re.lastIndex;
    }
    pre.appendChild(document.createTextNode(text.slice(last)));
    return pre;
  }

  // ---------------------------------------------------------------- контекстное меню

  const menu = $("#ctxmenu");
  let menuReturnFocus = null;

  function showMenu(x, y, title, items) {
    menu.textContent = "";
    if (title) menu.appendChild(el("div", "menu-title", title));
    for (const it of items) {
      if (it === "-") { menu.appendChild(el("hr")); continue; }
      const b = el("button");
      b.setAttribute("role", "menuitem");
      b.appendChild(el("span", "", it.label));
      if (it.hint) b.appendChild(el("span", "hint", it.hint));
      b.disabled = !!it.disabled;
      b.addEventListener("click", () => { hideMenu(); it.action(); });
      menu.appendChild(b);
    }
    menu.classList.remove("hidden");
    const r = menu.getBoundingClientRect();
    menu.style.left = Math.min(x, window.innerWidth - r.width - 6) + "px";
    menu.style.top = Math.min(y, window.innerHeight - r.height - 6) + "px";
    menuReturnFocus = document.activeElement;
    const first = menu.querySelector("button:not(:disabled)");
    if (first) first.focus();
  }

  function hideMenu() {
    if (menu.classList.contains("hidden")) return;
    menu.classList.add("hidden");
    if (menuReturnFocus && document.contains(menuReturnFocus)) menuReturnFocus.focus();
  }

  menu.addEventListener("keydown", (e) => {
    const btns = [...menu.querySelectorAll("button:not(:disabled)")];
    const i = btns.indexOf(document.activeElement);
    if (e.key === "ArrowDown") { e.preventDefault(); btns[(i + 1) % btns.length]?.focus(); }
    else if (e.key === "ArrowUp") { e.preventDefault(); btns[(i - 1 + btns.length) % btns.length]?.focus(); }
    else if (e.key === "Escape" || e.key === "Tab") { e.preventDefault(); hideMenu(); }
  });
  document.addEventListener("mousedown", (e) => { if (!menu.contains(e.target)) hideMenu(); });
  window.addEventListener("blur", hideMenu);
  window.addEventListener("resize", hideMenu);
  $(".list-pane").addEventListener("scroll", hideMenu);
  $(".details-pane").addEventListener("scroll", hideMenu);

  function menuFor(target) {
    const k = target.dataset.kind;
    const ro = currentReg()?.readOnly;
    const v = state.view;
    if (k === "repo") {
      const repo = target.dataset.repo;
      const gc = currentReg()?.containerAPI && !ro;
      return [repo, [
        { label: state.expanded.has(repo) ? t("menu.collapse") : t("menu.showTags"), hint: "Enter", action: () => toggleRepo(repo) },
        { label: t("menu.refreshTags"), action: () => { state.expanded.add(repo); loadTags(repo, true); renderTree(); } },
        "-",
        { label: t("menu.uploadHere"), disabled: ro, action: () => openUpload(repo) },
        { label: t("menu.importHere"), disabled: ro || !pullEnabled, action: () => openPull(repo) },
        { label: t("menu.copyName"), action: () => copy(repo) },
        { label: t("menu.copyPullAddr"), action: () => copy(`${currentReg()?.pullHost}/${repo}`) },
        ...(gc ? ["-", { label: t("menu.gc"), action: openGC }] : []),
      ]];
    }
    if (k === "tag") {
      const { repo, ref } = target.dataset;
      return [`${repo}:${ref}`, [
        { label: t("menu.open"), hint: "Enter", action: () => openRef(repo, ref) },
        "-",
        { label: t("menu.downloadImageTar"), action: () => download("download/image", { repo, ref }) },
        { label: t("btn.downloadManifest"), action: () => download("download/manifest", { repo, ref }) },
        "-",
        { label: t("menu.copyPullCmd"), action: () => copy("docker pull " + pullRef(repo, ref), t("copy.what.pull")) },
        { label: t("btn.copyDigest"), action: async () => {
          try { const m = await api(regPath("manifest"), { repo, ref }); copy(m.digest, t("copy.what.digest")); } catch (e) { toast(e.message, "err"); }
        } },
        "-",
        { label: t("menu.uploadWithTag"), disabled: ro, action: () => openUpload(repo, ref) },
        { label: t("menu.copyToRegistry"), action: () => openCopy(repo, ref) },
        "-",
        { label: t("menu.deleteTag"), disabled: ro, action: () => confirmDeleteTag(repo, ref) },
      ]];
    }
    if (!v) return null;
    if (k === "platform") {
      const { digest, platform } = target.dataset;
      return [platform || shortDigest(digest), [
        { label: t("menu.openManifest"), hint: "Enter", action: () => openRef(v.repository, digest, v.reference) },
        { label: t("menu.downloadImageTar"), disabled: !platform, action: () => download("download/image", { repo: v.repository, ref: v.reference, platform }) },
        { label: t("btn.downloadManifest"), action: () => download("download/manifest", { repo: v.repository, ref: digest }) },
        "-",
        { label: t("btn.copyDigest"), action: () => copy(digest, t("copy.what.digest")) },
        { label: t("menu.copyPullCmd"), action: () => copy("docker pull " + pullRef(v.repository, digest), t("copy.what.pull")) },
        "-",
        { label: t("menu.deleteManifest"), disabled: ro, action: () => confirmDeleteManifest(v.repository, digest) },
      ]];
    }
    if (k === "layer" || k === "config") {
      const { digest, mediaType } = target.dataset;
      return [shortDigest(digest), [
        { label: k === "layer" ? t("menu.downloadLayer") : t("menu.downloadConfig"), action: () => download("download/blob", { repo: v.repository, digest, kind: k, mediaType }) },
        { label: t("btn.copyDigest"), action: () => copy(digest, t("copy.what.digest")) },
      ]];
    }
    return null;
  }

  function openMenuAt(target, x, y) {
    const spec = menuFor(target);
    if (!spec) return false;
    if (target.dataset.kind === "tag") {
      $("#tree").querySelectorAll(".selected").forEach((n) => n.classList.remove("selected"));
    }
    showMenu(x, y, spec[0], spec[1]);
    return true;
  }

  document.addEventListener("contextmenu", (e) => {
    const target = e.target.closest("[data-kind]");
    if (!target) return;
    let x = e.clientX, y = e.clientY;
    if (e.button !== 2 && !x && !y) { const r = target.getBoundingClientRect(); x = r.left + 24; y = r.bottom; } // клавиатура
    if (openMenuAt(target, x, y)) e.preventDefault();
  });

  // ---------------------------------------------------------------- события дерева

  $("#tree").addEventListener("click", (e) => {
    const row = e.target.closest(".row-item[data-kind]");
    if (!row) return;
    if (row.dataset.kind === "repo") toggleRepo(row.dataset.repo);
    else if (row.dataset.kind === "tag") openRef(row.dataset.repo, row.dataset.ref);
  });

  $("#tree").addEventListener("keydown", (e) => {
    const row = e.target.closest(".row-item[data-kind]");
    if (!row) return;
    const rows = [...$("#tree").querySelectorAll(".row-item[data-kind]")];
    const i = rows.indexOf(row);
    switch (e.key) {
      case "ArrowDown": e.preventDefault(); rows[i + 1]?.focus(); break;
      case "ArrowUp": e.preventDefault(); rows[i - 1]?.focus(); break;
      case "ArrowRight": if (row.dataset.kind === "repo") { e.preventDefault(); toggleRepo(row.dataset.repo, true); } break;
      case "ArrowLeft":
        e.preventDefault();
        if (row.dataset.kind === "repo") toggleRepo(row.dataset.repo, false);
        else focusRow(`.row-item.repo[data-repo="${CSS.escape(row.dataset.repo)}"]`);
        break;
      case "Enter": row.click(); break;
    }
  });

  // ---------------------------------------------------------------- фильтр и горячие клавиши

  let filterTimer = 0;
  $("#filter").addEventListener("input", (e) => {
    clearTimeout(filterTimer);
    filterTimer = setTimeout(() => { state.filter = e.target.value.trim().toLowerCase(); renderTree(); }, 120);
  });
  document.addEventListener("keydown", (e) => {
    const typing = /^(INPUT|SELECT|TEXTAREA)$/.test(document.activeElement?.tagName) ||
      $("#upload-dialog").open || $("#pull-dialog").open || $("#copy-dialog").open || $("#delete-dialog").open ||
      $("#gc-dialog").open;
    if (typing) { if (e.key === "Escape" && document.activeElement === $("#filter")) $("#filter").blur(); return; }
    if (e.key === "/") { e.preventDefault(); $("#filter").focus(); }
    else if (e.ctrlKey || e.metaKey || e.altKey) return;
    else if (e.key === "r" || e.key === "R") { e.preventDefault(); loadCatalog(); }
    else if ((e.key === "u" || e.key === "U") && !currentReg()?.readOnly) { e.preventDefault(); openUpload(); }
    else if (e.key === "i" || e.key === "I") { e.preventDefault(); openPull(); }
  });
  $("#btn-refresh").addEventListener("click", () => { state.tags.clear(); loadCatalog(); ping(); });
  $("#registry").addEventListener("change", (e) => selectRegistry(e.target.value));

  // ---------------------------------------------------------------- разделитель панелей

  (() => {
    const sp = $("#splitter");
    const setW = (w) => {
      w = Math.max(200, Math.min(w, window.innerWidth - 320));
      document.documentElement.style.setProperty("--list-w", w + "px");
      return w;
    };
    const saved = parseInt(store.get("listWidth", ""), 10);
    if (saved) setW(saved);
    sp.addEventListener("pointerdown", (e) => {
      sp.setPointerCapture(e.pointerId);
      const move = (ev) => setW(ev.clientX);
      const up = (ev) => {
        sp.removeEventListener("pointermove", move);
        sp.removeEventListener("pointerup", up);
        store.set("listWidth", String(setW(ev.clientX)));
      };
      sp.addEventListener("pointermove", move);
      sp.addEventListener("pointerup", up);
    });
    sp.addEventListener("keydown", (e) => {
      const cur = $(".list-pane").getBoundingClientRect().width;
      if (e.key === "ArrowLeft") store.set("listWidth", String(setW(cur - 20)));
      if (e.key === "ArrowRight") store.set("listWidth", String(setW(cur + 20)));
    });
  })();

  // ---------------------------------------------------------------- загрузка образа

  const dlg = $("#upload-dialog");
  let xhr = null;

  function openUpload(repo, tag) {
    if (currentReg()?.readOnly) return;
    $("#up-registry").value = state.registry;
    $("#up-repo").value = repo || state.selected?.repo || "";
    $("#up-tag").value = tag || "";
    $("#up-file").value = "";
    $("#up-source").value = "";
    $("#up-platform").value = "";
    $("#up-message").textContent = "";
    $("#up-progress").classList.add("hidden");
    $("#up-submit").disabled = false;
    dlg.showModal();
    (repo ? $("#up-file") : $("#up-repo")).focus();
  }
  $("#btn-upload").addEventListener("click", () => openUpload());
  $("#btn-pull").addEventListener("click", () => openPull());
  $("#up-cancel").addEventListener("click", () => { if (xhr) xhr.abort(); dlg.close(); });
  dlg.addEventListener("cancel", () => { if (xhr) xhr.abort(); });

  $("#upload-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const file = $("#up-file").files[0];
    const repo = $("#up-repo").value.trim();
    const tag = $("#up-tag").value.trim();
    const msg = $("#up-message");
    if (!file || !repo || !tag) return;
    const max = state.info?.maxUploadSize || 0;
    if (max && file.size > max) { msg.textContent = t("upload.fileTooLarge", { size: fmtSize(max) }); return; }
    const url = new URL(regPath("upload"), location.origin);
    url.searchParams.set("repo", repo);
    url.searchParams.set("tag", tag);
    const src = $("#up-source").value.trim(), plat = $("#up-platform").value.trim();
    if (src) url.searchParams.set("source", src);
    if (plat) url.searchParams.set("platform", plat);

    const prog = $("#up-progress");
    prog.classList.remove("hidden");
    prog.value = 0;
    $("#up-submit").disabled = true;
    msg.textContent = t("upload.sending");
    xhr = new XMLHttpRequest();
    xhr.open("POST", url.toString());
    xhr.setRequestHeader("X-Regpanel-Request", "1");
    xhr.setRequestHeader("Content-Type", "application/x-tar");
    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable) {
        prog.value = (ev.loaded / ev.total) * 100;
        if (ev.loaded === ev.total) { prog.removeAttribute("value"); msg.textContent = t("upload.pushingLayers"); }
      }
    };
    xhr.onload = () => {
      let body = null;
      const st = `${xhr.status} ${xhr.statusText}`;
      try { body = JSON.parse(xhr.responseText); } catch { /* */ }
      xhr = null;
      $("#up-submit").disabled = false;
      if (prog.hasAttribute("value") === false) prog.value = 100;
      if (body && !body.error && String(body.digest || "").length) {
        dlg.close();
        toast(t("toast.uploaded", {
          ref: body.reference, digest: shortDigest(body.digest),
          pushed: body.blobsPushed, skipped: body.blobsSkipped,
        }), "ok");
        state.tags.delete(repo);
        state.expanded.add(repo);
        loadCatalog().then(() => loadTags(repo, true)).then(() => openRef(repo, tag));
      } else {
        msg.textContent = t("error.prefix", { msg: (body && body.error) || st });
      }
    };
    xhr.onerror = () => { xhr = null; $("#up-submit").disabled = false; msg.textContent = t("upload.networkError"); };
    xhr.onabort = () => { xhr = null; toast(t("toast.uploadCancelled")); };
    xhr.send(file);
  });

  // ---------------------------------------------------------------- копирование

  const copyDlg = $("#copy-dialog");

  function openCopy(repo, ref) {
    const regs = state.info?.registries || [];
    const sel = $("#copy-target");
    sel.textContent = "";
    for (const r of regs) {
      const opt = el("option");
      opt.value = r.name;
      opt.textContent = r.name + (r.readOnly ? t("copy.readOnlySuffix") : "");
      sel.appendChild(opt);
    }
    const other = regs.find((r) => r.name !== state.registry && !r.readOnly);
    sel.value = (other || regs.find((r) => r.name === state.registry) || regs[0])?.name || "";
    copyDlg.dataset.repo = repo;
    copyDlg.dataset.ref = ref;
    $("#copy-source").value = `${state.registry}/${repo}${isDigest(ref) ? "@" : ":"}${ref}`;
    $("#copy-repo").value = repo;
    $("#copy-tag").value = isDigest(ref) ? "" : ref;
    $("#copy-platform").value = "";
    $("#copy-message").textContent = "";
    $("#copy-submit").disabled = false;
    copyDlg.showModal();
    $("#copy-target").focus();
  }
  $("#copy-cancel").addEventListener("click", () => copyDlg.close());
  let copyActive = null;
  const copyAbort = () => { if (copyActive) { copyActive.abort(); copyActive = null; } };
  copyDlg.addEventListener("cancel", (e) => { e.preventDefault(); copyAbort(); copyDlg.close(); });

  $("#copy-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const target = $("#copy-target").value;
    const repo = $("#copy-repo").value.trim();
    const dstTag = $("#copy-tag").value.trim();
    const platform = $("#copy-platform").value.trim();
    const msg = $("#copy-message");
    if (!target || !repo || !dstTag) { msg.textContent = t("copy.fillFields"); return; }
    const srcRepo = copyDlg.dataset.repo;
    const srcRef = copyDlg.dataset.ref;
    $("#copy-submit").disabled = true;
    $("#copy-cancel").textContent = t("btn.cancelAction");
    copyActive = runCopyPull({
      path: "copy",
      params: { repo: srcRepo, ref: srcRef, target, dstRepo: repo, dstTag, platform },
      message: msg,
      progress: $("#copy-progress"),
      onDone: (body) => {
        copyActive = null;
        copyDlg.close();
        toast(t("toast.copied", {
          target: body.target, digest: shortDigest(body.digest),
          pushed: body.blobsPushed, skipped: body.blobsSkipped,
        }), "ok");
        if (target === state.registry) {
          state.tags.delete(repo);
          loadCatalog().then(() => loadTags(repo, true));
        }
      },
    });
  });
  copyDlg.addEventListener("close", () => {
    copyAbort();
    $("#copy-submit").disabled = false;
    $("#copy-cancel").textContent = t("btn.cancel");
  });

  // ------------------------------------------------------- импорт извне (pull)

  const pullDlg = $("#pull-dialog");
  let pullEnabled = true; // server.externalRegistries.enabled

  // openPull открывает диалог импорта; repo предзаполняет целевой репозиторий.
  function openPull(repo) {
    if (!pullEnabled) { toast(t("pull.disabledToast"), "err"); return; }
    if (currentReg()?.readOnly) { toast(t("toast.readOnly"), "err"); return; }
    $("#pull-source").value = "";
    $("#pull-repo").value = repo ? repo : "";
    $("#pull-tag").value = "";
    $("#pull-username").value = "";
    $("#pull-password").value = "";
    $("#pull-token").value = "";
    $("#pull-platform").value = "";
    $("#pull-insecure").checked = false;
    $("#pull-message").textContent = "";
    $("#pull-submit").disabled = false;
    pullDlg.showModal();
    $("#pull-source").focus();
  }
  $("#pull-cancel").addEventListener("click", () => pullDlg.close());
  let pullActive = null;
  const pullAbort = () => { if (pullActive) { pullActive.abort(); pullActive = null; } };
  pullDlg.addEventListener("cancel", (e) => { e.preventDefault(); pullAbort(); pullDlg.close(); });

  $("#pull-form").addEventListener("submit", (e) => {
    e.preventDefault();
    const source = $("#pull-source").value.trim();
    const repo = $("#pull-repo").value.trim();
    const tag = $("#pull-tag").value.trim();
    const username = $("#pull-username").value.trim();
    const password = $("#pull-password").value;
    const token = $("#pull-token").value;
    const platform = $("#pull-platform").value.trim();
    const insecure = $("#pull-insecure").checked;
    const msg = $("#pull-message");
    if (!source || !repo) { msg.textContent = t("pull.fillFields"); return; }
    const payload = { source, repo, tag, platform, insecure };
    if (token) payload.token = token;
    else if (username || password) { payload.username = username; payload.password = password; }
    $("#pull-submit").disabled = true;
    $("#pull-cancel").textContent = t("btn.cancelAction");
    pullActive = runCopyPull({
      path: "pull",
      payload,
      message: msg,
      progress: $("#pull-progress"),
      onDone: (body) => {
        pullActive = null;
        pullDlg.close();
        toast(t("toast.imported", {
          target: body.target, digest: shortDigest(body.digest),
          pushed: body.blobsPushed, skipped: body.blobsSkipped,
        }), "ok");
        state.tags.delete(repo);
        state.expanded.add(repo);
        loadCatalog().then(() => loadTags(repo, true));
      },
    });
  });
  pullDlg.addEventListener("close", () => {
    pullAbort();
    $("#pull-submit").disabled = false;
    $("#pull-cancel").textContent = t("btn.cancel");
  });

  // ---------------------------------------------------------------- удаление

  const delDlg = $("#delete-dialog");
  let delAction = null;

  function confirmDelete(target, warning, action) {
    if (currentReg()?.readOnly) return;
    delAction = action;
    $("#del-target").textContent = target;
    $("#del-warning").textContent = warning;
    $("#del-submit").disabled = false;
    delDlg.showModal();
  }

  function confirmDeleteTag(repo, tag) {
    confirmDelete(
      `${repo}:${tag}`,
      t("delete.tagWarning"),
      async () => {
        await apiMutate("DELETE", "tag", { repo, tag });
        toast(t("toast.tagDeleted", { name: `${repo}:${tag}` }), "ok");
        afterDelete(repo, tag);
      },
    );
  }

  function confirmDeleteManifest(repo, digest) {
    confirmDelete(
      `${repo}@${digest}`,
      t("delete.manifestWarning"),
      async () => {
        await apiMutate("DELETE", "manifest", { repo, ref: digest });
        toast(t("toast.manifestDeleted", { name: `${repo}@${shortDigest(digest)}` }), "ok");
        afterDelete(repo, digest);
      },
    );
  }

  // После удаления обновляем каталог и теги; закрываем панель, если удалили выбранное.
  function afterDelete(repo, ref) {
    if (state.selected && state.selected.repo === repo &&
        (state.selected.ref === ref || state.parent === ref)) {
      state.selected = null;
      state.view = null;
      state.parent = null;
      renderEmptyDetails();
    }
    state.tags.delete(repo);
    state.expanded.add(repo);
    loadCatalog().then(() => loadTags(repo, true)).then(renderTree);
  }

  delDlg.addEventListener("cancel", () => { delAction = null; });
  $("#del-cancel").addEventListener("click", () => { delAction = null; delDlg.close(); });
  $("#delete-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    if (!delAction) { delDlg.close(); return; }
    const action = delAction;
    delAction = null;
    $("#del-submit").disabled = true;
    try {
      await action();
      delDlg.close();
    } catch (err) {
      $("#del-submit").disabled = false;
      toast(t("toast.deleteFailed", { msg: err.message }), "err");
    }
  });

  // ---------------------------------------------------------------- сборка мусора (Container API)

  const gcDlg = $("#gc-dialog");

  // openGC открывает диалог запуска GC; доступна только для реестров с containerAPI.
  function openGC() {
    if (currentReg()?.readOnly) { toast(t("toast.readOnly"), "err"); return; }
    $("#gc-untagged").checked = false;
    $("#gc-submit").disabled = false;
    gcDlg.showModal();
    $("#gc-untagged").focus();
  }
  $("#gc-cancel").addEventListener("click", () => gcDlg.close());

  // gcPost — POST с JSON-телом (apiMutate передаёт только query-параметры).
  async function gcPost(path, body) {
    const res = await fetch(regPath(path), {
      method: "POST",
      headers: { Accept: "application/json", "Content-Type": "application/json", "X-Regpanel-Request": "1" },
      credentials: "same-origin",
      body: JSON.stringify(body),
    });
    let data = null;
    try { data = await res.json(); } catch { /* не JSON */ }
    if (!res.ok) throw new Error((data && data.error) || `${res.status} ${res.statusText}`);
    return data;
  }

  gcDlg.addEventListener("submit", async (e) => {
    e.preventDefault();
    const deleteUntagged = $("#gc-untagged").checked;
    $("#gc-submit").disabled = true;
    try {
      const res = await gcPost("gc", { deleteUntagged });
      gcDlg.close();
      toast(t("toast.gcStarted", { untagged: res.deleteUntagged ? t("gc.untaggedText") : "" }), "ok");
    } catch (err) {
      $("#gc-submit").disabled = false;
      const busy = /already/i.test(err.message);
      toast(t(busy ? "toast.gcBusy" : "toast.gcFailed", { msg: err.message }), "err");
    }
  });

  // ---------------------------------------------------------------- старт

  async function init() {
    applyTheme(store.get("theme", "auto"));
    applyLang();
    applyStaticI18n();
    try {
      state.info = await api("/api/info");
    } catch (e) {
      toast(t("init.infoError", { msg: e.message }), "err");
      return;
    }
    const info = state.info;
    // Язык: выбор в браузере сильнее конфига; при отсутствии выбора — ui.language
    // (до первого содержательного рендера — перерисовать статику).
    if (store.get("lang", null) === null && LANGS.includes(info.language) && info.language !== lang) {
      lang = info.language;
      applyLang();
      applyStaticI18n();
    }
    pullEnabled = info.externalImport !== false;
    if (!pullEnabled) {
      $("#btn-pull").disabled = true;
      $("#btn-pull").title = t("pull.titleDisabled");
    }
    document.title = info.title;
    $("#title").textContent = info.title;
    $("#version").textContent = info.version ? (/^\d/.test(info.version.replace(/^v/, "")) ? "v" + info.version.replace(/^v/, "") : info.version) : "";
    $("#user").textContent = info.user ? t("user.prefix", { name: info.user }) : "";
    if (store.get("theme", null) === null) applyTheme(info.theme);
    const sel = $("#registry");
    sel.textContent = "";
    for (const r of info.registries) {
      const o = el("option", "", r.name + (r.readOnly ? t("reg.readOnlySuffix") : ""));
      o.value = r.name;
      o.title = r.url;
      sel.appendChild(o);
    }
    if (!info.registries.length) {
      renderEmptyDetails();
      $("#details").firstChild.textContent = t("init.noRegistries");
      return;
    }
    const saved = store.get("registry", "");
    const name = info.registries.some((r) => r.name === saved) ? saved : info.registries[0].name;
    sel.value = name;
    selectRegistry(name);
  }

  init();
})();
