// No eval, inline handlers or innerHTML
// Progressive enhancement for the read-only UI; every page works without it.
(() => {
  const root = document.documentElement;
  root.classList.add("js-enhanced");
  const live = document.getElementById("live");

  // Copy: data-copy holds the text, data-copy-target names an element to copy.
  const copyText = async (text) => {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      try { await navigator.clipboard.writeText(text); return true; } catch (e) { /* fall through */ }
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed"; // CSSOM, not an inline style attribute
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try { ok = document.execCommand("copy"); } catch (e) { /* ok stays false */ }
    ta.remove();
    return ok;
  };
  document.addEventListener("click", async (ev) => {
    const btn = ev.target.closest("[data-copy], [data-copy-target]");
    if (!btn) return;
    const target = btn.dataset.copyTarget && document.getElementById(btn.dataset.copyTarget);
    const text = target ? target.textContent.trim() : btn.dataset.copy;
    if (text == null || !(await copyText(text))) return;
    const label = btn.dataset.label || btn.textContent;
    btn.dataset.label = label;
    btn.textContent = "Copied";
    if (live) live.textContent = (btn.getAttribute("aria-label") || "Text").replace(/^Copy /, "") + " copied";
    clearTimeout(btn.timer);
    btn.timer = setTimeout(() => {
      btn.textContent = label;
      if (live) live.textContent = "";
    }, 1500);
  });

  // Times: show the viewer's local time first, then the UTC instant.
  const fmt = new Intl.DateTimeFormat(undefined, { day: "numeric", month: "short", year: "numeric", hour: "2-digit", minute: "2-digit" });
  const localTimes = () => {
    document.querySelectorAll("time[datetime]").forEach((el) => {
      const d = new Date(el.getAttribute("datetime"));
      if (!isNaN(d)) el.title = fmt.format(d) + " (local) · " + el.getAttribute("datetime");
    });
  };
  localTimes();
  document.addEventListener("htmx:afterSwap", localTimes);

  // htmx swaps: "Load more" focuses the first new row; a filter swap says its
  // result line. The live region is cleared so an identical message repeats.
  const say = (msg) => {
    if (!live) return;
    live.textContent = "";
    setTimeout(() => { live.textContent = msg; }, 50);
  };
  let more = null;
  document.addEventListener("htmx:beforeRequest", (ev) => {
    const el = ev.detail.elt;
    const body = el.matches && el.matches("[data-more]") ? el.closest("tbody") : null;
    more = body ? { body, from: body.rows.length - 1, noun: el.dataset.more } : null;
  });
  document.addEventListener("htmx:afterSwap", (ev) => {
    if (more) {
      const fresh = Array.from(more.body.rows).slice(more.from).filter((tr) => !tr.querySelector("td.more-row"));
      const n = fresh.length;
      if (n) {
        fresh[0].tabIndex = -1;
        fresh[0].focus();
        say(n + " more " + (n === 1 ? more.noun.replace(/s$/, "") : more.noun) + " loaded");
      }
      more = null;
      return;
    }
    const el = ev.detail.elt;
    const target = ev.detail.target;
    if (el && el.matches && el.matches(".filter-form") && target) {
      const line = target.querySelector(".list-bar .hint, .empty-state p");
      if (line) say(line.textContent.trim().replace(/\s+/g, " "));
    }
  });

  const box = document.getElementById("search-q"), out = document.getElementById("search-results");
  const hits = () => out ? [...out.querySelectorAll("a")] : [];

  // Keyboard: "/" search, arrows in results, g r repositories, ? keys.
  const dialog = document.getElementById("keys");
  let armed = 0;
  document.addEventListener("keydown", (ev) => {
    if (ev.ctrlKey || ev.metaKey || ev.altKey) return;
    const el = ev.target, list = hits();
    if (el === box && ev.key === "ArrowDown" && list.length) { ev.preventDefault(); list[0].focus(); return; }
    if (el.closest?.("input, textarea, select, [contenteditable]:not([contenteditable=false])")) return;
    if (ev.key === "/" && box) { ev.preventDefault(); box.focus(); return; }
    const at = list.indexOf(el), step = ev.key === "ArrowDown" ? 1 : ev.key === "ArrowUp" ? -1 : 0;
    if (at >= 0 && step) { ev.preventDefault(); (list[at + step] || box).focus(); return; }
    if (at >= 0 && ev.key === "Escape") box.focus();
    else if (ev.key === "?" && dialog?.showModal) dialog.open ? dialog.close() : dialog.showModal();
    else if (ev.key === "g") armed = Date.now();
    else if (ev.key === "r" && Date.now() - armed < 1000) location.href = "/ui/repos";
    else if (ev.key !== "Shift") armed = 0;
  });

  // A session that ended mid-page: sign in, then come back here.
  document.addEventListener("htmx:responseError", (ev) => {
    if (ev.detail.xhr && ev.detail.xhr.status === 401) {
      location.href = "/auth/login?next=" + encodeURIComponent(location.pathname + location.search);
    }
  });
})();
