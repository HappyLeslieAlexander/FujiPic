"use strict";

(function () {
  const messages = JSON.parse(document.querySelector('meta[name="fujipic-messages"]')?.content || "{}");
  function t(key, values = {}) {
    return (messages[key] || key).replace(/\{(\w+)\}/g, (match, name) => values[name] ?? match);
  }
  const csrf = document.querySelector('meta[name="csrf-token"]')?.content || "";
  const form = document.getElementById("upload-form");
  const input = document.getElementById("file-input");
  const dropzone = document.getElementById("dropzone");
  const statusList = document.getElementById("upload-status");
  const gallery = document.getElementById("gallery");

  document.addEventListener("submit", (e) => {
    // Bulk deletion has its own count-aware confirmation below.
    if (e.target.id === "bulk-image-delete") return;
    const message = e.submitter?.dataset.confirm || e.target.dataset.confirm;
    if (message && !confirm(message)) e.preventDefault();
  });

  const filters = document.getElementById("image-filters");
  const bulkDelete = document.getElementById("bulk-image-delete");
  if (filters && bulkDelete) {
    const boxes = Array.from(document.querySelectorAll('input[name="image"][form="bulk-image-delete"]'));
    const filterState = () => Array.from(filters.querySelectorAll('input[type="checkbox"]')).filter(b => b.checked).map(b => `${b.name}:${b.value}`).join("|");
    const initialFilters = filterState();
    const selectedButton = bulkDelete.querySelector('[value="selected"]');
    const allButton = bulkDelete.querySelector('[value="all"]');
    const update = () => {
      const count = boxes.filter(b => b.checked).length;
      const dirty = filterState() !== initialFilters;
      document.getElementById("admin-selected-count").textContent = t("已选 {count} 张", { count });
      document.getElementById("filter-unsaved").hidden = !dirty;
      selectedButton.disabled = dirty || count === 0;
      if (allButton) allButton.disabled = dirty;
    };
    for (const group of filters.querySelectorAll("[data-filter-group]")) {
      const search = group.querySelector("[data-filter-search]");
      const reset = group.querySelector("[data-filter-reset]");
      const selectAll = group.querySelector("[data-filter-all]");
      search.parentElement.hidden = false;
      reset.hidden = false;
      selectAll.hidden = false;
      search.addEventListener("keydown", (event) => {
        // Searching the option list must not implicitly submit the form.
        // Leave IME confirmation alone; apply server-side filters explicitly.
        if (event.key === "Enter" && !event.isComposing && event.keyCode !== 229) {
          event.preventDefault();
        }
      });
      search.addEventListener("input", () => {
        const query = search.value.toLocaleLowerCase().trim();
        for (const option of group.querySelectorAll(".filter-option")) {
          option.hidden = !option.textContent.toLocaleLowerCase().includes(query);
        }
      });
      reset.addEventListener("click", () => {
        group.querySelectorAll('input[type="checkbox"]').forEach(b => { b.checked = false; });
        if (!search.name) search.value = "";
        group.querySelectorAll(".filter-option").forEach(o => { o.hidden = false; });
        update();
      });
      selectAll.addEventListener("click", () => {
        // Select every rendered option, including locally hidden matches.
        // Server-side user search can return a partial list, so the label
        // explicitly says this selects the current list, not every account.
        group.querySelectorAll('input[type="checkbox"]').forEach(b => { b.checked = true; });
        if (!search.name) search.value = "";
        group.querySelectorAll(".filter-option").forEach(o => { o.hidden = false; });
        update();
      });
    }
    filters.addEventListener("change", update);
    boxes.forEach(b => b.addEventListener("change", update));
    bulkDelete.addEventListener("submit", (e) => {
      const all = e.submitter?.value === "all";
      const count = all ? Number(bulkDelete.dataset.count) : boxes.filter(b => b.checked).length;
      if (filterState() !== initialFilters || !count) { e.preventDefault(); return; }
      const message = all
        ? t("确定删除全部 {count} 张筛选结果（包含其他分页）？此操作不可撤销。", { count })
        : t("确定删除选中的 {count} 张图片？此操作不可撤销。", { count });
      if (!confirm(message)) e.preventDefault();
    });
    update();
  }

  const unlimitedInvite = document.querySelector('form[action="/admin/invites"] [name="unlimited"]');
  if (unlimitedInvite) {
    const syncInviteLimit = () => {
      unlimitedInvite.form.elements.namedItem("max_uses").disabled = unlimitedInvite.checked;
    };
    unlimitedInvite.addEventListener("change", syncInviteLimit);
    syncInviteLimit();
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function status(name) {
    if (!statusList) return null;
    const li = el("li");
    const label = el("span", "", name);
    const state = el("span", "muted", t("等待中"));
    li.append(label, state);
    statusList.append(li);
    return { li, state };
  }

  function setStatus(row, text, cls) {
    if (!row) return;
    row.state.textContent = text;
    row.state.className = cls || "muted";
  }

  function buildCard(img) {
    if (!img || typeof img.id !== "string" || !img.id) return null;
    const figure = el("figure", "thumb");
    figure.dataset.id = img.id;
    const pending = img.processing_state && img.processing_state !== "ready";
    const displayURL = img.preview_url || (pending ? "" : img.url);
    let media;
    if (displayURL) {
      const link = el("a");
      link.href = displayURL;
      link.target = "_blank";
      link.rel = "noopener";
      const image = el("img");
      image.src = img.thumbnail_url || displayURL;
      image.alt = img.name || "";
      image.loading = "lazy";
      link.append(image);
      media = link;
    } else {
      const reason = {quota: "预览空间不足，请释放配额后重试。", capacity: "存储桶空间不足，请联系管理员。", unsupported: "此文件无法生成预览，仍可下载原图。"}[img.preview_failure];
      const empty = el("p", "empty", t(img.processing_state === "failed" ? reason || "预览失败，原图仍可下载" : "预览处理中"));
      if (img.processing_state) empty.dataset.mediaState = img.processing_state;
      media = empty;
    }
    const caption = el("figcaption");
    const name = el("span", "name", img.name || "image");
    name.title = img.name || "";
    const meta = el("span", "meta", `${img.width}×${img.height} · ${formatBytes(img.size)} · ${t("刚刚")}`);
    const actions = el("div", "actions");
    const original = el("a", "", t("下载原图"));
    original.href = img.original_url || img.url;
    original.target = "_blank";
    original.rel = "noopener";
    function addPair(label, url) {
      const pair = el("fieldset", "copy-pair");
      const link = copyButton(t("链接"), url);
      const markdown = copyButton("Markdown", markdownFor(img.name, url));
      link.title = markdown.title = url;
      pair.append(el("legend", "", label), link, markdown);
      actions.append(pair);
    }
    if (displayURL) addPair(t("复制"), displayURL);
    for (const url of pending ? [] : img.alternate_urls || []) addPair(t("中国大陆优化"), url);
    const footer = el("div", "card-footer");
    footer.append(original, deleteButton(img.id));
    if (img.preview_retryable) {
      const form = el("form");
      form.method = "post";
      form.action = `/images/${encodeURIComponent(img.id)}/preview/retry`;
      const token = el("input");
      token.type = "hidden";
      token.name = "csrf";
      token.value = csrf;
      form.append(token, el("button", "", t("重试预览")));
      footer.append(form);
    }
    actions.append(footer);
    caption.append(name, meta, actions);
    figure.append(media, caption);
    return figure;
  }

  function prependCard(img) {
    if (!gallery || !img || !img.id) return false;
    if (gallery.querySelector(`figure[data-id="${CSS.escape(img.id)}"]`)) {
      return false;
    }
    const figure = buildCard(img);
    if (!figure) return false;
    document.getElementById("gallery-empty")?.remove();
    gallery.prepend(figure);
    const pending = img.processing_state && img.processing_state !== "ready";
    if (pending && img.processing_state !== "failed") watchPreview(img.id);
    return true;
  }

  // Poll pending preview cards on the current page: use one list request for
  // recent uploads, then bounded round-robin single-image checks for older
  // pages so we stay well within the 300 req/min API read budget.
  const MAX_PREVIEW_CHECKS = 60;
  const MAX_DIRECT_PREVIEW_POLLS = 8;
  const PREVIEW_POLL_MS = 10000;
  const pendingPreviews = new Set();
  const offTop100 = new Set();
  let previewTimer = null;
  let previewChecks = 0;

  function schedulePreviewCheck(delay = PREVIEW_POLL_MS) {
    if (!previewTimer && pendingPreviews.size && previewChecks < MAX_PREVIEW_CHECKS) {
      previewTimer = setTimeout(checkPreviews, delay);
    }
  }

  function watchPreview(id) {
    if (!id) return;
    if (!pendingPreviews.has(id)) {
      previewChecks = 0;
      offTop100.delete(id);
    }
    pendingPreviews.add(id);
    schedulePreviewCheck();
  }

  function parseRetryAfterMs(resp) {
    const raw = resp.headers?.get?.("Retry-After");
    const secs = Number.parseInt(raw, 10);
    if (Number.isFinite(secs) && secs > 0) {
      return Math.max(PREVIEW_POLL_MS, secs * 1000);
    }
    return PREVIEW_POLL_MS;
  }

  function applyPreviewUpdate(img) {
    if (!img || !img.id) return false;
    if (img.processing_state !== "ready" && img.processing_state !== "failed") {
      return false;
    }
    const card = gallery?.querySelector(`figure[data-id="${CSS.escape(img.id)}"]`);
    pendingPreviews.delete(img.id);
    offTop100.delete(img.id);
    if (!card) return true;
    const replacement = buildCard(img);
    if (replacement) card.replaceWith(replacement);
    return true;
  }

  async function checkPreviews() {
    previewTimer = null;
    for (const id of Array.from(pendingPreviews)) {
      if (!gallery?.querySelector(`figure[data-id="${CSS.escape(id)}"]`)) {
        pendingPreviews.delete(id);
        offTop100.delete(id);
      }
    }
    if (!pendingPreviews.size) {
      previewChecks = 0;
      return;
    }

    let nextDelay = PREVIEW_POLL_MS;
    let countedCheck = false;
    let authStopped = false;
    let rateLimited = false;

    const topCandidates = [];
    const directCandidates = [];
    for (const id of pendingPreviews) {
      if (offTop100.has(id)) directCandidates.push(id);
      else topCandidates.push(id);
    }

    try {
      if (topCandidates.length > 0) {
        const resp = await fetch("/api/v1/images?limit=100", { headers: { Accept: "application/json" } });
        if (resp.status === 401 || resp.status === 403) {
          authStopped = true;
        } else if (resp.status === 429) {
          rateLimited = true;
          nextDelay = parseRetryAfterMs(resp);
        } else if (resp.ok) {
          countedCheck = true;
          const data = await resp.json();
          const byID = new Map();
          for (const img of data?.items || []) {
            if (img && img.id) byID.set(img.id, img);
          }
          for (const id of topCandidates) {
            const img = byID.get(id);
            if (img) {
              applyPreviewUpdate(img);
            } else if (data?.next_cursor) {
              offTop100.add(id);
              directCandidates.push(id);
            } else {
              pendingPreviews.delete(id);
              offTop100.delete(id);
            }
          }
        } else {
          countedCheck = true;
        }
      }

      if (!authStopped && !rateLimited && directCandidates.length > 0) {
        const batch = directCandidates.slice(0, MAX_DIRECT_PREVIEW_POLLS);
        for (const id of batch) {
          const resp = await fetch(`/api/v1/images/${encodeURIComponent(id)}`, {
            headers: { Accept: "application/json" },
          });
          if (resp.status === 401 || resp.status === 403) {
            authStopped = true;
            break;
          }
          if (resp.status === 429) {
            rateLimited = true;
            nextDelay = parseRetryAfterMs(resp);
            break;
          }
          countedCheck = true;
          if (resp.status === 404) {
            pendingPreviews.delete(id);
            offTop100.delete(id);
            continue;
          }
          if (resp.ok) {
            const img = await resp.json();
            if (!applyPreviewUpdate(img)) {
              if (pendingPreviews.has(id)) {
                pendingPreviews.delete(id);
                pendingPreviews.add(id);
              }
            }
          } else if (pendingPreviews.has(id)) {
            pendingPreviews.delete(id);
            pendingPreviews.add(id);
          }
        }
      }
    } catch (_) {
      countedCheck = true;
    }

    if (authStopped) {
      pendingPreviews.clear();
      offTop100.clear();
      previewChecks = 0;
      return;
    }
    if (countedCheck && !rateLimited) {
      previewChecks++;
    }
    if (!pendingPreviews.size) {
      previewChecks = 0;
      return;
    }
    if (!previewTimer && previewChecks >= MAX_PREVIEW_CHECKS) {
      pendingPreviews.clear();
      offTop100.clear();
      previewChecks = 0;
      return;
    }
    schedulePreviewCheck(nextDelay);
  }
  for (const state of document.querySelectorAll('#gallery [data-media-state="pending"], #gallery [data-media-state="processing"]')) {
    watchPreview(state.closest('figure').dataset.id);
  }

  function adjustImageCount(delta) {
    const node = document.getElementById("image-count");
    if (!node) return;
    const current = Number.parseInt(node.textContent, 10) || 0;
    node.textContent = String(Math.max(0, current + delta));
  }

  // API names are display-normalized; match the server's Markdown alt escaping.
  function markdownFor(name, url) {
    const alt = (name || "image").replace(/[\\\[\]`<>&]/g, c => ({'<': '&lt;', '>': '&gt;', '&': '&amp;'}[c] || '\\' + c));
    return `![${alt}](${url})`;
  }

  function copyButton(label, text) {
    const b = el("button", "", label);
    b.type = "button";
    b.dataset.copy = text;
    return b;
  }

  function deleteButton(id) {
    const b = el("button", "danger", t("删除"));
    b.type = "button";
    b.dataset.delete = id;
    return b;
  }

  function formatBytes(n) {
    if (!Number.isFinite(n)) return "";
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return `${n.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
  }

  function uploadFile(file) {
    const row = status(`${file.name} · ${formatBytes(file.size)}`);
    if (!row) return Promise.resolve();
    const progress = el("progress", "progress");
    progress.max = 100;
    progress.value = 0;
    row.li.append(progress);

    return new Promise((resolve) => {
      const xhr = new XMLHttpRequest();
      xhr.open("POST", "/api/v1/upload");
      xhr.setRequestHeader("X-CSRF-Token", csrf);
      xhr.setRequestHeader("Accept-Language", document.documentElement.lang);
      // FormData carries the Unicode filename. HTTP header values cannot
      // represent arbitrary Unicode (setRequestHeader throws for Chinese or
      // emoji names), so do not duplicate the filename in X-Filename.
      xhr.responseType = "json";
      xhr.upload.onprogress = (e) => {
        if (e.lengthComputable) {
          const pct = Math.round((e.loaded / e.total) * 100);
          progress.value = pct;
          setStatus(row, pct + "%");
        }
      };
      xhr.onload = () => {
        const body = xhr.response;
        const validImage = body && typeof body.id === "string" && body.id.length > 0 &&
          typeof body.url === "string" && body.url.length > 0;
        if ((xhr.status === 200 || xhr.status === 201) && validImage) {
          setStatus(row, t(body.deduplicated ? "已存在，返回原链接" : "上传成功"), "ok");
          progress.remove();
          const added = prependCard(body);
          if (!body.deduplicated && added) adjustImageCount(1);
          if (!added && body.processing_state && body.processing_state !== "ready" && body.processing_state !== "failed") {
            const existing = gallery?.querySelector(`figure[data-id="${CSS.escape(body.id)}"]`);
            if (existing) {
              previewChecks = 0;
              watchPreview(body.id);
            }
          }
          refreshMe();
        } else {
          const msg = body?.error?.message || t("失败（HTTP {status}）", { status: xhr.status });
          setStatus(row, msg, "err");
          progress.remove();
        }
        resolve();
      };
      xhr.onerror = () => {
        setStatus(row, t("网络错误"), "err");
        progress.remove();
        resolve();
      };
      const data = new FormData();
      data.append("file", file, file.name);
      xhr.send(data);
    });
  }

  async function uploadFiles(files) {
    // File.type is supplied by the OS. Use the picker's extension list as
    // another hint; only the server decides whether the bytes are valid.
    const extensions = new Set(input.accept.toLowerCase().split(",").map(s => s.trim()));
    for (const file of Array.from(files || [])) {
      const suffix = file.name.match(/\.[^.]+$/)?.[0].toLowerCase();
      if (file.type && !file.type.startsWith("image/") && !extensions.has(suffix)) {
        setStatus(status(file.name), t("请选择受支持的图片文件。"), "err");
        continue;
      }
      await uploadFile(file);
    }
  }

  async function refreshMe() {
    try {
      const resp = await fetch("/api/v1/me", { headers: { "Accept": "application/json" } });
      if (!resp.ok) return;
      const me = await resp.json();
      const quota = document.querySelector(".quota");
      if (quota) {
        quota.querySelector("span").textContent = `${formatBytes(me.used_bytes)} / ${formatBytes(me.quota_bytes)}`;
        const pct = me.quota_bytes ? Math.min(100, (me.used_bytes / me.quota_bytes) * 100) : 0;
        quota.querySelector(".bar").value = pct;
      }
    } catch (_) { /* ignore */ }
  }

  if (dropzone && input) {
    // Keep the native picker visible when JS is disabled or fails to load.
    input.hidden = true;
    dropzone.addEventListener("click", (e) => {
      if (e.target !== input) input.click();
    });
    dropzone.addEventListener("keydown", (e) => {
      if (e.key === "Enter" || e.key === " ") { e.preventDefault(); input.click(); }
    });
    input.addEventListener("change", () => {
      if (form && form.dataset.js === "1") {
        uploadFiles(input.files);
        input.value = "";
      }
    });
    ["dragenter", "dragover"].forEach((ev) =>
      dropzone.addEventListener(ev, (e) => { e.preventDefault(); dropzone.classList.add("dragover"); })
    );
    ["dragleave", "drop"].forEach((ev) =>
      dropzone.addEventListener(ev, (e) => { e.preventDefault(); dropzone.classList.remove("dragover"); })
    );
    dropzone.addEventListener("drop", (e) => uploadFiles(e.dataTransfer.files));
  }

  if (form) {
    form.dataset.js = "1";
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      if (input && input.files && input.files.length) {
        uploadFiles(input.files);
        input.value = "";
      } else {
        alert(t("请先选择图片。"));
      }
    });
  }

  document.addEventListener("paste", (e) => {
    if (!form) return;
    const files = Array.from(e.clipboardData?.files || []);
    if (files.length) {
      e.preventDefault();
      uploadFiles(files);
    }
  });

  const copyTimers = new WeakMap();
  document.addEventListener("click", async (e) => {
    const copy = e.target.closest("[data-copy]");
    if (copy) {
      const text = copy.dataset.copy;
      try {
        await navigator.clipboard.writeText(text);
      } catch (_) {
        const ta = document.createElement("textarea");
        ta.value = text;
        document.body.append(ta);
        ta.select();
        document.execCommand("copy");
        ta.remove();
      }
      clearTimeout(copyTimers.get(copy));
      copy.classList.add("is-copied");
      copy.dataset.copiedLabel = t("已复制");
      copy.setAttribute("aria-label", t("{label}，已复制", { label: copy.textContent }));
      copyTimers.set(copy, setTimeout(() => {
        copy.classList.remove("is-copied");
        copy.removeAttribute("aria-label");
        copyTimers.delete(copy);
      }, 1200));
      return;
    }

    const del = e.target.closest("[data-delete]");
    if (del) {
      const id = del.dataset.delete;
      if (!confirm(t("删除这张图片？CDN 缓存刷新可能需要一点时间。"))) return;
      del.disabled = true;
      try {
        const resp = await fetch(`/api/v1/images/${encodeURIComponent(id)}`, {
          method: "DELETE",
          headers: { "X-CSRF-Token": csrf, "Accept-Language": document.documentElement.lang },
        });
        if (resp.ok || resp.status === 204) {
          const card = document.querySelector(`figure[data-id="${CSS.escape(id)}"]`);
          if (card) {
            card.remove();
            adjustImageCount(-1);
          }
          pendingPreviews.delete(id);
          offTop100.delete(id);
          refreshMe();
          if (gallery && !gallery.querySelector("figure")) {
            const empty = el("p", "empty", t("还没有图片，上传第一张吧。"));
            empty.id = "gallery-empty";
            gallery.append(empty);
          }
        } else {
          const body = await resp.json().catch(() => null);
          alert(body?.error?.message || t("删除失败（HTTP {status}）", { status: resp.status }));
          del.disabled = false;
        }
      } catch (_) {
        alert(t("网络错误，删除失败。"));
        del.disabled = false;
      }
    }
  });

  document.getElementById("refresh-gallery")?.addEventListener("click", () => location.reload());
})();
