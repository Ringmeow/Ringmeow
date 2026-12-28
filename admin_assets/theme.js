// Dark mode, for whoever chooses it: light is the default (John, 2026-12-28).
// Runs before the page is drawn, so it never flashes. The choice is kept in
// this browser; "Automatic" follows the device.
(() => {
  const key = "Ringmeow.appearance";
  const device = window.matchMedia("(prefers-color-scheme: dark)");
  let here = "light"; // for this page, if the browser keeps nothing
  const saved = () => { try { return localStorage.getItem(key) || "light"; } catch { return here; } };
  const apply = choice => document.documentElement.toggleAttribute("data-dark", choice === "dark" || (choice === "auto" && device.matches));
  apply(saved());
  device.addEventListener?.("change", () => apply(saved()));
  window.addEventListener("storage", () => { // changed in another tab
    apply(saved());
    for (const select of document.querySelectorAll("[data-appearance]")) select.value = saved();
  });
  document.addEventListener("DOMContentLoaded", () => {
    for (const select of document.querySelectorAll("[data-appearance]")) {
      select.value = saved();
      select.closest("[hidden]")?.removeAttribute("hidden");
      select.addEventListener("change", () => {
        here = select.value;
        try {
          if (select.value === "light") localStorage.removeItem(key);
          else localStorage.setItem(key, select.value);
        } catch { /* private browsing: for this page only */ }
        apply(select.value);
      });
    }
  });
})();
