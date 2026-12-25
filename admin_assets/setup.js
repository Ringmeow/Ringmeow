(() => {
  const storageKey = "Ringmeow.dashboardSetup";
  const params = new URLSearchParams(location.search);
  const field = document.getElementById("setup-code");
  if (!field) {
    const passwordView = document.querySelector("[data-linux-setup]");
    const restoreView = document.getElementById("setup-restore-view");
    const welcome = document.getElementById("setup-welcome");
    // Navigation only. Never store passwords, setup tokens or authentication state here.
    const guide = "Ringmeow.guide";
    if (params.has("signedout") || params.get("setup") === "restore") sessionStorage.removeItem(guide);
    if (params.get("setup") === "complete" && sessionStorage.getItem(guide) === "creating") {
      sessionStorage.setItem(guide, "security");
    }
    if (welcome && passwordView) {
      passwordView.querySelector("form").addEventListener("submit", () => sessionStorage.setItem(guide, "creating"));
      const flow = params.get("setup");
      const invalid = passwordView.querySelector('[role="status"]');
      welcome.hidden = !!invalid || flow === "new" || (flow === "restore" && !!restoreView);
      passwordView.hidden = !welcome.hidden;
    }
    if (passwordView && restoreView && params.get("setup") === "restore") {
      passwordView.hidden = true;
      restoreView.hidden = false;
    }
    sessionStorage.removeItem(storageKey);
    const loginView = document.getElementById("login-view");
    const returnView = params.get("view") || "";
    if (loginView && /^[a-z][a-z0-9-]{0,39}$/.test(returnView)) loginView.value = returnView;
    return;
  }
  const supplied = /^#setup=([0-9a-f]{64})$/.exec(location.hash);
  if (supplied) {
    history.replaceState(null, "", location.pathname + location.search);
    sessionStorage.setItem(storageKey, supplied[1]);
  }
  const restore = document.getElementById("setup-restore-view");
  if (restore && params.get("setup") === "restore") {
    document.getElementById("setup-password-view").hidden = true;
    restore.hidden = false;
  }
  const code = sessionStorage.getItem(storageKey);
  for (const flow of ["setup", "restore"]) {
    const input = document.getElementById(flow + "-code");
    if (!input) continue;
    if (code && /^[0-9a-f]{64}$/.test(code)) {
      input.value = code;
      document.getElementById(flow + "-submit").disabled = false;
    } else {
      document.getElementById(flow + "-unavailable").hidden = false;
    }
  }
})();
