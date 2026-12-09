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
  window.blacklistNzo = async function (nzo) {
    try { await postJSON("/api/queue/sab/" + encodeURIComponent(nzo) + "/blacklist"); window.toast("Removed & blacklisted", "ok"); }
    catch (e) { window.toast(e.message, "err"); }
  };

  /* ---------- settings ---------- */
  function coerce(input) {
    if (input.dataset.list === "1") {
      return input.value.split(",").map(function (s) { return s.trim(); }).filter(Boolean);
    }
    if (input.type === "number") {
      const v = parseFloat(input.value);
      return isNaN(v) ? 0 : v;
    }
    if (input.type === "checkbox") {
      return input.checked;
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
    try {
      await postJSON("/api/config", payload);
      window.toast("Configuration saved", "ok");
    } catch (e) {
      window.toast(e.message, "err");
    }
  };

  window.testService = async function (svc, btn) {
    const out = document.getElementById("test-" + svc);
    if (out) out.innerHTML = '<span class="spin"></span>';
    try {
      const res = await postJSON("/api/test/" + svc);
      if (out) out.innerHTML = res.ok
        ? '<span class="pill green">OK</span>'
        : '<span class="pill red">' + (res.error || "failed") + '</span>';
      if (!res.ok && out) out.title = res.error || "";
    } catch (e) {
      if (out) out.innerHTML = '<span class="pill red">' + e.message + '</span>';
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

  /* keep sidebar highlighting in sync with htmx navigation */
  function syncNav() {
    const path = location.pathname;
    document.querySelectorAll(".nav a").forEach(function (a) {
      a.classList.toggle("active", a.getAttribute("hx-get") === path);
    });
  }
  document.addEventListener("htmx:afterSettle", syncNav);
  document.addEventListener("htmx:afterOnLoad", syncNav);
})();
