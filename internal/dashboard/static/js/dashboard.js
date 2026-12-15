// FitGuard dashboard client: a plain script, no framework or build step.
// Sections below: filters, nav, chart, tables, requests view, report,
// live SSE connection, theme, account, settings. All server values are
// put on the page with textContent, never innerHTML, so user ids and
// model names can't inject HTML. Keep it that way.
(function () {
  "use strict";

  var STORAGE_KEY = "fitguard-dashboard-filters";
  var tooltip = document.getElementById("tooltip");
  var state = loadFilters();
  var eventSource = null;

  // Requests-view paging. Not saved: an old offset could point past the
  // end of a smaller result and show an empty page.
  var requestsOffset = 0;
  var requestsLimit = 25;
  var requestsTotal = 0;

  initTheme();
  initFilters();
  initNav();
  initAccount();
  initLoadMore();
  initReport();
  initialLoad();
  reconnect();
  window.addEventListener("resize", function () {
    if (state.view !== "requests") {
      fetchSnapshot().then(function (s) {
        if (s) renderChart(s.timeseries || []);
      });
    }
  });

  // ---------- Formatting ----------

  function fmtUSD(v) {
    if (v < 0.01 && v > 0) return "$" + v.toFixed(4);
    return "$" + v.toFixed(2);
  }
  function fmtInt(v) {
    return Number(v).toLocaleString();
  }
  function fmtPct(v) {
    return Math.round(v * 100) + "%";
  }
  function fmtHour(iso) {
    return new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  }
  function fmtDay(iso) {
    return new Date(iso).toLocaleDateString([], { month: "short", day: "numeric" });
  }
  function fmtTime(iso) {
    return new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }
  // Time alone is ambiguous once a range spans more than a day, so add
  // the date for anything but "today", as the chart does.
  function fmtRequestTime(iso) {
    var isTodayOnly = state.range === "today" && !(state.reportFrom && state.reportTo);
    if (isTodayOnly) return fmtTime(iso);
    var d = new Date(iso);
    return (
      d.toLocaleDateString([], { month: "short", day: "numeric" }) +
      ", " +
      d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
    );
  }

  // ---------- Filters: range, user, provider and view, saved across reloads ----------

  function loadFilters() {
    var defaults;
    try {
      var saved = JSON.parse(localStorage.getItem(STORAGE_KEY) || "{}");
      defaults = {
        range: saved.range || "today",
        user: saved.user || "",
        provider: saved.provider || "",
        view: saved.view === "requests" ? "requests" : "overview",
        model: "",
        status: "",
        sort: "time",
        reportFrom: "",
        reportTo: "",
      };
    } catch (e) {
      defaults = { range: "today", user: "", provider: "", view: "overview", model: "", status: "", sort: "time", reportFrom: "", reportTo: "" };
    }
    // Filters in the URL (a shared or bookmarked link) win over local
    // storage, so a teammate's link shows what they meant to share.
    return applyURLParams(defaults);
  }

  function applyURLParams(filters) {
    var params = new URLSearchParams(window.location.search);
    if (params.has("view")) filters.view = params.get("view") === "requests" ? "requests" : "overview";
    if (params.has("range")) filters.range = params.get("range");
    if (params.has("user")) filters.user = params.get("user");
    if (params.has("provider")) filters.provider = params.get("provider");
    if (params.has("model")) filters.model = params.get("model");
    if (params.has("status")) filters.status = params.get("status");
    if (params.has("sort")) filters.sort = params.get("sort");
    if (params.has("from") && params.has("to")) {
      filters.reportFrom = params.get("from");
      filters.reportTo = params.get("to");
    }
    return filters;
  }

  // Copies the filters into the URL so the page can be bookmarked or
  // shared as it is. replaceState keeps filter changes out of the Back
  // button history.
  function syncURL() {
    var params = new URLSearchParams();
    if (state.view === "requests") params.set("view", "requests");
    if (state.reportFrom && state.reportTo) {
      params.set("from", state.reportFrom);
      params.set("to", state.reportTo);
    } else if (state.range) {
      params.set("range", state.range);
    }
    if (state.user) params.set("user", state.user);
    if (state.provider) params.set("provider", state.provider);
    if (state.model) params.set("model", state.model);
    if (state.status) params.set("status", state.status);
    if (state.sort && state.sort !== "time") params.set("sort", state.sort);
    var qs = params.toString();
    history.replaceState(null, "", window.location.pathname + (qs ? "?" + qs : ""));
  }

  function saveFilters() {
    localStorage.setItem(STORAGE_KEY, JSON.stringify({ range: state.range, user: state.user, provider: state.provider, view: state.view }));
    syncURL();
  }

  function initFilters() {
    var rangePicker = document.getElementById("range-picker");
    rangePicker.querySelectorAll("button").forEach(function (btn) {
      btn.classList.toggle("active", btn.dataset.range === state.range);
      btn.addEventListener("click", function () {
        state.range = btn.dataset.range;
        rangePicker.querySelectorAll("button").forEach(function (b) {
          b.classList.toggle("active", b === btn);
        });
        clearReport(); // a preset range and a custom report window are mutually exclusive
        saveFilters();
        refresh();
      });
    });

    var userPicker = document.getElementById("user-picker");
    userPicker.addEventListener("change", function () {
      state.user = userPicker.value;
      saveFilters();
      refresh();
    });

    var providerPicker = document.getElementById("provider-picker");
    providerPicker.addEventListener("change", function () {
      state.provider = providerPicker.value;
      saveFilters();
      refresh();
    });

    var modelPicker = document.getElementById("model-picker");
    modelPicker.addEventListener("change", function () {
      state.model = modelPicker.value;
      syncURL();
      loadRequests(true);
    });

    var statusPicker = document.getElementById("status-picker");
    statusPicker.addEventListener("change", function () {
      state.status = statusPicker.value;
      syncURL();
      loadRequests(true);
    });

    var sortPicker = document.getElementById("sort-picker");
    sortPicker.addEventListener("change", function () {
      state.sort = sortPicker.value;
      syncURL();
      loadRequests(true);
    });
  }

  // Fills the user dropdown from all_users, keeping the current choice if
  // it is still listed.
  function syncUserOptions(allUsers) {
    var picker = document.getElementById("user-picker");
    var current = state.user;
    picker.innerHTML = '<option value="">All users</option>';
    (allUsers || []).forEach(function (u) {
      var opt = document.createElement("option");
      opt.value = u;
      opt.textContent = u;
      picker.appendChild(opt);
    });
    picker.value = allUsers && allUsers.indexOf(current) !== -1 ? current : "";
    if (picker.value !== current) {
      state.user = picker.value;
      saveFilters();
    }
  }

  // Like syncUserOptions, for all_providers.
  function syncProviderOptions(allProviders) {
    var picker = document.getElementById("provider-picker");
    var current = state.provider;
    picker.innerHTML = '<option value="">All providers</option>';
    (allProviders || []).forEach(function (p) {
      var opt = document.createElement("option");
      opt.value = p;
      opt.textContent = p;
      picker.appendChild(opt);
    });
    picker.value = allProviders && allProviders.indexOf(current) !== -1 ? current : "";
    if (picker.value !== current) {
      state.provider = picker.value;
      saveFilters();
    }
  }

  function syncModelOptions(allModels) {
    var picker = document.getElementById("model-picker");
    var current = state.model;
    picker.innerHTML = '<option value="">All models</option>';
    (allModels || []).forEach(function (m) {
      var opt = document.createElement("option");
      opt.value = m;
      opt.textContent = m;
      picker.appendChild(opt);
    });
    picker.value = allModels && allModels.indexOf(current) !== -1 ? current : "";
    state.model = picker.value;
  }

  function refresh() {
    // Reconnect the live feed even on the Requests view, so going back to
    // the overview doesn't show data for the old filters.
    if (eventSource) eventSource.close();
    reconnect();

    if (state.view === "requests") {
      loadRequests(true);
    } else {
      fetchSnapshot().then(function (s) {
        if (s) render(s);
      });
    }
  }

  function queryString() {
    var params = new URLSearchParams();
    if (state.range) params.set("range", state.range);
    if (state.user) params.set("user", state.user);
    if (state.provider) params.set("provider", state.provider);
    var s = params.toString();
    return s ? "?" + s : "";
  }

  function fetchSnapshot() {
    return fetch("/dashboard/api/data" + queryString())
      .then(function (r) {
        return r.json();
      })
      .catch(function () {
        return null;
      });
  }

  // The status and sort dropdowns are not filled from the server, so set
  // them once from the restored filters. Otherwise they show the default
  // while a different filter is active.
  function restoreStaticPickers() {
    document.getElementById("status-picker").value = state.status || "";
    document.getElementById("sort-picker").value = state.sort || "time";
  }

  function initialLoad() {
    restoreStaticPickers();
    fetchSnapshot().then(function (s) {
      if (s) render(s);
    });
    if (state.view === "requests") {
      switchView("requests");
    }
    // A report link (?from=&to=) reopens the whole report, summary and
    // CSV button included, not just the table filter.
    if (state.reportFrom && state.reportTo) {
      document.getElementById("report-from").value = state.reportFrom;
      document.getElementById("report-to").value = state.reportTo;
      document.querySelectorAll("#range-picker button").forEach(function (b) {
        b.classList.remove("active");
      });
      runReport();
    }
  }

  // ---------- Sidebar nav: Dashboard / Requests ----------

  function initNav() {
    document.querySelectorAll(".nav-item[data-view]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        switchView(btn.dataset.view);
      });
    });
    document.querySelectorAll("[data-view-link]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        switchView(btn.dataset.viewLink);
      });
    });
  }

  function switchView(view) {
    // Leaving settings with unsaved edits would drop them silently.
    if (state.view === "settings" && view !== "settings" && hasUnsavedSettings()) {
      if (!window.confirm("You have unsaved settings changes. Leave without saving?")) {
        return;
      }
    }
    state.view = view;
    saveFilters();

    document.querySelectorAll(".nav-item[data-view]").forEach(function (btn) {
      btn.classList.toggle("active", btn.dataset.view === view);
    });
    document.getElementById("view-overview").hidden = view !== "overview";
    document.getElementById("view-requests").hidden = view !== "requests";
    document.getElementById("view-settings").hidden = view !== "settings";
    document.getElementById("model-picker").hidden = view !== "requests";
    document.getElementById("status-picker").hidden = view !== "requests";
    document.getElementById("sort-picker").hidden = view !== "requests";
    var titles = { requests: "All requests", settings: "Settings", overview: "Cost dashboard" };
    document.getElementById("view-title").textContent = titles[view] || "Cost dashboard";

    // Filters mean nothing on the settings form, so hide the bar there.
    // If the .filters class is renamed, update it here: a missing element
    // fails silently.
    var filters = document.querySelector(".filters");
    if (filters) filters.hidden = view === "settings";

    if (view === "settings") {
      loadSettings();
    } else if (view === "requests") {
      loadRequests(true);
    } else {
      fetchSnapshot().then(function (s) {
        if (s) render(s);
      });
    }
  }

  // ---------- Chart ----------

  function renderChart(rows) {
    var svg = document.getElementById("chart");
    var width = svg.clientWidth || 1000;
    var height = 220;
    var padLeft = 48,
      padRight = 8,
      padTop = 14,
      padBottom = 22;
    var plotW = width - padLeft - padRight;
    var plotH = height - padTop - padBottom;

    svg.setAttribute("viewBox", "0 0 " + width + " " + height);
    while (svg.firstChild) svg.removeChild(svg.firstChild);
    if (!rows.length) return;

    var isDaily = state.range !== "today";
    var fmtBucket = isDaily ? fmtDay : fmtHour;

    var max = 0;
    rows.forEach(function (r) {
      if (r.cost_usd > max) max = r.cost_usd;
    });
    if (max <= 0) max = 0.01;

    var n = rows.length;
    var slot = plotW / n;
    var barW = Math.min(24, slot * 0.6);
    var gap = 2;
    var ns = "http://www.w3.org/2000/svg";

    // Label $0 and the top of the scale. Bars always fill the plot, so
    // without labels a $1 day and a $500 day look the same.
    var maxLabel = document.createElementNS(ns, "text");
    maxLabel.setAttribute("class", "axis-value-label");
    maxLabel.setAttribute("x", padLeft - 8);
    maxLabel.setAttribute("y", padTop + 4);
    maxLabel.setAttribute("text-anchor", "end");
    maxLabel.textContent = fmtUSD(max);
    svg.appendChild(maxLabel);

    var zeroLabel = document.createElementNS(ns, "text");
    zeroLabel.setAttribute("class", "axis-value-label");
    zeroLabel.setAttribute("x", padLeft - 8);
    zeroLabel.setAttribute("y", padTop + plotH);
    zeroLabel.setAttribute("text-anchor", "end");
    zeroLabel.textContent = "$0";
    svg.appendChild(zeroLabel);

    var baseline = document.createElementNS(ns, "line");
    baseline.setAttribute("class", "baseline");
    baseline.setAttribute("x1", padLeft);
    baseline.setAttribute("x2", width - padRight);
    baseline.setAttribute("y1", padTop + plotH);
    baseline.setAttribute("y2", padTop + plotH);
    svg.appendChild(baseline);

    // Fewer labels as buckets grow, so 30 dates don't overlap.
    var labelEvery = n > 20 ? Math.ceil(n / 8) : 4;

    rows.forEach(function (r, i) {
      var cx = padLeft + slot * i + slot / 2;
      var hasSpend = r.cost_usd > 0;
      var h = hasSpend ? Math.max(2, (r.cost_usd / max) * (plotH - 4)) : 0;
      var y = padTop + plotH - h;
      var rect = null;

      // No bar for a bucket with no spend: a row of tiny pills reads as
      // noise. The hit target below still covers it, so hovering shows
      // "$0.00 · 0 req".
      if (hasSpend) {
        rect = document.createElementNS(ns, "rect");
        rect.setAttribute("class", "bar");
        rect.setAttribute("x", cx - barW / 2 + gap / 2);
        rect.setAttribute("y", y);
        rect.setAttribute("width", Math.max(1, barW - gap));
        rect.setAttribute("height", h);
        var radius = Math.min(3, h / 2);
        rect.setAttribute("rx", radius);
        rect.setAttribute("ry", radius);
        svg.appendChild(rect);
      }

      var hit = document.createElementNS(ns, "rect");
      hit.setAttribute("class", "hit-target");
      hit.setAttribute("x", cx - slot / 2);
      hit.setAttribute("y", padTop);
      hit.setAttribute("width", slot);
      hit.setAttribute("height", plotH);
      hit.tabIndex = 0;
      hit.addEventListener("pointermove", function (e) {
        if (rect) rect.classList.add("hover");
        showTooltip(
          e.clientX,
          e.clientY,
          '<div class="tt-value">' + fmtUSD(r.cost_usd) + "</div>" +
            "<div>" + fmtBucket(r.hour) + " &middot; " + fmtInt(r.requests) + " req</div>"
        );
      });
      hit.addEventListener("pointerleave", function () {
        if (rect) rect.classList.remove("hover");
        hideTooltip();
      });
      hit.addEventListener("focus", function () {
        showTooltip(cx, padTop + 40, '<div class="tt-value">' + fmtUSD(r.cost_usd) + "</div><div>" + fmtBucket(r.hour) + "</div>");
      });
      hit.addEventListener("blur", hideTooltip);
      svg.appendChild(hit);

      if (i % labelEvery === 0 || i === n - 1) {
        var label = document.createElementNS(ns, "text");
        label.setAttribute("class", "axis-label");
        label.setAttribute("x", cx);
        label.setAttribute("y", height - 6);
        label.setAttribute("text-anchor", "middle");
        label.textContent = fmtBucket(r.hour);
        svg.appendChild(label);
      }
    });
  }

  function showTooltip(x, y, html) {
    tooltip.innerHTML = "";
    var node = document.createElement("div");
    node.innerHTML = html; // built from trusted, escaped fragments only
    tooltip.appendChild(node);
    tooltip.style.display = "block";
    tooltip.style.left = Math.min(x + 12, window.innerWidth - 180) + "px";
    tooltip.style.top = Math.max(y - 40, 8) + "px";
  }

  function hideTooltip() {
    tooltip.style.display = "none";
  }

  // ---------- Tiles + tables (overview) ----------

  function renderTiles(today) {
    document.getElementById("tile-spend").textContent = fmtUSD(today.total_cost_usd);
    document.getElementById("tile-requests").textContent = fmtInt(today.requests);
    document.getElementById("tile-cache").textContent = fmtPct(today.cache_hit_rate);
    document.getElementById("tile-users").textContent = fmtInt(today.active_users);

    // Color the cache tile, since a low hit rate is wasted spend. No color
    // when there are no requests to judge.
    var cacheTile = document.getElementById("tile-cache-wrap");
    if (today.requests === 0) {
      cacheTile.removeAttribute("data-level");
    } else if (today.cache_hit_rate >= 0.5) {
      cacheTile.setAttribute("data-level", "good");
    } else if (today.cache_hit_rate >= 0.2) {
      cacheTile.setAttribute("data-level", "warning");
    } else {
      cacheTile.setAttribute("data-level", "critical");
    }
  }

  function renderUsers(users) {
    var tbody = document.querySelector("#users-table tbody");
    tbody.innerHTML = "";
    document.getElementById("users-empty").style.display = users.length ? "none" : "block";
    users.forEach(function (u) {
      var tr = document.createElement("tr");
      addCell(tr, u.user_id, "primary");
      addCell(tr, fmtInt(u.requests), "num");
      addCell(tr, fmtInt(u.cache_hits), "num");
      addCell(tr, fmtUSD(u.total_cost_usd), "num");
      tbody.appendChild(tr);
    });
  }

  function renderTop(rows) {
    var tbody = document.querySelector("#top-table tbody");
    tbody.innerHTML = "";
    document.getElementById("top-empty").style.display = rows.length ? "none" : "block";
    rows.forEach(function (r) {
      var tr = document.createElement("tr");
      addCell(tr, fmtRequestTime(r.timestamp));
      addCell(tr, r.user_id);
      var modelTd = document.createElement("td");
      modelTd.textContent = r.model;
      if (r.finish_reason === "length") {
        var badge = document.createElement("span");
        badge.className = "badge";
        badge.textContent = "truncated";
        badge.style.marginLeft = "6px";
        modelTd.appendChild(badge);
      }
      tr.appendChild(modelTd);
      addCell(tr, fmtInt(r.prompt_tokens + r.completion_tokens), "num");
      addCell(tr, fmtInt(r.latency_ms) + "ms", "num");
      addCell(tr, fmtUSD(r.cost_usd), "num");
      CostDetail.attach(tr, r, 6);
      tbody.appendChild(tr);
      CostDetail.afterInsert(tr);
    });
  }

  function addCell(tr, text, cls) {
    var td = document.createElement("td");
    if (cls) td.className = cls;
    td.textContent = text;
    tr.appendChild(td);
  }

  function updateSectionTitles(rangeLabel, userLabel) {
    var suffix = userLabel ? " · " + userLabel : "";
    document.getElementById("chart-title").textContent = "Spend " + (state.range === "today" ? "by hour" : "by day") + " (" + rangeLabel + ")" + suffix;
    document.getElementById("users-title").textContent = "Spend by user (" + rangeLabel + ")";
    document.getElementById("top-title").textContent = "Top expensive requests (" + rangeLabel + ")" + suffix;
  }

  var RANGE_LABELS = { today: "today", "7d": "last 7 days", "30d": "last 30 days" };

  function render(snap) {
    syncUserOptions(snap.all_users);
    syncProviderOptions(snap.all_providers);
    updateSectionTitles(RANGE_LABELS[snap.range] || "today", snap.user);
    renderTiles(snap.today);
    renderChart(snap.timeseries || []);
    renderUsers(snap.users || []);
    renderTop(snap.top || []);
  }

  // ---------- Requests view: full paginated, filterable log ----------

  function loadRequests(reset) {
    if (reset) requestsOffset = 0;

    var params = new URLSearchParams();
    // A custom report window replaces the Today/7d/30d preset. Clicking a
    // preset clears the custom dates (see clearReport).
    if (state.reportFrom && state.reportTo) {
      params.set("from", state.reportFrom);
      params.set("to", state.reportTo);
    } else if (state.range) {
      params.set("range", state.range);
    }
    if (state.user) params.set("user", state.user);
    if (state.provider) params.set("provider", state.provider);
    if (state.model) params.set("model", state.model);
    if (state.status) params.set("status", state.status);
    if (state.sort) params.set("sort", state.sort);
    params.set("limit", requestsLimit);
    params.set("offset", requestsOffset);

    var btn = document.getElementById("load-more-btn");
    btn.disabled = true;

    fetch("/dashboard/api/requests?" + params.toString())
      .then(function (r) {
        return r.json();
      })
      .then(function (page) {
        if (!page) return;
        syncModelOptions(page.all_models);
        syncProviderOptions(page.all_providers);
        renderRequests(page.requests || [], reset);
        requestsTotal = page.total || 0;
        requestsOffset += (page.requests || []).length;

        var count = document.getElementById("requests-count");
        count.textContent = requestsTotal
          ? "Showing " + fmtInt(Math.min(requestsOffset, requestsTotal)) + " of " + fmtInt(requestsTotal) +
            " · " + fmtUSD(page.total_cost_usd || 0) + " total"
          : "";

        var hasMore = requestsOffset < requestsTotal;
        btn.hidden = !hasMore;
        btn.disabled = !hasMore;
        document.getElementById("requests-empty").style.display = requestsTotal ? "none" : "block";
      })
      .catch(function () {
        btn.disabled = false;
      });
  }

  function renderRequests(rows, reset) {
    var tbody = document.querySelector("#requests-table tbody");
    if (reset) tbody.innerHTML = "";
    rows.forEach(function (r) {
      var tr = document.createElement("tr");
      addCell(tr, fmtRequestTime(r.timestamp));
      addCell(tr, r.user_id);

      var modelTd = document.createElement("td");
      modelTd.textContent = r.model;
      if (r.finish_reason === "length") {
        var truncBadge = document.createElement("span");
        truncBadge.className = "badge";
        truncBadge.textContent = "truncated";
        truncBadge.style.marginLeft = "6px";
        modelTd.appendChild(truncBadge);
      }
      tr.appendChild(modelTd);

      var statusTd = document.createElement("td");
      var statusBadge = document.createElement("span");
      var isError = r.status_code >= 400;
      statusBadge.className = "badge " + (isError ? "error" : "ok");
      statusBadge.textContent = String(r.status_code);
      statusTd.appendChild(statusBadge);
      tr.appendChild(statusTd);

      var cacheTd = document.createElement("td");
      var cacheBadge = document.createElement("span");
      cacheBadge.className = "badge " + (r.cache_hit ? "hit" : "miss");
      cacheBadge.textContent = r.cache_hit ? "hit" : "miss";
      cacheTd.appendChild(cacheBadge);
      tr.appendChild(cacheTd);

      addCell(tr, fmtInt(r.prompt_tokens + r.completion_tokens), "num");
      addCell(tr, fmtInt(r.latency_ms) + "ms", "num");
      addCell(tr, fmtUSD(r.cost_usd), "num");
      CostDetail.attach(tr, r, 8);
      tbody.appendChild(tr);
      CostDetail.afterInsert(tr);
    });
  }

  function initLoadMore() {
    document.getElementById("load-more-btn").addEventListener("click", function () {
      loadRequests(false);
    });
  }

  // ---------- Custom report: any date range, summary and CSV export ----------

  function initReport() {
    document.getElementById("report-run-btn").addEventListener("click", runReport);
    document.getElementById("report-clear-btn").addEventListener("click", function () {
      clearReport();
      saveFilters();
      refresh();
    });
    document.getElementById("report-csv-btn").addEventListener("click", function () {
      if (!state.reportFrom || !state.reportTo) return;
      window.location.href = "/dashboard/api/report?" + reportQueryString() + "&format=csv";
    });
  }

  function reportQueryString() {
    var params = new URLSearchParams();
    params.set("from", document.getElementById("report-from").value);
    params.set("to", document.getElementById("report-to").value);
    if (state.user) params.set("user", state.user);
    if (state.provider) params.set("provider", state.provider);
    if (state.model) params.set("model", state.model);
    if (state.status) params.set("status", state.status);
    return params.toString();
  }

  function setReportError(msg) {
    var el = document.getElementById("report-error");
    el.textContent = msg;
    el.classList.toggle("visible", !!msg);
  }

  function runReport() {
    var from = document.getElementById("report-from").value;
    var to = document.getElementById("report-to").value;
    setReportError("");

    if (!from || !to) {
      setReportError("Pick both a start and an end date.");
      return;
    }
    if (from > to) {
      setReportError("The start date has to be before the end date.");
      return;
    }

    fetch("/dashboard/api/report?" + reportQueryString())
      .then(function (r) {
        return r.json().then(function (body) {
          return { ok: r.ok, body: body };
        });
      })
      .then(function (result) {
        if (!result.ok) {
          setReportError((result.body.error && result.body.error.message) || "Couldn't generate the report.");
          return;
        }

        state.reportFrom = from;
        state.reportTo = to;
        syncURL();

        // Deselect the preset buttons, so it's clear the custom dates
        // drive the table.
        document.querySelectorAll("#range-picker button").forEach(function (b) {
          b.classList.remove("active");
        });

        document.getElementById("report-requests").textContent = fmtInt(result.body.requests);
        document.getElementById("report-spend").textContent = fmtUSD(result.body.total_cost_usd);
        document.getElementById("report-cache").textContent = fmtPct(result.body.cache_hit_rate);
        document.getElementById("report-summary").hidden = false;
        document.getElementById("report-clear-btn").hidden = false;
        document.getElementById("report-csv-btn").disabled = false;

        loadRequests(true);
      })
      .catch(function () {
        setReportError("Couldn't reach the server. Try again.");
      });
  }

  function clearReport() {
    state.reportFrom = "";
    state.reportTo = "";
    setReportError("");
    document.getElementById("report-summary").hidden = true;
    document.getElementById("report-clear-btn").hidden = true;
    document.getElementById("report-csv-btn").disabled = true;
  }

  // ---------- Live connection (SSE, drives the overview) ----------

  function setLive(on) {
    document.getElementById("live-dot").classList.toggle("off", !on);
    document.getElementById("live-text").textContent = on ? "live" : "reconnecting…";
  }

  function reconnect() {
    eventSource = new EventSource("/dashboard/events" + queryString());
    eventSource.onopen = function () {
      setLive(true);
    };
    eventSource.onerror = function () {
      setLive(false);
    };
    eventSource.onmessage = function (e) {
      try {
        render(JSON.parse(e.data));
      } catch (err) {
        /* ignore malformed frame */
      }
    };
  }

  // ---------- Theme ----------

  function initTheme() {
    var btn = document.getElementById("theme-toggle");
    btn.addEventListener("click", function () {
      var root = document.documentElement;
      var current = root.getAttribute("data-theme");
      if (current === "dark") root.setAttribute("data-theme", "light");
      else if (current === "light") root.removeAttribute("data-theme");
      else root.setAttribute("data-theme", "dark");
    });
  }

  // ---------- Account: who's logged in, log out ----------

  function doLogout() {
    fetch("/dashboard/logout", { method: "POST" }).then(function () {
      window.location.href = "/dashboard";
    });
  }

  function initAccount() {
    fetch("/dashboard/api/whoami")
      .then(function (r) {
        return r.json();
      })
      .then(function (info) {
        if (!info || !info.auth_enabled || !info.username) return;

        var block = document.getElementById("account-block");
        block.hidden = false;
        document.getElementById("account-username").textContent = info.username;
        document.getElementById("account-avatar").textContent = info.username.charAt(0);

        var trigger = document.getElementById("account-trigger");
        var menu = document.getElementById("account-menu");
        trigger.addEventListener("click", function (e) {
          e.stopPropagation();
          menu.hidden = !menu.hidden;
        });
        document.addEventListener("click", function () {
          menu.hidden = true;
        });

        document.getElementById("logout-btn").addEventListener("click", doLogout);

        // The sidebar logout button. Like the account block, it stays
        // hidden when no login is configured.
        var sidebarLogout = document.getElementById("sidebar-logout-btn");
        sidebarLogout.hidden = false;
        sidebarLogout.addEventListener("click", doLogout);
      })
      .catch(function () {
        /* no login configured, or unreachable: leave the account block hidden */
      });
  }

  // ---------- Settings: cache, budgets and fallbacks ----------
  // Provider keys, base URLs and the session secret are never sent to
  // this page. The server enforces that, not this code.

  // The form edits this copy. Nothing reaches the server until Save.
  var settingsDraft = null;
  // The last state the server confirmed, for the before/after list in the
  // confirm dialog.
  var settingsSaved = null;

  function loadSettings() {
    setSettingsStatus("");
    fetch("/dashboard/api/settings", { credentials: "same-origin" })
      .then(function (r) {
        if (!r.ok) throw new Error("HTTP " + r.status);
        return r.json();
      })
      .then(function (data) {
        settingsDraft = data;
        settingsSaved = JSON.parse(JSON.stringify(data));
        renderSettings();
      })
      .catch(function (err) {
        setSettingsStatus("Couldn't load settings: " + err.message, true);
      });
  }

  function renderSettings() {
    if (!settingsDraft) return;
    document.getElementById("set-cache-enabled").checked = !!settingsDraft.cache_enabled;
    document.getElementById("set-cache-ttl").value = settingsDraft.cache_ttl_seconds;

    var tbody = document.getElementById("set-users-body");
    tbody.innerHTML = "";
    Object.keys(settingsDraft.users || {}).sort().forEach(function (id) {
      var tr = document.createElement("tr");

      var nameTd = document.createElement("td");
      nameTd.textContent = id;
      tr.appendChild(nameTd);

      var limitTd = document.createElement("td");
      var input = document.createElement("input");
      input.type = "number";
      input.min = "0";
      input.step = "0.01";
      input.value = settingsDraft.users[id];
      input.addEventListener("input", function () {
        settingsDraft.users[id] = parseFloat(input.value || "0");
      });
      limitTd.appendChild(input);
      tr.appendChild(limitTd);

      var actionTd = document.createElement("td");
      var remove = document.createElement("button");
      remove.type = "button";
      remove.className = "btn-link danger";
      remove.textContent = "Remove";
      remove.addEventListener("click", function () {
        delete settingsDraft.users[id];
        renderSettings();
      });
      actionTd.appendChild(remove);
      tr.appendChild(actionTd);

      tbody.appendChild(tr);
    });

    var list = document.getElementById("set-fallback-list");
    list.innerHTML = "";
    (settingsDraft.fallback || []).forEach(function (model, i) {
      var row = document.createElement("div");
      row.className = "fallback-row";

      var name = document.createElement("span");
      name.textContent = (i + 1) + ". " + model;
      row.appendChild(name);

      var remove = document.createElement("button");
      remove.type = "button";
      remove.className = "btn-link danger";
      remove.textContent = "Remove";
      remove.addEventListener("click", function () {
        settingsDraft.fallback.splice(i, 1);
        renderSettings();
      });
      row.appendChild(remove);

      list.appendChild(row);
    });

    var options = document.getElementById("set-fallback-options");
    if (options) {
      options.innerHTML = "";
      (settingsDraft.available_models || []).forEach(function (model) {
        var opt = document.createElement("option");
        opt.value = model;
        options.appendChild(opt);
      });
    }

    var providersHint = document.getElementById("set-providers-hint");
    if (providersHint) {
      var providers = settingsDraft.providers || [];
      providersHint.textContent = providers.length
        ? "Configured providers: " + providers.join(", ") + ". Add more with `fitguard add-provider`."
        : "No providers configured.";
    }
  }

  function setSettingsStatus(msg, isError) {
    var el = document.getElementById("set-status");
    if (!el) return;
    el.textContent = msg;
    el.classList.toggle("error", !!isError);
  }

  function initSettings() {
    var addUser = document.getElementById("set-add-user");
    if (!addUser) return; // settings pane not present

    addUser.addEventListener("click", function () {
      var id = document.getElementById("set-new-user").value.trim();
      var limit = parseFloat(document.getElementById("set-new-limit").value || "0");
      if (!id) {
        setSettingsStatus("Enter a user id first.", true);
        return;
      }
      settingsDraft.users = settingsDraft.users || {};
      if (id in settingsDraft.users) {
        // Don't quietly overwrite an existing user's limit.
        setSettingsStatus("\"" + id + "\" already has a budget — edit it in the table above.", true);
        return;
      }
      settingsDraft.users[id] = isNaN(limit) ? 0 : limit;
      document.getElementById("set-new-user").value = "";
      document.getElementById("set-new-limit").value = "";
      setSettingsStatus("");
      renderSettings();
    });

    document.getElementById("set-add-fallback").addEventListener("click", function () {
      var model = document.getElementById("set-new-fallback").value.trim();
      if (!model) {
        setSettingsStatus("Enter a model name first.", true);
        return;
      }
      settingsDraft.fallback = settingsDraft.fallback || [];
      if (settingsDraft.fallback.indexOf(model) !== -1) {
        // A repeat would just retry the same model twice.
        setSettingsStatus("\"" + model + "\" is already in the fallback list.", true);
        return;
      }
      settingsDraft.fallback.push(model);
      document.getElementById("set-new-fallback").value = "";
      setSettingsStatus("");
      renderSettings();
    });

    document.getElementById("set-reset").addEventListener("click", loadSettings);

    document.getElementById("set-save").addEventListener("click", function () {
      if (!settingsDraft) return;
      settingsDraft.cache_enabled = document.getElementById("set-cache-enabled").checked;

      // An empty field becomes NaN, sent as null, and the server's error
      // would not say what is wrong. Catch it here.
      var ttl = parseInt(document.getElementById("set-cache-ttl").value, 10);
      if (isNaN(ttl)) {
        setSettingsStatus("Cache TTL must be a number of seconds.", true);
        return;
      }
      settingsDraft.cache_ttl_seconds = ttl;

      confirmChanges(saveSettings);
    });
  }

  // Lists exactly what will change. A bare "are you sure" teaches people
  // to click through.
  function confirmChanges(onConfirm) {
    var diff = describeChanges();
    if (diff.length === 0) {
      setSettingsStatus("No changes to save.");
      return;
    }

    var list = document.getElementById("confirm-diff");
    list.innerHTML = "";
    diff.forEach(function (line) {
      var li = document.createElement("li");
      li.textContent = line;
      list.appendChild(li);
    });

    var backdrop = document.getElementById("confirm-backdrop");
    var yes = document.getElementById("confirm-yes");
    var no = document.getElementById("confirm-no");

    function close() {
      backdrop.hidden = true;
      yes.removeEventListener("click", accept);
      no.removeEventListener("click", close);
      document.removeEventListener("keydown", onKey);
    }
    function accept() {
      close();
      onConfirm();
    }
    function onKey(e) {
      if (e.key === "Escape") close();
    }

    yes.addEventListener("click", accept);
    no.addEventListener("click", close);
    document.addEventListener("keydown", onKey);
    backdrop.hidden = false;
    yes.focus();
  }

  // One line per difference between the draft and the last saved state.
  function describeChanges() {
    if (!settingsSaved || !settingsDraft) return [];
    var out = [];

    if (settingsDraft.cache_enabled !== settingsSaved.cache_enabled) {
      out.push("Response caching: " + (settingsSaved.cache_enabled ? "on" : "off") +
        " \u2192 " + (settingsDraft.cache_enabled ? "on" : "off"));
    }
    if (settingsDraft.cache_ttl_seconds !== settingsSaved.cache_ttl_seconds) {
      out.push("Cache TTL: " + settingsSaved.cache_ttl_seconds + "s \u2192 " +
        settingsDraft.cache_ttl_seconds + "s");
    }

    var oldUsers = settingsSaved.users || {};
    var newUsers = settingsDraft.users || {};
    Object.keys(newUsers).forEach(function (id) {
      if (!(id in oldUsers)) {
        out.push("Add budget: " + id + " = $" + newUsers[id] + "/day");
      } else if (Number(oldUsers[id]) !== Number(newUsers[id])) {
        out.push("Budget for " + id + ": $" + oldUsers[id] + " \u2192 $" + newUsers[id] + "/day");
      }
    });
    Object.keys(oldUsers).forEach(function (id) {
      if (!(id in newUsers)) {
        out.push("REMOVE budget for " + id + " (this key would spend uncapped)");
      }
    });

    var oldFb = (settingsSaved.fallback || []).join(", ");
    var newFb = (settingsDraft.fallback || []).join(", ");
    if (oldFb !== newFb) {
      out.push("Fallback models: [" + oldFb + "] \u2192 [" + newFb + "]");
    }
    return out;
  }

  function saveSettings() {
    setSettingsStatus("Saving...");
    fetch("/dashboard/api/settings", {
      method: "PUT",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(settingsDraft),
    })
      .then(function (r) {
        // Say what to do about an expired session, not just "HTTP 401".
        if (r.status === 401) {
          throw new Error("Your session expired. Reload the page and log in again.");
        }
        return r.json().then(function (body) {
          if (!r.ok) {
            // A rejection means nothing changed. Show the server's reason.
            throw new Error((body.error && body.error.message) || "HTTP " + r.status);
          }
          return body;
        });
      })
      .then(function (applied) {
        var issued = applied.issued_keys;
        // Reset both copies to what the server applied, so the next diff
        // compares against what is really live.
        settingsDraft = applied;
        settingsSaved = JSON.parse(JSON.stringify(applied));
        renderSettings();

        if (issued && Object.keys(issued).length) {
          // New keys are shown once. The server never sends them again.
          var lines = Object.keys(issued).map(function (id) {
            return id + ": " + issued[id];
          });
          setSettingsStatus(
            "Saved. New virtual key(s) — copy now, won't be shown again: " + lines.join("  |  "),
            false
          );
        } else {
          setSettingsStatus("Saved. Changes are live now.");
        }
      })
      .catch(function (err) {
        setSettingsStatus(err.message, true);
      });
  }

  // Used by switchView and the tab-close handler. It compares against the
  // saved state instead of a dirty flag, so undoing an edit by hand counts
  // as no change.
  function hasUnsavedSettings() {
    if (!settingsDraft || !settingsSaved) return false;
    // The two cache inputs only reach the draft on Save, so read them
    // from the form.
    var enabledEl = document.getElementById("set-cache-enabled");
    var ttlEl = document.getElementById("set-cache-ttl");
    if (enabledEl && enabledEl.checked !== settingsSaved.cache_enabled) return true;
    if (ttlEl && parseInt(ttlEl.value, 10) !== settingsSaved.cache_ttl_seconds) return true;
    return describeChanges().length > 0;
  }

  // Closing the tab or reloading, which switchView never sees.
  window.addEventListener("beforeunload", function (e) {
    if (state.view === "settings" && hasUnsavedSettings()) {
      e.preventDefault();
      e.returnValue = "";
    }
  });

  initSettings();
})();
