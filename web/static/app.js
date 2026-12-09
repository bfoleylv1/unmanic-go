/* unmanic-go UI helpers: drawer, modal, bulk actions, settings, toasts. */
(function () {
  "use strict";

  async function postJSON(url, body) {
    const res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: body === undefined ? "{}" : JSON.stringify(body),
    });
    let data = null;
    try { data = await res.json(); } catch (e) { /* ignore */ }
    if (!res.ok) {
      throw new Error((data && data.error) || res.statusText);
    }
    return data;
  }

  window.postJSON = postJSON;

  // tempDirHTML renders the transcode scratch location and RAM-disk status
  // returned by /api/setup/ffmpeg.
  function tempDirHTML(res) {
    if (!res || !res.transcode_temp_dir) {
      return '<span class="pill amber">no writable scratch dir</span>';
    }
    const ram = res.transcode_temp_is_ramdisk
      ? '<span class="pill green">RAM disk</span>'
      : '<span class="pill amber">disk (not RAM)</span>';
    let gb = "";
    if (typeof res.transcode_temp_free_gb === "number") {
      gb = ' <span class="muted small">' + res.transcode_temp_free_gb.toFixed(1) + " GB free</span>";
    }
    return ram + ' <span class="mono small">' + res.transcode_temp_dir + "</span>" + gb;
  }
  window.tempDirHTML = tempDirHTML;

  window.toast = function (msg, kind) {
    let el = document.querySelector(".toast");
    if (!el) {
      el = document.createElement("div");
      el.className = "toast";
      document.body.appendChild(el);
    }
    el.textContent = msg;
    el.className = "toast show " + (kind || "");
    clearTimeout(el._t);
    el._t = setTimeout(function () { el.classList.remove("show"); }, 3200);
  };

  /* ---------- drawer ---------- */
  window.openDrawer = function (url) {
    const d = document.getElementById("detail-drawer");
    if (!d) return;
    d.classList.add("open");
    d.innerHTML = '<div class="drawer-body"><span class="spin"></span> Loading…</div>';
    if (window.htmx) {
      window.htmx.ajax("GET", url, { target: "#detail-drawer", swap: "innerHTML" });
    }
  };
  window.closeDrawer = function () {
    const d = document.getElementById("detail-drawer");
    if (d) {
      d.classList.remove("open");
      setTimeout(function () { if (!d.classList.contains("open")) d.innerHTML = ""; }, 240);
    }
  };

  /* ---------- modal ---------- */
  window.openModal = function (url) {
    const m = document.getElementById("modal-root");
    if (!m) return;
    m.classList.add("open");
    m.innerHTML = '<div class="modal"><div class="modal-body" style="padding:30px;text-align:center"><span class="spin"></span> Searching indexers…</div></div>';
    if (window.htmx) {
      window.htmx.ajax("GET", url, { target: "#modal-root", swap: "innerHTML" });
    }
  };
  window.closeModal = function () {
    const m = document.getElementById("modal-root");
    if (m) {
      m.classList.remove("open");
      m.innerHTML = "";
    }
  };

  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape") { window.closeDrawer(); window.closeModal(); }
  });

  /* ---------- wanted actions ---------- */
  window.wantedAction = async function (id, action, extra) {
    try {
      await postJSON("/api/wanted/" + id + "/" + action, extra || {});
      window.toast("Action started: " + action, "ok");
      if (window.htmx) {
        window.htmx.ajax("GET", location.pathname + location.search,
          { target: "#main-viewport", swap: "innerHTML" });
      }
    } catch (e) {
      window.toast(e.message, "err");
    }
  };

  window.grabRelease = async function (id, guid, btn) {
    if (btn) btn.disabled = true;
    try {
      await postJSON("/api/wanted/" + id + "/grab", { guid: guid });
      window.toast("Release sent to SABnzbd", "ok");
      window.closeModal();
    } catch (e) {
      window.toast(e.message, "err");
      if (btn) btn.disabled = false;
    }
  };

  /* ---------- selection / bulk ---------- */
  window.toggleAll = function (checked) {
    document.querySelectorAll(".row-check").forEach(function (cb) { cb.checked = checked; });
    updateSelCount();
  };
  function selectedIds() {
    return Array.from(document.querySelectorAll(".row-check:checked")).map(function (cb) {
      return parseInt(cb.value, 10);
    });
  }
  function updateSelCount() {
    const el = document.getElementById("sel-count");
    const n = selectedIds().length;
    if (el) el.textContent = n + " selected";
  }
  document.addEventListener("change", function (e) {
    if (e.target && e.target.classList.contains("row-check")) updateSelCount();
  });
  window.updateSelCount = updateSelCount;

  window.bulkAction = async function (action) {
    const ids = selectedIds();
    if (!ids.length) { window.toast("Select some items first", "err"); return; }
    try {
      const res = await postJSON("/api/wanted/bulk", { ids: ids, action: action });
      window.toast((res.affected || ids.length) + " item(s) updated", "ok");
      if (window.htmx) {
        window.htmx.ajax("GET", location.pathname + location.search,
          { target: "#main-viewport", swap: "innerHTML" });
      }
    } catch (e) {
      window.toast(e.message, "err");
    }
  };

  /* ---------- pipeline controls ---------- */
  window.syncNow = async function () {
    try { await postJSON("/api/sync"); window.toast("Seerr sync triggered", "ok"); }
    catch (e) { window.toast(e.message, "err"); }
  };
  window.searchAll = async function () {
    try { await postJSON("/api/search"); window.toast("Wanted search triggered", "ok"); }
    catch (e) { window.toast(e.message, "err"); }
  };
  window.togglePause = async function (btn) {
    const resume = btn && btn.dataset.paused === "true";
    try {
      const res = await postJSON(resume ? "/api/workers/resume" : "/api/workers/pause");
      if (btn) {
        btn.dataset.paused = res.paused ? "true" : "false";
        btn.textContent = res.paused ? "Resume Workers" : "Pause Workers";
      }
      window.toast(res.paused ? "Pipeline paused" : "Pipeline resumed", "ok");
    } catch (e) { window.toast(e.message, "err"); }
  };

  window.cancelJob = async function (id) {
    try { await postJSON("/api/workers/" + id + "/cancel"); window.toast("Cancel requested", "ok"); }
    catch (e) { window.toast(e.message, "err"); }
  };
  window.scanLibrary = async function (btn) {
    if (btn) btn.disabled = true;
    try {
      await postJSON("/api/library/scan", {});
      window.toast("Library scan started", "ok");
      const out = document.getElementById("library-scan-result");
      if (out) out.textContent = "scan running…";
    } catch (e) {
      window.toast(e.message, "err");
    } finally {
      if (btn) btn.disabled = false;
    }
  };
  window.blacklistNzo = async function (nzo) {
    try { await postJSON("/api/queue/sab/" + encodeURIComponent(nzo) + "/blacklist"); window.toast("Removed & blacklisted", "ok"); }
    catch (e) { window.toast(e.message, "err"); }
  };

  /* ---------- settings ---------- */
  function coerce(input) {
    if (input.dataset.list === "1") {
      return input.value.split(",").map(function (s) { return s.trim(); }).filter(Boolean);
    }
    if (input.type === "checkbox") {
      return input.checked;
    }
    if (input.type === "number" || input.type === "range" || input.dataset.num === "1") {
      const v = parseFloat(input.value);
      return isNaN(v) ? 0 : v;
    }
    return input.value;
  }

  window.saveSettings = async function (ev) {
    if (ev) ev.preventDefault();
    const form = document.getElementById("settings-form");
    if (!form) return;
    const payload = {};
    form.querySelectorAll("[name]").forEach(function (input) {
      payload[input.name] = coerce(input);
    });
    if (document.getElementById("lib-rows")) {
      payload.libraries = collectLibraries();
    }
    try {
      await postJSON("/api/config", payload);
      window.toast("Configuration saved", "ok");
    } catch (e) {
      window.toast(e.message, "err");
    }
  };

  function settingsValue(name) {
    const form = document.getElementById("settings-form");
    if (!form) return "";
    const el = form.querySelector('[name="' + name + '"]');
    return el ? el.value : "";
  }

  window.testService = async function (svc, btn) {
    const out = document.getElementById("test-" + svc);
    if (out) out.innerHTML = '<span class="spin"></span>';
    let body = {};
    if (svc === "seerr") body = { url: settingsValue("seerr_url"), api_key: settingsValue("seerr_api_key") };
    else if (svc === "prowlarr") body = { url: settingsValue("prowlarr_url"), api_key: settingsValue("prowlarr_api_key") };
    else if (svc === "sabnzbd") body = { url: settingsValue("sabnzbd_url"), api_key: settingsValue("sabnzbd_api_key") };
    else if (svc === "jellyfin") body = { url: settingsValue("jellyfin_url"), token: settingsValue("jellyfin_token") };
    try {
      const res = await postJSON("/api/test/" + svc, body);
      if (out) out.innerHTML = res.ok
        ? '<span class="pill green">OK</span>'
        : '<span class="pill red">' + (res.error || "failed") + '</span>';
      if (!res.ok && out) out.title = res.error || "";
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
    }
  };

  window.detectFfmpegSettings = async function (btn) {
    const out = document.getElementById("ffmpeg-info-settings");
    if (out) out.innerHTML = '<span class="spin"></span> probing…';
    if (btn) btn.disabled = true;
    try {
      const res = await getJSON("/api/setup/ffmpeg?ffmpeg_path=" + encodeURIComponent(settingsValue("ffmpeg_path")) +
        "&ffprobe_path=" + encodeURIComponent(settingsValue("ffprobe_path")) +
        "&transcode_temp_dir=" + encodeURIComponent(settingsValue("transcode_temp_dir")));
      if (out) {
        out.innerHTML = (res.ffmpeg_ok ? '<span class="pill green">ffmpeg</span>' : '<span class="pill red">ffmpeg missing</span>') +
          " " + (res.ffprobe_ok ? '<span class="pill green">ffprobe</span>' : '<span class="pill red">ffprobe missing</span>') +
          "<br>" + (res.libx264 ? '<span class="pill green">libx264</span>' : '<span class="pill amber">no libx264</span>') +
          " " + (res.libx265 ? '<span class="pill green">libx265</span>' : '<span class="pill amber">no libx265</span>') +
          " " + (res.aac ? '<span class="pill green">aac</span>' : '<span class="pill amber">no aac</span>') +
          "<br>" + tempDirHTML(res);
      }
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
    } finally {
      if (btn) btn.disabled = false;
    }
  };

  window.previewSettingsNaming = async function (btn) {
    const out = document.getElementById("settings-naming-preview");
    const note = document.getElementById("settings-naming-note");
    const movie = document.getElementById("settings-movie-template");
    const tv = document.getElementById("settings-tv-template");
    if (!out || !movie || !tv) return;
    if (btn) btn.disabled = true;
    try {
      const qs = function (p) {
        return Object.keys(p).map(function (k) {
          return encodeURIComponent(k) + "=" + encodeURIComponent(p[k] == null ? "" : p[k]);
        }).join("&");
      };
      const [m, t] = await Promise.all([
        getJSON("/api/naming/preview?" + qs({ media: "movie", template: movie.value, title: "Dune", year: "2021" })),
        getJSON("/api/naming/preview?" + qs({
          media: "tv", template: tv.value, title: "The Expanse",
          season: "2", episode: "5", episode_title: "Home",
        })),
      ]);
      out.textContent = "MOVIE  " + m.full + "\nTV     " + t.full;
      const warns = (m.warnings || []).concat(t.warnings || []);
      if (note) {
        note.innerHTML = warns.length ? warns.map(function (w) { return '<span class="warn">' + w + "</span>"; }).join(" ") : "";
      }
    } catch (e) {
      out.textContent = e.message;
    } finally {
      if (btn) btn.disabled = false;
    }
  };

  window.refreshTab = function () {
    if (window.htmx) {
      const active = document.querySelector(".nav a.active");
      if (active) {
        window.htmx.ajax("GET", active.getAttribute("hx-get") || "/ui/tab/dashboard",
          { target: "#main-viewport", swap: "innerHTML" });
      }
    }
  };

  /* =====================================================================
     Setup wizard
     ===================================================================== */
  async function getJSON(url) {
    const res = await fetch(url, { headers: { "Accept": "application/json" } });
    if (!res.ok) throw new Error(res.statusText);
    return res.json();
  }

  function webhookURL() {
    let base = location.origin + "/webhook/seerr";
    const tok = document.querySelector('[data-panel="2"] [name="webhook_token"]');
    if (tok && tok.value.trim()) base += "?token=" + encodeURIComponent(tok.value.trim());
    return base;
  }

  window.copyWebhook = function () {
    const url = webhookURL();
    if (navigator.clipboard) navigator.clipboard.writeText(url);
    window.toast("Webhook URL copied", "ok");
  };

  window.wizardGo = function (n) {
    n = parseInt(n, 10) || 1;
    document.querySelectorAll(".wizard-panel").forEach(function (p) {
      p.hidden = parseInt(p.dataset.panel, 10) !== n;
    });
    document.querySelectorAll("#setup-steps li").forEach(function (li) {
      li.classList.toggle("active", parseInt(li.dataset.goto, 10) === n);
    });
    window.__SETUP__ = window.__SETUP__ || {};
    window.__SETUP__.step = n;
    const back = document.getElementById("wizard-back");
    const next = document.getElementById("wizard-next");
    const fin = document.getElementById("wizard-finish");
    const hint = document.getElementById("wizard-hint");
    if (back) back.disabled = n <= 1;
    if (next) next.hidden = n >= 9;
    if (fin) fin.hidden = n < 9;
    if (hint) hint.textContent = n >= 9 ? "Review and finish" : "Step " + n + " of 9";
    if (n === 8) updateNamingPreview();
    if (n === 9) refreshSetupSummary();
    window.scrollTo({ top: 0, behavior: "smooth" });
  };

  window.wizardBack = function () { window.wizardGo((window.__SETUP__.step || 1) - 1); };

  function collectLibraries() {
    return Array.from(document.querySelectorAll("#lib-rows .lib-row")).map(function (tr) {
      return {
        name: tr.querySelector(".lib-name").value.trim(),
        media_type: tr.querySelector(".lib-type").value,
        path: tr.querySelector(".lib-path").value.trim(),
        default: tr.querySelector(".lib-default").checked,
      };
    }).filter(function (l) { return l.path; });
  }

  async function saveWizardStep(n) {
    const panel = document.querySelector('[data-panel="' + n + '"]');
    if (!panel) return;
    const payload = {};
    panel.querySelectorAll("[name]").forEach(function (input) {
      payload[input.name] = coerce(input);
    });
    if (n === 6) payload.libraries = collectLibraries();
    await postJSON("/api/config", payload);
  }

  window.wizardNext = async function () {
    const n = window.__SETUP__.step || 1;
    const btn = document.getElementById("wizard-next");
    if (btn) btn.disabled = true;
    try {
      if (n >= 2 && n <= 8) await saveWizardStep(n);
      window.wizardGo(n + 1);
    } catch (e) {
      window.toast(e.message, "err");
    } finally {
      if (btn) btn.disabled = false;
    }
  };

  window.wizardSkip = async function () {
    try {
      await postJSON("/api/setup/finish", {});
      location.href = "/";
    } catch (e) { window.toast(e.message, "err"); }
  };

  window.wizardFinish = async function () {
    const btn = document.getElementById("wizard-finish");
    if (btn) btn.disabled = true;
    try {
      await postJSON("/api/setup/finish", {});
      window.toast("Setup complete", "ok");
      location.href = "/";
    } catch (e) {
      window.toast(e.message, "err");
      if (btn) btn.disabled = false;
    }
  };

  window.addLibRow = function () {
    const tbody = document.getElementById("lib-rows");
    if (!tbody) return;
    const tr = document.createElement("tr");
    tr.className = "lib-row";
    tr.innerHTML =
      '<td><input class="lib-name" placeholder="Movies"></td>' +
      '<td><select class="lib-type"><option value="movie">Movies</option><option value="tv">TV</option></select></td>' +
      '<td><input class="lib-path mono" placeholder="/mnt/movies"></td>' +
      '<td><input type="checkbox" class="lib-default"></td>' +
      '<td><button type="button" class="btn btn-sm" onclick="testLibPath(this)">Check</button>' +
      ' <span class="path-result small"></span></td>' +
      '<td><button type="button" class="btn btn-sm btn-danger" onclick="removeLibRow(this)">Remove</button></td>';
    tbody.appendChild(tr);
  };

  window.removeLibRow = function (btn) {
    const tr = btn.closest("tr");
    if (tr) tr.remove();
  };

  window.testLibPath = async function (btn) {
    const row = btn.closest("tr");
    const out = row.querySelector(".path-result");
    const path = row.querySelector(".lib-path").value.trim();
    if (out) out.innerHTML = '<span class="spin"></span>';
    try {
      const res = await postJSON("/api/setup/path-test", { path: path });
      if (!out) return;
      if (res.writable) {
        out.innerHTML = '<span class="pill green">writable</span>';
      } else {
        out.innerHTML = '<span class="pill red">' + (res.message || "not writable") + '</span>';
      }
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
    }
  };

  window.detectFfmpeg = async function (btn) {
    const panel = document.querySelector('[data-panel="7"]');
    const ff = panel.querySelector('[name="ffmpeg_path"]').value;
    const fp = panel.querySelector('[name="ffprobe_path"]').value;
    const out = document.getElementById("ffmpeg-info");
    if (out) out.innerHTML = '<span class="spin"></span> probing…';
    if (btn) btn.disabled = true;
    try {
      const res = await getJSON("/api/setup/ffmpeg?ffmpeg_path=" + encodeURIComponent(ff) +
        "&ffprobe_path=" + encodeURIComponent(fp) +
        "&transcode_temp_dir=" + encodeURIComponent(panel.querySelector('[name="transcode_temp_dir"]') ? panel.querySelector('[name="transcode_temp_dir"]').value : ""));
      if (!out) return;
      let html = "";
      html += res.ffmpeg_ok ? '<span class="pill green">ffmpeg</span>' : '<span class="pill red">ffmpeg missing</span>';
      html += " " + (res.ffmpeg_version ? '<span class="muted small">' + res.ffmpeg_version + '</span>' : '');
      html += "<br>";
      html += res.ffprobe_ok ? '<span class="pill green">ffprobe</span>' : '<span class="pill red">ffprobe missing</span>';
      html += "<br>";
      if (res.ffmpeg_ok) {
        html += res.libx264 ? '<span class="pill green">libx264</span>' : '<span class="pill amber">no libx264</span>';
        html += " " + (res.libx265 ? '<span class="pill green">libx265</span>' : '<span class="pill amber">no libx265</span>');
        html += " " + (res.aac ? '<span class="pill green">aac</span>' : '<span class="pill amber">no aac</span>');
        html += "<br>" + tempDirHTML(res);
      }
      out.innerHTML = html;
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
    } finally {
      if (btn) btn.disabled = false;
    }
  };

  let namingTimer = null;
  window.updateNamingPreview = function () {
    clearTimeout(namingTimer);
    namingTimer = setTimeout(doNamingPreview, 250);
  };

  async function doNamingPreview() {
    const movieT = document.getElementById("movie-template");
    const tvT = document.getElementById("tv-template");
    if (!movieT || !tvT) return;
    const qs = function (params) {
      return Object.keys(params).map(function (k) {
        return encodeURIComponent(k) + "=" + encodeURIComponent(params[k] == null ? "" : params[k]);
      }).join("&");
    };
    const movie = {
      media: "movie", template: movieT.value,
      title: (document.getElementById("pv-title") || {}).value || "",
      year: (document.getElementById("pv-year") || {}).value || "",
    };
    const tv = {
      media: "tv", template: tvT.value,
      title: (document.getElementById("pv-series") || {}).value || "",
      season: (document.getElementById("pv-season") || {}).value || "1",
      episode: (document.getElementById("pv-episode") || {}).value || "1",
      episode_title: (document.getElementById("pv-ep-title") || {}).value || "",
    };
    try {
      const [m, t] = await Promise.all([
        getJSON("/api/naming/preview?" + qs(movie)),
        getJSON("/api/naming/preview?" + qs(tv)),
      ]);
      const mo = document.getElementById("pv-movie");
      const to = document.getElementById("pv-tv");
      if (mo) mo.textContent = m.full;
      if (to) to.textContent = t.full;
      const warns = [];
      (m.warnings || []).concat(t.warnings || []).forEach(function (w) {
        if (warns.indexOf(w) === -1) warns.push(w);
      });
      const box = document.getElementById("naming-warnings");
      if (box) {
        box.innerHTML = warns.map(function (w) {
          return '<div class="warn">' + w + '</div>';
        }).join("");
      }
    } catch (e) { /* keep last preview */ }
  }

  function bindNamingInputs() {
    ["movie-template", "tv-template", "pv-title", "pv-year", "pv-series",
      "pv-season", "pv-episode", "pv-ep-title"].forEach(function (id) {
      const el = document.getElementById(id);
      if (el) el.addEventListener("input", window.updateNamingPreview);
    });
    let lastFocused = null;
    document.querySelectorAll("#movie-template, #tv-template").forEach(function (el) {
      el.addEventListener("focus", function () { lastFocused = el; });
    });
    document.querySelectorAll(".token[data-token]").forEach(function (chip) {
      chip.addEventListener("click", function () {
        const target = lastFocused || document.getElementById("movie-template");
        if (!target) return;
        const tok = chip.dataset.token;
        const start = target.selectionStart == null ? target.value.length : target.selectionStart;
        const end = target.selectionEnd == null ? target.value.length : target.selectionEnd;
        target.value = target.value.slice(0, start) + tok + target.value.slice(end);
        target.focus();
        target.selectionStart = target.selectionEnd = start + tok.length;
        window.updateNamingPreview();
      });
    });
  }

  async function wizardTest(svc, btn) {
    const panel = document.querySelector('[data-panel="' + btn.dataset.panel + '"]');
    const val = function (name) {
      const el = panel.querySelector('[name="' + name + '"]');
      return el ? el.value : "";
    };
    let body = {};
    if (svc === "seerr") body = { url: val("seerr_url"), api_key: val("seerr_api_key") };
    else if (svc === "prowlarr") body = { url: val("prowlarr_url"), api_key: val("prowlarr_api_key") };
    else if (svc === "sabnzbd") body = { url: val("sabnzbd_url"), api_key: val("sabnzbd_api_key") };
    else if (svc === "jellyfin") body = { url: val("jellyfin_url"), token: val("jellyfin_token") };
    const out = document.getElementById("test-" + svc + "-w");
    if (out) out.innerHTML = '<span class="spin"></span>';
    if (btn) btn.disabled = true;
    try {
      const res = await postJSON("/api/test/" + svc, body);
      if (out) out.innerHTML = res.ok
        ? '<span class="pill green">OK</span>'
        : '<span class="pill red">' + (res.error || "failed") + '</span>';
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function refreshSetupSummary() {
    const box = document.getElementById("setup-summary");
    if (!box) return;
    box.innerHTML = '<div class="check-item"><span class="spin"></span> Checking configuration…</div>';
    try {
      const s = await getJSON("/api/setup/status");
      const names = { seerr: "Seerr", prowlarr: "Prowlarr", sabnzbd: "SABnzbd", libraries: "Libraries" };
      let html = "";
      const required = ["seerr", "prowlarr", "sabnzbd", "libraries"];
      required.forEach(function (k) {
        const ok = (s.missing || []).indexOf(k) === -1;
        html += '<div class="check-item">' + (ok ? '<span class="pill green">ready</span>' : '<span class="pill amber">missing</span>') + " " + names[k] + "</div>";
      });
      html += '<div class="check-item">' + (s.system && s.system.ffmpeg_ok ? '<span class="pill green">ready</span>' : '<span class="pill red">missing</span>') + " FFmpeg</div>";
      html += '<div class="check-item">' + (s.libraries && s.libraries.length ? '<span class="pill green">' + s.libraries.length + ' root folder(s)</span>' : '<span class="pill amber">no libraries</span>') + "</div>";
      box.innerHTML = html;
    } catch (e) {
      box.innerHTML = '<div class="check-item"><span class="pill red">' + e.message + '</span></div>';
    }
  }

  function updateWebhookBoxes() {
    const u = webhookURL();
    ["webhook-url", "webhook-url-2"].forEach(function (id) {
      const el = document.getElementById(id);
      if (el) el.textContent = u;
    });
  }

  async function initSetup() {
    if (!document.querySelector(".setup-shell")) return;
    updateWebhookBoxes();
    const tok = document.querySelector('[data-panel="2"] [name="webhook_token"]');
    if (tok) tok.addEventListener("input", updateWebhookBoxes);

    document.querySelectorAll("#setup-steps li").forEach(function (li) {
      li.addEventListener("click", function () { window.wizardGo(li.dataset.goto); });
    });
    document.querySelectorAll("[data-test]").forEach(function (btn) {
      btn.addEventListener("click", function () { wizardTest(btn.dataset.test, btn); });
    });
    bindNamingInputs();
    window.wizardGo((window.__SETUP__ && window.__SETUP__.step) || 1);

    try {
      const s = await getJSON("/api/setup/status");
      const ff = document.getElementById("chk-ffmpeg");
      if (ff) {
        ff.innerHTML = s.system && s.system.ffmpeg_ok
          ? '<span class="pill green">FFmpeg ready</span> ' + (s.system.ffmpeg_version || "")
          : '<span class="pill red">FFmpeg not found</span> ' + ((s.system && s.system.ffmpeg_error) || "");
      }
      const libs = document.getElementById("chk-libs");
      if (libs) {
        libs.innerHTML = s.libraries && s.libraries.length
          ? '<span class="pill green">' + s.libraries.length + ' library root(s)</span> ' +
            s.libraries.map(function (l) { return l.path; }).join(", ")
          : '<span class="pill amber">No libraries yet</span>';
      }
    } catch (e) { /* wizard still usable */ }
  }


  /* keep sidebar highlighting in sync with htmx navigation */
  function syncNav() {
    const path = location.pathname;
    document.querySelectorAll(".nav a").forEach(function (a) {
      a.classList.toggle("active", a.getAttribute("hx-get") === path);
    });
  }
  document.addEventListener("htmx:afterSettle", syncNav);
  document.addEventListener("htmx:afterOnLoad", syncNav);

  initSetup().catch(function (e) { console.warn("setup init:", e); });
})();
