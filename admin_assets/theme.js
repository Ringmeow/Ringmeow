// Dark mode. Runs before the page is drawn, so it never flashes light. The
// choice is kept in this browser; "Automatic" follows the device.
(() => {
  const key = "Ringmeow.appearance";
  const device = window.matchMedia("(prefers-color-scheme: dark)");
  const saved = () => { try { return localStorage.getItem(key) || "auto"; } catch { return "auto"; } };
  const apply = choice => document.documentElement.toggleAttribute("data-dark", choice === "dark" || (choice !== "light" && device.matches));
  apply(saved());
  device.addEventListener?.("change", () => apply(saved()));
  window.addEventListener("storage", () => apply(saved()));
  document.addEventListener("DOMContentLoaded", () => {
    for (const select of document.querySelectorAll("[data-appearance]")) {
      select.value = saved();
      select.closest("[hidden]")?.removeAttribute("hidden");
      select.addEventListener("change", () => {
        try {
          if (select.value === "auto") localStorage.removeItem(key);
          else localStorage.setItem(key, select.value);
        } catch { /* private browsing: for this page only */ }
        apply(select.value);
      });
    }
  });
})();
