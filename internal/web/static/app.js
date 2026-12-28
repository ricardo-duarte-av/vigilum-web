// Vigilum: small progressive enhancements. Everything works without it.
document.addEventListener("DOMContentLoaded", () => {
  // On narrow screens the feed list starts collapsed above the articles.
  if (window.matchMedia("(max-width: 52rem)").matches) {
    document.querySelectorAll("details.sidebar-box").forEach((d) => d.removeAttribute("open"));
  }
});

// Live updates. The server says *that* something changed (read or starred
// elsewhere, new articles, feeds changed); the page then asks what its rows
// and counts look like now. Without JavaScript the page is just static.
(() => {
  const root = document.querySelector("[data-live]");
  if (!root || !window.EventSource || !window.fetch) return;

  let timer = 0;
  let busy = false;
  let again = false;
  const schedule = () => {
    clearTimeout(timer);
    timer = setTimeout(refresh, 300);
  };

  const events = new EventSource("/events");
  events.addEventListener("changed", schedule);
  events.addEventListener("new", schedule);
  // After a reconnect, events may have been missed.
  let connected = false;
  events.addEventListener("open", () => {
    if (connected) schedule();
    connected = true;
  });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) schedule();
  });

  async function refresh() {
    if (busy) {
      again = true;
      return;
    }
    busy = true;
    try {
      const ids = [...new Set([...document.querySelectorAll("[data-entry]")].map((el) => el.dataset.entry))];
      const params = new URLSearchParams({ ids: ids.slice(0, 500).join(",") });
      if (root.dataset.upTo) {
        params.set("up_to", root.dataset.upTo);
        params.set("scope", root.dataset.scope || "all");
        params.set("id", root.dataset.id || "0");
      }
      const resp = await fetch("/live/state?" + params, { headers: { Accept: "application/json" }, credentials: "same-origin" });
      if (resp.ok) apply(await resp.json());
    } catch (_) {
      // Offline or signed out: the next event or visit retries.
    } finally {
      busy = false;
      if (again) {
        again = false;
        schedule();
      }
    }
  }

  function apply(state) {
    for (const [id, st] of Object.entries(state.entries || {})) {
      const row = document.getElementById("e" + id);
      if (row) row.classList.toggle("read", st.read);
      document.querySelectorAll(`[data-entry="${id}"]`).forEach((form) => setToggle(form, st));
    }
    const c = state.counts || {};
    setCount(document.querySelector('[data-total="unread"]'), c.unread);
    setCount(document.querySelector('[data-total="starred"]'), c.starred);
    document.querySelectorAll("[data-feed]").forEach((el) => setCount(el, (c.feeds || {})[el.dataset.feed]));
    document.querySelectorAll("[data-folder]").forEach((el) => setCount(el, (c.folders || {})[el.dataset.folder]));
    if (root.dataset.upTo) showNewer(state.newer || 0);
  }

  // Matches StarButton and ReadButton in reader.templ.
  function setToggle(form, st) {
    const button = form.querySelector("button");
    const value = form.querySelector('input[name="value"]');
    if (!button || !value) return;
    if (form.dataset.toggle === "star") {
      value.value = st.starred ? "0" : "1";
      button.classList.toggle("on", st.starred);
      button.setAttribute("aria-pressed", String(st.starred));
      button.title = st.starred ? "Unstar" : "Star";
      button.textContent = st.starred ? "★" : "☆";
    } else {
      value.value = st.read ? "0" : "1";
      button.classList.toggle("on", !st.read);
      button.title = st.read ? "Mark as unread" : "Mark as read";
      button.textContent = st.read ? "○" : "●";
    }
    button.setAttribute("aria-label", button.title);
  }

  function setCount(el, n) {
    if (!el) return;
    let span = el.querySelector(":scope > .count");
    if (n > 0) {
      if (!span) {
        span = document.createElement("span");
        span.className = "count";
        el.appendChild(span);
      }
      span.textContent = String(n);
    } else if (span) {
      span.remove();
    }
  }

  // "3 new articles": a link that reloads the list, never a jump under the reader.
  function showNewer(n) {
    let pill = root.querySelector(".live-new");
    if (n <= 0) {
      if (pill) pill.remove();
      return;
    }
    if (!pill) {
      pill = document.createElement("a");
      pill.className = "live-new";
      pill.setAttribute("role", "status");
      const head = root.querySelector(".pane-head");
      if (head) head.after(pill);
      else root.prepend(pill);
    }
    const url = new URL(location.href);
    url.searchParams.delete("before");
    pill.href = url.pathname + url.search;
    pill.textContent = n === 1 ? "1 new article" : `${n} new articles`;
  }
})();
