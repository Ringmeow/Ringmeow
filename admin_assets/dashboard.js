"use strict";

const navigation = document.querySelector(".top");
if (navigation && "ResizeObserver" in window) {
  new ResizeObserver(() => {
    document.documentElement.style.setProperty("--navigation-height", navigation.offsetHeight + "px");
  }).observe(navigation);
}

const whatsapp = document.getElementById("wa-status");
const sip = document.getElementById("sip-status");
const sipUsers = document.getElementById("registered-sip-users");
const overviewAccounts = new Map(Array.from(document.querySelectorAll("[data-overview-account]"), (row) => [Number(row.dataset.overviewAccount), row]));
const overviewDND = document.getElementById("overview-dnd-state");
const linkedCount = document.getElementById("overview-linked-count");
const linkWarning = document.getElementById("link-warning");
const linkWarningList = document.getElementById("link-warning-list");
const sharedLineStatus = document.getElementById("shared-line-status");
const sharedLineToggle = document.getElementById("shared-line-toggle");
const sipDeviceRows = new Map(Array.from(document.querySelectorAll("[data-sip-device]"), row => [row.dataset.sipDevice,row]));
const overviewDeviceRows = new Map(Array.from(document.querySelectorAll("[data-overview-sip-device]"), row => [row.dataset.overviewSipDevice,row]));
const accounts = new Map(Array.from(document.querySelectorAll("[data-account]"), (row) => [
  Number(row.dataset.account),
  row,
]));

// Badges show a short form; keep this in step with badgeText in Go.
const badgeText = {"Registered": "Online", "Waiting for registration": "Offline", "No SIP extension assigned": "No number"};

function showState(element, value) {
  const badge = element.classList.contains("overview-badge") || "short" in element.dataset;
  element.textContent = badge && badgeText[value] ? badgeText[value] : value;
  if (badge) element.title = value;
  element.dataset.state = value;
}

const addPhone = document.querySelector("[data-add-phone]");

// showAddPhone follows the Add a phone window: waiting, then the phone found.
function showAddPhone(state) {
  const parts = [];
  if (state.Active && state.Until) {
    const until = new Date(state.Until);
    parts.push("Waiting for a phone until " + until.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) + ".");
  }
  if (state.Found) parts.push("Found number " + state.Found.User + " at " + state.Found.Address + ". Reload the page to see it in the list.");
  addPhone.querySelector("[data-add-phone-status]").textContent = parts.join(" ");
  addPhone.querySelector("[data-add-phone-start]").hidden = !!state.Active;
  addPhone.querySelector("[data-add-phone-stop]").hidden = !state.Active;
}

// The address fields matter only for "Only these IP addresses".
const sipAccessForm = document.querySelector(".sip-access-form");
function showSIPAccess() {
  const home = sipAccessForm.querySelector('input[name="sip-access"][value="home"]').checked;
  for (const field of sipAccessForm.querySelectorAll("[data-sip-exact]")) field.hidden = home;
  for (const field of sipAccessForm.querySelectorAll("[data-sip-home]")) field.hidden = !home;
  // Add a phone saves an address, so it belongs to "Only these IP addresses".
  if (addPhone) addPhone.hidden = home;
}
if (sipAccessForm) {
  sipAccessForm.addEventListener("change", showSIPAccess);
  showSIPAccess();
}

// afterUpdateSignIn is the sign-in page to go to when an update signed the
// admin out. The section to come back to, "updated-from-" and the version the
// update started from (dots as hyphens, such as updated-from-1-0-31), lets
// Ringmeow choose after signing in: the main Dashboard if the new version is
// running (its "What's new" card is there), or Software updates if it is not
// (the reason is shown there).
function afterUpdateSignIn() {
  const from = (document.getElementById("update-progress")?.dataset.version || "").replace(/\./g, "-");
  return "/login?signedout=update&view=" + (/^[0-9][0-9-]{0,24}$/.test(from) ? "updated-from-" + from : "updates");
}

// signedOut goes to the sign-in page, which brings the admin back to the
// section they were on: the one named after # in the address, or else the
// one on screen (after saving, the address is the section's page, such as
// /webhook, with nothing after #).
function signedOut() {
  // While an update is being watched, signing in again should show how it
  // went, whichever request noticed (CodeRabbit, PR #18).
  if (document.getElementById("update-progress")) {
    window.location.replace(afterUpdateSignIn());
    return;
  }
  const valid = name => /^[a-z][a-z0-9-]{0,39}$/.test(name || "");
  let view = location.hash.slice(1);
  if (!valid(view)) view = document.querySelector("[data-dashboard-view]:not([hidden])")?.dataset.dashboardView;
  const back = valid(view) && view !== "overview" ? "&view=" + view : "";
  window.location.replace("/login?signedout=expired" + back);
}

// The Dashboard signs out after 30 minutes without use. Moving between its
// sections does not reach Ringmeow, so clicking, typing or scrolling tells
// it the admin is still here, at most once a minute. Input in between is
// sent when the minute is up, saying how long ago it happened, so the 30
// minutes run from the admin's last input (CodeRabbit, PR #18). Refreshing
// the status by itself does not count.
(() => {
  const token = document.querySelector('input[name="token"]');
  if (!token || !document.querySelector("[data-dashboard-view]")) return;
  let sent = Date.now(); // loading the page counted as use
  let input = sent;
  let later = 0;
  let retrying = false; // the waiting timer is a retry, not the minute's wait
  let inputs = 0; // counts input events, so two in the same millisecond differ
  const send = async (leaving = false) => {
    clearTimeout(later); // a throttled timer may still be waiting
    later = 0;
    retrying = false;
    // Input over 30 minutes old cannot keep a session, so it is never sent,
    // even when a tab that slept past them is hidden before its overdue
    // timer runs (Codex, PR #21).
    if (Date.now() - input >= 1800000) return;
    const ago = Math.max(0, Date.now() - input);
    // The next minute runs from the input just reported, not from when this
    // was sent, so a report held up while the tab slept cannot hold back
    // fresh input past the 30 minutes (CodeRabbit, PR #19).
    sent = input;
    const reported = inputs;
    try {
      // keepalive lets the report finish after the tab has closed.
      const response = await fetch("/activity", { method: "POST", credentials: "same-origin", keepalive: leaving, body: new URLSearchParams({ token: token.value, ago: String(ago) }) });
      if (response.status === 401) signedOut();
      else if (response.status >= 500) retry(reported);
    } catch {
      // Ringmeow may be restarting, or the network dropped as the tab was
      // hidden; the status refresh notices a restart.
      retry(reported);
    }
  };
  // A report that did not reach Ringmeow keeps its input waiting and is tried
  // again a minute later, so switching tabs as the network drops cannot lose
  // it (CodeRabbit, PR #20). Only real input is ever retried, and input over
  // 30 minutes old cannot keep a session, so the retries stop then, even if
  // the tab slept past the 30 minutes while the retry waited. Input newer
  // than the failed report already has its own timer, and its report covers
  // the older input, so only a failure of the latest input is retried
  // (CodeRabbit, PR #21).
  const retry = reported => {
    if (reported !== inputs || later || Date.now() + 60000 - input >= 1800000) return;
    retrying = true;
    later = setTimeout(() => {
      later = 0;
      retrying = false;
      if (Date.now() - input < 1800000) send();
    }, 60000);
  };
  const stillHere = () => {
    input = Date.now();
    inputs++;
    const wait = sent + 60000 - input;
    if (wait <= 0) {
      send();
    } else if (!later || retrying) {
      // Fresh input is reported when its minute is up, never held back to a
      // retry's later time; that report carries the retried input too.
      clearTimeout(later);
      retrying = false;
      later = setTimeout(send, wait);
    }
  };
  for (const kind of ["pointerdown", "keydown", "wheel", "touchstart"]) {
    window.addEventListener(kind, stillHere, { passive: true, capture: true });
  }
  // Input still waiting for its minute is sent at once when the tab is hidden
  // or closed, so it is not lost (CodeRabbit, PR #19).
  // A waiting retry keeps its minute when the tab is only hidden, so switching
  // tabs during an outage does not send more often (CodeRabbit, PR #21). When
  // the page goes away for good (the tab closes, or a navigation or reload
  // that does not keep it) the retry is sent once, as its last chance. A page
  // kept in the back/forward cache (persisted) may come back with its timer,
  // so it keeps the minute's wait, and going back and forth during an outage
  // does not send more often either (CodeRabbit, PR #21 after release).
  const leaving = gone => {
    if (later && (gone || !retrying)) send(true);
  };
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") leaving(false);
  });
  window.addEventListener("pagehide", event => leaving(!event.persisted));
})();

async function refreshStatus() {
  try {
    const response = await fetch("/status", { cache: "no-store", credentials: "same-origin" });
    if (response.status === 401 || response.status === 403) {
      signedOut();
      return;
    }
    if (!response.ok) throw new Error("Status unavailable");
    {
      const status = await response.json();
      if (walkthrough) document.getElementById("sip-offline").hidden = true;
      showState(whatsapp, status.WhatsApp);
      showState(sip, status.SIP);
      if (sharedLineStatus && sharedLineToggle && typeof status.SharedLineEnabled === "boolean") {
        sharedLineStatus.textContent = status.SharedLineEnabled ? "Enabled" : "Disabled";
        sharedLineToggle.value = status.SharedLineEnabled ? "no" : "yes";
        sharedLineToggle.textContent = status.SharedLineEnabled ? "Disable shared line" : "Enable shared line";
        sharedLineToggle.classList.toggle("danger",status.SharedLineEnabled);
      }
      if (overviewDND) showState(overviewDND, status.DNDOverview);
      if (linkedCount) linkedCount.textContent = status.LinkedAccounts + (status.LinkedAccounts === 1 ? " linked account" : " linked accounts");
      if (sipUsers) {
        const devices = status.SIPDevices || [];
        const registered = devices.filter(device => device.State === "Registered").length;
        sipUsers.textContent = devices.length ? registered + " of " + devices.length + (devices.length === 1 ? " phone" : " phones") + " online" : status.RegisteredSIPUsers;
        sipUsers.hidden = !sipUsers.textContent;
      }
      for (const device of status.SIPDevices || []) {
        const overviewRow = overviewDeviceRows.get(device.IP);
        if (overviewRow) {
          showState(overviewRow.querySelector("[data-overview-sip-device-state]"), device.State);
          const users = (device.Extensions || []).map(extension => extension.User);
          overviewRow.querySelector("[data-overview-sip-extensions]").textContent = users.length ? users.join(", ") : "No extension assigned";
        }
        const row = sipDeviceRows.get(device.IP);
        if (!row) continue;
        showState(row.querySelector("[data-sip-device-state]"), device.State);
        const list = row.querySelector("[data-sip-extensions]");
        const rows = (device.Extensions || []).map(extension => {
          const item = document.createElement("li");
          item.textContent = "Username " + extension.User + " · " + (badgeText[extension.State] || extension.State);
          return item;
        });
        if (!rows.length) {
          const item = document.createElement("li");
          item.textContent = "No extension assigned. Assign one in WhatsApp accounts.";
          rows.push(item);
        }
        list.replaceChildren(...rows);
      }
      for (const row of document.querySelectorAll("[data-extension]")) {
        const state = (status.Extensions || {})[row.dataset.extension];
        if (state) showState(row.querySelector("[data-extension-state]"), state);
      }
      if (addPhone && status.AddPhone) showAddPhone(status.AddPhone);
      showHealth(status);
      showVoicemail(status);
      if (linkWarning && linkWarningList) {
        const offline = status.Accounts.filter(account => account.LinkWarning);
        linkWarningList.replaceChildren(...offline.map(account => {
          const item = document.createElement("li");
          const title = account.FriendlyName || "WhatsApp account " + account.Number;
          const number = account.Name || account.RemovedName;
          item.textContent = title + (number ? " (" + number + ")" : "") + ": disconnected since " + account.OfflineSince + ". " +
            (account.LinkRemoved ? "The link was removed on the phone. Pair it again. If it had its own SIP login, pairing the same number within 30 days brings it back." : "Ringmeow keeps trying to reconnect.");
          const token = document.querySelector('input[name="token"]');
          if (account.LinkRemoved && !account.PairingActive && account.WhatsApp === "Disconnected" && token) {
            const form = document.createElement("form");
            form.className = "pair-again";
            form.action = "/pair";
            form.method = "post";
            for (const [name, value] of [["token", token.value], ["id", account.ID]]) {
              const input = document.createElement("input");
              input.type = "hidden";
              input.name = name;
              input.value = value;
              form.append(input);
            }
            const button = document.createElement("button");
            const icon = document.createElement("span");
            icon.setAttribute("aria-hidden", "true");
            icon.textContent = "◉";
            button.append(icon, " Pair again");
            form.append(button);
            item.append(" ", form);
          }
          return item;
        }));
        linkWarning.hidden = offline.length === 0;
      }
      for (const account of status.Accounts) {
        const overviewRow = overviewAccounts.get(account.Number);
        if (overviewRow) {
          overviewRow.hidden = account.Hidden;
          overviewRow.querySelector(".overview-account-name").textContent = account.Name;
          overviewRow.querySelector(".overview-account-title").textContent = account.FriendlyName || "WhatsApp account " + account.Number;
          showState(overviewRow.querySelector(".overview-account-state"), account.WhatsApp);
        }
        const row = accounts.get(account.Number);
        if (!row) continue;
        row.hidden = account.Hidden;
        showState(row.querySelector(".account-state"), account.WhatsApp);
        row.querySelector(".account-name").textContent = account.Name;
        row.querySelector(".account-title").textContent = account.FriendlyName || "Account " + account.Number;
        const nameSettings = row.querySelector(".account-name-settings");
        if (nameSettings) {
          nameSettings.hidden = !account.CanSetSIP;
          const nameInput = nameSettings.querySelector("input[name=name]");
          if (nameSettings.dataset.nameAccount !== account.ID || !nameSettings.open) {
            nameInput.value = account.FriendlyName || "";
            nameSettings.dataset.nameAccount = account.ID;
          }
        }
        row.querySelector(".pair-status").textContent = account.Pairing;
        const accountRules = row.querySelector(".account-caller-rules");
        if (accountRules) accountRules.hidden = !account.CanSetSIP || accountRules.dataset.policyAccount !== account.ID;
        const rings = row.querySelector(".account-rings");
        const ringsShown = Boolean(rings && account.RingsFor && rings.dataset.ringsFor === account.RingsFor);
        if (rings) rings.hidden = !account.CanSetSIP || !ringsShown;
        const ringsReload = row.querySelector(".account-rings-reload");
        if (ringsReload) ringsReload.hidden = !account.CanSetSIP || ringsShown;
        row.querySelectorAll('input[name="id"]').forEach((input) => {
          if (!input.closest(".account-caller-rules")) input.value = account.ID;
        });
        row.querySelector('form[action="/pair"] button').disabled =
          account.PairingActive || account.WhatsApp !== "Disconnected";
        row.querySelector('form[action="/pair/cancel"]').hidden = !account.CanCancelPairing;
        const recovery = row.querySelector('form[action="/account-recovery"]');
        if (recovery) {
          recovery.hidden = !account.CanRemove;
          recovery.querySelector('[value="fix"]').hidden = !account.CanFix;
        }
        const unpair = row.querySelector(".unpair-form");
        if (unpair) {
          unpair.hidden = account.WhatsApp !== "Connected";
          unpair.querySelector("button").disabled = account.PairingActive;
        }
        const sipSettings = row.querySelector(".account-sip");
        if (sipSettings) {
          sipSettings.hidden = !account.CanSetSIP;
          sipSettings.querySelector(".account-sip-status").textContent =
            account.SIPUser ? account.SIPUser + " · " + account.SIP : "Shared line" + (account.SIP === "Disabled" ? " · Disabled" : "");
          sipSettings.querySelector(".use-shared").hidden = !account.SIPUser;
        }
        const qrBox = row.querySelector(".qr-box");
        const qrImage = qrBox.querySelector("img");
        if (account.QR) {
          const source = "/qr?id=" + encodeURIComponent(account.ID) + "&v=" + account.QRVersion;
          if (qrImage.getAttribute("src") !== source) qrImage.setAttribute("src", source);
        } else {
          qrImage.removeAttribute("src");
        }
        qrBox.hidden = !account.QR;
      }
    }
  } catch {
    if (walkthrough) document.getElementById("sip-offline").hidden = false;
    for (const row of accounts.values()) {
      row.querySelector(".pair-status").textContent = "Dashboard connection interrupted. Trying again.";
    }
  }
  window.setTimeout(refreshStatus, 3500);
}

for (const link of document.querySelectorAll("[data-reload]")) {
  link.addEventListener("click", event => {
    event.preventDefault();
    window.location.hash = "pairing";
    window.location.reload();
  });
}

// A page restored with the back button must ask again before a restart.
window.addEventListener("pageshow", () => {
  for (const field of document.querySelectorAll('input[name="restart-confirmed"]')) field.value = "";
});
document.addEventListener("submit", (event) => {
  if (event.target.matches('form[action="/shared-line"]') && event.submitter?.value === "no" &&
      !window.confirm("Disable the shared SIP line? Accounts using it will stop receiving and making new SIP calls.")) {
    event.preventDefault();
    return;
  }
  const plainConfirm = event.target.dataset.confirm;
  if (plainConfirm && !window.confirm(plainConfirm)) {
    event.preventDefault();
    return;
  }
  const restartConfirm = event.target.dataset.restartConfirm;
  if (restartConfirm) {
    // Password managers can fill in the admin password and submit the form
    // by themselves. Ringmeow only restarts once the person chooses OK here.
    const confirmed = event.target.querySelector('input[name="restart-confirmed"]');
    if (!window.confirm(restartConfirm)) {
      event.preventDefault();
      if (confirmed) confirmed.value = "";
      return;
    }
    if (confirmed) confirmed.value = "yes";
  }
  if (event.target.id === "restart-form" && !window.confirm("Restart Ringmeow? Active calls will end and you will need to sign in again.")) {
    event.preventDefault();
    return;
  }

  if (event.target.matches('form[action="/account-recovery"]')) {
    const fix = event.submitter?.value === "fix";
    const message = fix
      ? "Reset this saved link on this installation and show a new pairing code?"
      : "Remove this WhatsApp connection from this installation?";
    if (!window.confirm(message)) event.preventDefault();
  }
  if (event.target.id === "clear-calls" && !window.confirm("Clear the call history?")) {
    event.preventDefault();
    return;
  }
  if (event.target.matches(".unpair-form") && !window.confirm("Unpair this WhatsApp account? Its calls will stop forwarding until you pair it again.")) {
    event.preventDefault();
  }

  if (event.target.matches('form[action="/callers"], form[action="/account-callers"]') && event.submitter?.value === "remove" && !window.confirm("Remove this caller from its list?")) {
    event.preventDefault();
  }
});
const updateProgress = document.getElementById("update-progress");
if (updateProgress) {
  watchUpdate(updateProgress);
} else {
  window.setTimeout(refreshStatus, 1500);
}

// watchUpdate follows an update the user just started. The service stops
// while it installs, so failed requests mean "restarting", and a new
// version number means it finished without signing out. A signed-out
// answer can mean it came back (sessions do not survive a restart) or the
// 30-minute sign-out, so it sends the admin to sign in and see Software
// updates. Polling never counts as use: only the admin's own input does.
function watchUpdate(panel) {
  const text = document.getElementById("update-progress-text");
  const detail = document.getElementById("update-progress-detail");
  const started = Date.now();
  const waiting = text.textContent;
  const step = (name) => {
    let reached = false;
    for (const item of panel.querySelectorAll("[data-update-step]")) {
      item.classList.toggle("done", !reached && item.dataset.updateStep !== name);
      item.classList.toggle("active", item.dataset.updateStep === name);
      if (item.dataset.updateStep === name) reached = true;
    }
  };
  const finish = (message, destination) => {
    step("done");
    panel.querySelector('[data-update-step="done"]').classList.add("done");
    text.textContent = message;
    window.setTimeout(() => window.location.replace(destination), 2500);
  };
  const poll = async () => {
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), 5000);
    try {
      const response = await fetch("/status", { cache: "no-store", credentials: "same-origin", signal: controller.signal });
      if (response.status === 401 || response.status === 403) {
        // Signed out: Ringmeow restarted to install the update, or 30
        // minutes passed without use while it waited. Only signing in can
        // tell which, so stop here without saying it restarted or finished.
        text.textContent = "Sign in again to see how the update went.";
        detail.textContent = "Ringmeow may have restarted to install it, or signed you out after 30 minutes without use. The update carries on either way.";
        window.setTimeout(() => window.location.replace(afterUpdateSignIn()), 2500);
        return;
      }
      if (!response.ok) throw new Error("Status unavailable");
      const status = await response.json();
      if (status.Version && status.Version !== panel.dataset.version) {
        finish("Ringmeow is now on version " + status.Version + ". Reloading…", "/");
        return;
      }
      // Same version and still signed in: the service has not restarted
      // yet (a restart always signs everyone out), so keep waiting.
      step("wait");
      text.textContent = waiting;
      if (Date.now() - started > 180000) {
        detail.textContent = "Still waiting. An update starts only when no call is ringing or in progress. If nothing changes after your calls end, the update could not be verified and your current version was kept.";
      }
    } catch {
      step("restart");
      text.textContent = "Ringmeow is installing the update and restarting. This usually takes a minute or two.";
    } finally {
      window.clearTimeout(timer);
    }
    window.setTimeout(poll, 3000);
  };
  window.setTimeout(poll, 2000);
}

const pageRoot = document.querySelector(".dashboard-main");
const pages = new Map(Array.from(document.querySelectorAll("[data-dashboard-view]"), page => [page.dataset.dashboardView, page]));
const heading = document.getElementById("dashboard-heading");
const description = document.getElementById("dashboard-description");

function dashboardTarget(hash) {
  let id;
  try { id = decodeURIComponent(hash.replace(/^#/, "")); } catch { return null; }
  if (id === "overview") return { page: pages.get("overview"), target: null };
  let target = document.getElementById(id);
  if (!target && id && "household" in pageRoot.dataset) {
    // A page that was left out: say whose it is, and come back to it.
    target = document.getElementById("admin-only");
    document.getElementById("admin-sign-in").href = "/login?as=admin&view=" + encodeURIComponent(id);
  }
  const page = target?.closest("[data-dashboard-view]");
  return page ? { page, target } : null;
}

function showDashboardView(hash, scroll = false) {
  const found = dashboardTarget(hash) || dashboardTarget("#" + pageRoot.dataset.initialView);
  const page = found?.page || pages.get(pageRoot.dataset.initialView) || pages.get("overview");
  if (!page) return;
  // The original form controls remain mounted, including any unsaved changes.
  for (const entry of pages.values()) entry.hidden = entry !== page;
  renderGuide(page);
  // Form feedback belongs to the page that produced it, not every sidebar view.
  // Nested account anchors resolve to their containing settings page.
  for (const notice of document.querySelectorAll("[data-notice-view]")) {
    const origin = dashboardTarget("#" + notice.dataset.noticeView)?.page ||
      pages.get(notice.dataset.noticeView) || pages.get("overview");
    notice.hidden = origin !== page;
  }
  if (page instanceof HTMLDetailsElement) page.open = true;
  const target = found?.target;
  for (let element = target; element && element !== page; element = element.parentElement) {
    if (element instanceof HTMLDetailsElement) element.open = true;
  }
  // The page heading shows the same icon as the page's menu item.
  const menuIcon = document.querySelector('.dashboard-sidebar a[href="#' + page.dataset.dashboardView + '"] span[aria-hidden="true"]');
  if (menuIcon) {
    const icon = menuIcon.cloneNode(true);
    icon.className = "heading-icon";
    heading.replaceChildren(icon, page.dataset.title);
  } else {
    heading.textContent = page.dataset.title;
  }
  description.textContent = page.dataset.description;
  for (const link of document.querySelectorAll(".dashboard-sidebar a")) {
    if (link.hash === "#" + page.dataset.dashboardView) link.setAttribute("aria-current", "location");
    else link.removeAttribute("aria-current");
  }
  if (scroll) requestAnimationFrame(() => {
    if (target && target !== page) target.scrollIntoView({ block: "start" });
    else window.scrollTo({ top: 0 });
  });
}

document.addEventListener("click", event => {
  if (event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
  const link = event.target.closest('a[href^="#"]');
  if (!link || !dashboardTarget(link.hash)) return;
  event.preventDefault();
  if (location.hash !== link.hash) history.pushState(null, "", link.hash);
  showDashboardView(link.hash, true);
});
window.addEventListener("popstate", () => showDashboardView(location.hash, true));
window.addEventListener("hashchange", () => showDashboardView(location.hash, true));
document.documentElement.classList.add("dashboard-views");
// The guide uses existing authenticated forms and never submits settings on Next.
const guide = document.getElementById("setup-guide");
// Keep the same forms, CSRF tokens and live registration nodes in both views.
const walkthrough = document.getElementById("sip-walkthrough");
const sipSlots = [];
if (walkthrough) {
  for (const [key, selector] of Object.entries({
    device: 'form[action="/sip-devices"]',
    login: '#passwords input[value="sip"]',
    shared: ".shared-line-setting",
    status: "[data-sip-device-list]"
  })) {
    const element = document.querySelector(selector);
    if (!element) continue;
    const node = key === "login" ? element.form : element;
    const marker = document.createComment(key);
    node.before(marker);
    const slot = walkthrough.querySelector('[data-slot="' + key + '"]');
    sipSlots.push(active => {
      if (active) slot.append(node);
      else marker.after(node);
      if (key === "login") node.elements.guide.disabled = !active;
    });
    if (key === "login") {
      const flag = document.createElement("input");
      flag.type = "hidden";
      flag.name = "guide";
      flag.value = "sip";
      flag.disabled = true;
      node.append(flag);
    }
  }
  for (const input of document.querySelectorAll('input[name="sip-user"]')) {
    const form = input.form;
    const password = form.elements.replacement;
    const confirm = form.elements.confirmation;
    const tools = document.createElement("div");
    tools.className = "guide-actions";
    const generate = document.createElement("button");
    const reveal = document.createElement("button");
    generate.type = reveal.type = "button";
    generate.textContent = "Generate SIP password";
    function show(visible) {
      password.type = visible ? "text" : "password";
      reveal.textContent = visible ? "Hide SIP password" : "Show SIP password";
      reveal.setAttribute("aria-pressed", String(visible));
    }
    show(false);
    reveal.onclick = () => show(password.type === "password");
    generate.onclick = () => {
      if ((password.value || confirm.value) && !window.confirm("Replace the unsaved SIP password?")) return;
      password.value = confirm.value = Array.from(crypto.getRandomValues(new Uint8Array(16)),
        b => b.toString(16).padStart(2, "0")).join("");
      show(false);
      password.focus();
    };
    const note = document.createElement("p");
    note.className = "detail";
    note.textContent = "Copy the new SIP password to your device or password manager before saving. Ringmeow cannot show it again.";
    tools.append(generate, reveal);
    confirm.closest("label").after(tools, note);
    form.addEventListener("submit", () => show(false));
    document.addEventListener("visibilitychange", () => { if (document.hidden) show(false); });
  }
}
function showSIPGuide(active) {
  if (!walkthrough || walkthrough.hidden === !active) return;
  walkthrough.hidden = !active;
  for (const move of sipSlots) move(active);
  pages.get("sip-setup").classList.toggle("guided-sip", active);
  if (!active) {
    const password = document.querySelector('#passwords input[name="sip-user"]')?.form.elements.replacement;
    if (password?.type === "text") password.closest("form").querySelector('[aria-pressed="true"]').click();
  }
  if (active && location.pathname === "/password") walkthrough.querySelector(".sip-login").open = true;
}
const guideKey = "Ringmeow.guide";
const guideKindKey = "Ringmeow.guideKind"; // "phones" or "voicemail", once chosen
const justVoicemail = sessionStorage.getItem(guideKindKey) === "voicemail";
const steps = [
  ["kind", "What would you like?", "Choose how you will use Ringmeow. You can change your mind at any time: open this guide again under Help."],
  ["security", "Protect your sign-in", "Use an authenticator app for two-step verification (MFA). Save your recovery codes, then sign in again to continue."],
  ["connection", "Check your network", "Reserve the server IP address in your router. Review the ports below and save any changes before continuing. If the IP address changes, reopen the guide from the Dashboard."],
  ["outgoing", "Choose a dialling country", "Select your country and save below to dial national numbers, such as 07… for UK mobiles. If you skip this without selecting a country, use international numbers starting with + or 00. You can change this later in Outgoing calls."],
  ["sip-setup", "Connect a SIP device", "Follow the steps below to register a phone. Choose Skip for now to set it up later."],
  ["pairing", "Link WhatsApp", "Choose Pair WhatsApp, then scan the QR code from Linked devices on your phone. You can cancel pairing or leave this for later."],
  ["finish", "Finish setup", "The Dashboard shows whether everything is working. Press Ring my phones there to check your phones ring. You can reopen this guide at any time under Help."]
].filter(([key]) => !justVoicemail || (key !== "outgoing" && key !== "sip-setup"));
if (justVoicemail || "voicemailOnly" in pageRoot.dataset) steps[steps.length - 1][2] = "Ask someone to call you on WhatsApp and let it ring. Ringmeow takes a message, which you find under Voicemail. You can reopen this guide at any time under Help.";
let step = guide ? steps.findIndex(([key]) => key === sessionStorage.getItem(guideKey)) : -1;
function renderGuide(page) {
  if (!guide) return;
  pageRoot.querySelector(".intro").hidden = false;
  showSIPGuide(steps[step]?.[0] === "sip-setup" && page === pages.get("sip-setup"));
  guide.hidden = step < 0;
  if (step < 0) return;
  const [key,title,help] = steps[step];
  const last = key === "finish";
  const standalone = (last || key === "security" || key === "kind") && page === pages.get("overview");
  pageRoot.querySelector(".intro").hidden = standalone;
  if (standalone) page.hidden = true;
  document.getElementById("guide-title").textContent = title;
  document.getElementById("guide-help").textContent = help;
  document.getElementById("guide-progress").textContent = "Setup · Step " + (step+1) + " of " + steps.length;
  document.getElementById("guide-security").hidden = key !== "security";
  document.getElementById("guide-system").hidden = key !== "kind";
  document.getElementById("guide-next").hidden = key === "kind";
  document.getElementById("guide-back").hidden = step === 0;
  document.getElementById("guide-next").textContent = last ? "Finish" : "Next";
  document.getElementById("guide-skip").hidden = last;
  document.getElementById("guide-exit").hidden = last;
  document.getElementById("guide-voicemail").hidden = key !== "outgoing" && key !== "sip-setup";
  document.getElementById("guide-error").hidden = true;
}
function guideTarget() {
  return "#" + (pages.has(steps[step]?.[0]) ? steps[step][0] : "overview");
}
async function finishGuide() {
  const reminder = document.getElementById("guide-reminder");
  if (!reminder || reminder.hidden) return;
  const response = await fetch("/guide/finish", {method:"POST", body:new URLSearchParams({token:guide.dataset.token})});
  if (response.status !== 204) throw new Error("Save failed");
  reminder.hidden = true;
  document.getElementById("menu-offer")?.removeAttribute("hidden");
}
async function moveGuide(to) {
  const controls = guide.querySelectorAll("button");
  controls.forEach(button => button.disabled = true);
  try {
    if (steps[step]?.[0] === "pairing") {
      for (const form of document.querySelectorAll('#pairing form[action="/pair/cancel"]:not([hidden])')) {
        if (form.elements.id.value !== sessionStorage.getItem("Ringmeow.guidePair")) continue;
        const response = await fetch(form.action, {method:"POST", body:new URLSearchParams(new FormData(form))});
        if (!response.ok || !response.redirected || new URL(response.url).pathname !== "/") throw new Error();
        form.hidden = true;
      }
    }
    if (to >= steps.length) await finishGuide();
    sessionStorage.removeItem("Ringmeow.guidePair");
    step = to >= steps.length ? -1 : to;
    if (step < 0) sessionStorage.removeItem(guideKey);
    else sessionStorage.setItem(guideKey, steps[step][0]);
    history.replaceState(null, "", "/" + guideTarget());
    showDashboardView(location.hash, true);
    (step < 0 ? heading : document.getElementById("guide-title")).focus();
  } catch {
    const error = document.getElementById("guide-error");
    error.textContent = to >= steps.length ? "Could not save setup progress. Try again." : "Could not confirm cancellation. Check pairing and try again.";
    error.hidden = false;
  } finally {
    controls.forEach(button => button.disabled = false);
  }
}
if (guide) {
  const start = document.getElementById("guide-start");
  document.getElementById("pairing").addEventListener("submit", event => {
    if (steps[step]?.[0] === "pairing" && event.target.matches('form[action="/pair"]')) {
      sessionStorage.setItem("Ringmeow.guidePair", event.target.elements.id.value);
    }
  });
  document.getElementById("guide-reopen").onclick = () => moveGuide(0);
  if (start) {
    start.hidden = false;
    start.onclick = () => moveGuide(0);
    document.getElementById("guide-dismiss").onclick = () => finishGuide().catch(() => {
      document.getElementById("dismiss-error").hidden = false;
    });
  }
  document.getElementById("guide-next").onclick = () => moveGuide(step+1);
  document.getElementById("guide-skip").onclick = () => moveGuide(step+1);
  // The page loads again, with the steps for what was chosen.
  const choose = (kind, next) => {
    sessionStorage.setItem(guideKindKey, kind);
    sessionStorage.setItem(guideKey, next);
    location.assign(document.querySelector(".brand").href);
  };
  document.getElementById("guide-phones").onclick = () => choose("phones", "security");
  const chooseVoicemail = async next => {
    try {
      const reply = await fetch("/voicemail/on", { method: "POST", body: new URLSearchParams({ token: guide.dataset.token }) });
      if (reply.status !== 204) throw new Error();
      choose("voicemail", next);
    } catch {
      const error = document.getElementById("guide-error");
      error.textContent = "Could not turn on voicemail. Try again, or turn it on under Voicemail.";
      error.hidden = false;
    }
  };
  document.getElementById("guide-just-voicemail").onclick = () => chooseVoicemail("security");
  document.getElementById("guide-voicemail").onclick = () => chooseVoicemail("pairing");
  document.getElementById("guide-back").onclick = () => moveGuide(step-1);
  document.getElementById("guide-exit").onclick = () => moveGuide(-1);
}
showDashboardView(step >= 0 && (!location.hash || location.hash === "#passwords") && pageRoot.dataset.initialView === "overview" ? guideTarget() : location.hash, Boolean(location.hash));

document.addEventListener("reset", (event) => {
  if (event.target.matches(".callers .edit")) {
    const row = event.target.closest("details");
    row.open = false;
    row.querySelector("summary").focus();
  }
});

const weekdays = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];

function dndInput(type, caption, value) {
  const label = document.createElement("label");
  label.textContent = caption;
  const input = document.createElement("input");
  input.type = type;
  input.value = value;
  label.append(input);
  return { label, input };
}

function setupDND(form) {
  const editors = { weekly: [], calendar: [] };

  function addRow(kind, fields) {
    const row = document.createElement("fieldset");
    row.className = "dnd-row";
    const legend = document.createElement("legend");
    legend.textContent = kind === "weekly" ? "Weekly period" : "Calendar exception";
    row.append(legend);
    let selection;
    if (kind === "weekly") {
      const days = document.createElement("div");
      days.className = "dnd-days";
      selection = weekdays.map((day) => {
        const { label, input } = dndInput("checkbox", day, day);
        label.className = "inline-choice";
        input.checked = fields[0].split(",").includes(day);
        days.append(label);
        return input;
      });
      row.append(days);
    } else {
      const label = document.createElement("label");
      label.textContent = "During this period";
      selection = document.createElement("select");
      selection.append(new Option("Silence SIP calls", "quiet"), new Option("Allow calls during weekly quiet hours", "ring"));
      selection.value = fields[0];
      label.append(selection);
      row.append(label);
    }
    const times = document.createElement("div");
    times.className = "fields dnd-times";
    const type = kind === "weekly" ? "time" : "datetime-local";
    const start = dndInput(type, "Starts", fields[1]);
    const end = dndInput(type, "Ends", fields[2]);
    times.append(start.label, end.label);
    row.append(times);
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "logout";
    remove.textContent = "Remove period";
    const editor = { row, selection, start: start.input, end: end.input };
    remove.addEventListener("click", () => {
      row.remove();
      editors[kind] = editors[kind].filter((item) => item !== editor);
      form.querySelector('[data-dnd-add="' + kind + '"]').focus();
    });
    row.append(remove);
    form.querySelector('[data-dnd-rows="' + kind + '"]').append(row);
    editors[kind].push(editor);
    return editor;
  }

  for (const kind of Object.keys(editors)) {
    const field = form.elements.namedItem(kind);
    for (const line of field.value.split("\n").map((entry) => entry.trim()).filter(Boolean)) {
      addRow(kind, line.split(/\s+/));
    }
    form.querySelector('[data-dnd-add="' + kind + '"]').addEventListener("click", () => {
      const weekly = kind === "weekly";
      const editor = addRow(kind, weekly ? ["Mon,Tue,Wed,Thu,Fri", "22:00", "07:00"] : ["quiet", "", ""]);
      editor.start.focus();
    });
  }

  form.addEventListener("submit", (event) => {
    for (const [kind, entries] of Object.entries(editors)) {
      const records = [];
      for (const editor of entries) {
        const selection = kind === "weekly"
          ? editor.selection.filter((day) => day.checked).map((day) => day.value).join(",")
          : editor.selection.value;
        if (!selection || !editor.start.value || !editor.end.value) {
          event.preventDefault();
          const control = !selection ? editor.selection[0] : !editor.start.value ? editor.start : editor.end;
          const message = !selection ? "Choose at least one weekday." : "Choose both a start and end.";
          control.setCustomValidity(message);
          control.reportValidity();
          control.setCustomValidity("");
          return;
        }
        records.push([selection, editor.start.value, editor.end.value].join(" "));
      }
      form.elements.namedItem(kind).value = records.join("\n");
    }
  });
  form.querySelector(".dnd-text-inputs").hidden = true;
  form.querySelector(".dnd-controls").hidden = false;
}

for (const form of document.querySelectorAll('form[action="/dnd"]')) setupDND(form);


// Alerts: show the ring and e-mail settings only while their box is ticked.
// Without this script every field stays visible.
for (const fields of document.querySelectorAll("[data-alert-reveal]")) {
  const box = fields.closest("form").querySelector('input[name="' + fields.dataset.alertReveal + '"]');
  if (!box) continue;
  const update = () => { fields.hidden = !box.checked; };
  box.addEventListener("change", update);
  update();
}

// Alerts: the e-mail provider list fills in the server details, shows the
// provider's tips, and shows the typed details only for Other. Without this
// script the saved provider's tips and the server fields stay as sent.
const provider = document.querySelector('select[name="alert-provider"]');
if (provider) {
  const form = provider.closest("form");
  const field = name => form.querySelector('[name="' + name + '"]');
  const update = fill => {
    const choice = provider.value;
    for (const tip of form.querySelectorAll("[data-provider-tip]")) tip.hidden = tip.dataset.providerTip !== choice;
    const manual = form.querySelector("[data-provider-manual]");
    if (manual) manual.hidden = choice !== "other" && choice !== "";
    const option = provider.selectedOptions[0];
    if (!fill || !option || !option.dataset.host) return;
    field("alert-host").value = option.dataset.host;
    field("alert-port").value = option.dataset.port;
    field("alert-security").value = option.dataset.security;
    if (option.dataset.username) field("alert-username").value = option.dataset.username;
  };
  provider.addEventListener("change", () => update(true));
  update(false);

  // The admin password is asked for only when the e-mail settings or the
  // backup password change. The server decides the same way.
  const admin = document.getElementById("alerts-password");
  const guarded = ["alert-to", "alert-from", "alert-username", "alert-password", "alert-host", "alert-port", "alert-security", "alert-provider", "backup-mail-password"].map(field).filter(Boolean);
  const same = input => input.options ? (input.selectedOptions[0]?.defaultSelected || (input.selectedIndex === 0 && !input.querySelector("[selected]"))) : input.value === input.defaultValue;
  const ask = () => {
    const needed = "needed" in admin.dataset || !guarded.every(same);
    admin.hidden = !needed;
    admin.querySelector("input").required = needed;
  };
  form.addEventListener("input", ask);
  form.addEventListener("change", ask);
  // A password manager can fill in a field without a word: look once more.
  form.addEventListener("click", ask, true);
  ask();
}

// Overview headline: what stops calls from reaching the phones. Keep the
// wording in step with healthItems in dashboard_health.go.
function showHealth(status) {
  const health = document.getElementById("health");
  if (!health) return;
  const list = document.getElementById("health-list");
  const items = [];
  if (!status.LinkedAccounts) items.push(["Link your WhatsApp account.", "#pairing"]);
  for (const account of status.Accounts) {
    if (account.LinkWarning && !account.Hidden) items.push([(account.FriendlyName || "WhatsApp account " + account.Number) + " is disconnected from WhatsApp.", "#pairing"]);
  }
  const devices = status.SIPDevices || [];
  // Voicemail is on and no home phone is set up: nothing asks for one.
  const only = !!status.VoicemailOnly;
  if (!only && health.dataset.sip && !devices.length) items.push(["Set up a phone.", "#sip-setup"]);
  for (const device of only ? [] : devices) {
    const name = device.Name || device.IP;
    if (device.State === "Registered") continue;
    if (device.State === "No SIP extension assigned") items.push([name + " has no number assigned.", "#pairing"]);
    else if (!device.Name && /^(127\.|::1$)/.test(device.IP || "")) items.push(["No phone is set up yet. Add one under Phones.", "#sip-setup"]);
    else if (device.State === "Disabled") items.push([name + " can't ring: its line is turned off. Turn it on under Phones.", "#sip-setup"]);
    else items.push([name + " is offline. Check the phone's settings.", "#sip-setup"]);
  }
  const rows = Array.from(list.querySelectorAll("li[data-static]"));
  for (const [text, link] of items) {
    const item = document.createElement("li");
    const anchor = document.createElement("a");
    anchor.href = link;
    anchor.textContent = text + " ";
    const arrow = document.createElement("span");
    arrow.setAttribute("aria-hidden", "true");
    arrow.textContent = "›";
    anchor.append(arrow);
    item.append(anchor);
    rows.push(item);
  }
  list.replaceChildren(...rows);
  list.hidden = !rows.length;
  health.dataset.state = rows.length ? "attention" : "ok";
  health.querySelector(".health-icon").textContent = rows.length ? "!" : "✓";
  document.getElementById("health-title").textContent = !rows.length ? "Everything is working" : rows.length === 1 ? "1 thing needs attention" : rows.length + " things need attention";
  document.getElementById("health-detail").textContent = only ? (rows.length ? "Fix these so voicemail can take WhatsApp calls." : "Voicemail takes WhatsApp calls that nobody answers.") :
    rows.length ? "Fix these so WhatsApp calls can ring your phones." : "WhatsApp calls will ring your phones.";
  // The setup checklist ticks itself as steps are done.
  const step = name => document.querySelector('[data-guide-step="' + name + '"]');
  if (step("pair")) step("pair").classList.toggle("done", status.LinkedAccounts > 0);
  if (step("phone")) step("phone").classList.toggle("done", only || devices.some(device => device.State === "Registered"));
}

// Copy buttons next to the values a phone needs.
if (navigator.clipboard) {
  for (const value of document.querySelectorAll(".copy-value")) {
    if (!value.textContent.trim()) continue;
    const button = document.createElement("button");
    button.type = "button";
    button.className = "logout copy-button";
    button.textContent = "Copy";
    button.setAttribute("aria-label", "Copy " + value.textContent.trim());
    button.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(value.textContent.trim());
        button.textContent = "Copied";
      } catch {
        button.textContent = "Select and copy";
      }
      setTimeout(() => { button.textContent = "Copy"; }, 2000);
    });
    value.after(button);
  }
}

// On phones the menu folds away behind the Menu button in the top bar.
const menuToggle = document.querySelector(".menu-toggle");
const menu = document.getElementById("dashboard-menu");
if (menuToggle && menu) {
  // On phones the menu drops down just under the top bar, wherever the page
  // is scrolled to (see dashboard.css).
  const bar = document.querySelector(".dashboard-page > .top");
  const placeMenu = () => {
    if (bar) menu.style.setProperty("--menu-top", Math.round(bar.getBoundingClientRect().bottom + 8) + "px");
  };
  const setMenu = (open) => {
    if (open) placeMenu();
    menu.classList.toggle("open", open);
    menuToggle.setAttribute("aria-expanded", String(open));
  };
  // Keep the open menu under the bar if the bar or the window changes size,
  // for example when the phone is turned or the bar's buttons wrap.
  const replaceOpenMenu = () => {
    if (menu.classList.contains("open")) placeMenu();
  };
  window.addEventListener("resize", replaceOpenMenu);
  if (bar && "ResizeObserver" in window) new ResizeObserver(replaceOpenMenu).observe(bar);
  menuToggle.addEventListener("click", () => setMenu(!menu.classList.contains("open")));
  menu.addEventListener("click", (event) => {
    if (event.target.closest("a")) setMenu(false);
  });
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && menu.classList.contains("open")) {
      setMenu(false);
      menuToggle.focus();
    }
  });
}

// Advanced shows every page in the menu, without leaving the page you are on.
document.querySelector(".advanced")?.addEventListener("submit", async event => {
  event.preventDefault();
  const form = event.target, button = form.querySelector("button"), simple = form.elements.simple.value === "yes";
  const body = new URLSearchParams(new FormData(form));
  body.set("quiet", "yes");
  button.disabled = true;
  try {
    const reply = await fetch("/menu", { method: "POST", body });
    if (reply.status !== 204) throw new Error();
    menu.classList.toggle("simple", simple);
    form.elements.simple.value = simple ? "no" : "yes";
    button.setAttribute("aria-checked", String(!simple));
    for (const choice of document.querySelectorAll('#menu input[name="simple"]')) choice.checked = choice.value === (simple ? "yes" : "no");
    document.getElementById("menu-offer")?.remove();
  } catch {
    form.submit(); // the page that comes back says what is wrong
  } finally {
    button.disabled = false;
    button.focus();
  }
});

// showVoicemailCount puts the number of new messages in the menu, on the
// main page and on the Voicemail page.
function showVoicemailCount(count) {
  count = Math.max(count, 0);
  const badge = document.querySelector(".nav-count");
  if (badge) { badge.textContent = count; badge.setAttribute("aria-label", count + " new"); badge.hidden = !count; }
  const heading = document.getElementById("voicemail-new-count");
  if (heading) { heading.textContent = "· " + count + " new"; heading.hidden = !count; }
  const card = document.getElementById("voicemail-card-count");
  if (card) card.textContent = count ? count + " new" : "No new messages";
}

// showVoicemail follows /status. A message that came in after this page was
// loaded gets a link, instead of a list that changes while one is playing.
function showVoicemail(status) {
  if (!("VoicemailNew" in status)) return;
  showVoicemailCount(status.VoicemailNew);
  const arrived = document.getElementById("voicemail-arrived");
  if (arrived && status.VoicemailLatest && status.VoicemailLatest !== arrived.dataset.latest) arrived.hidden = false;
}
document.querySelector("#voicemail-arrived a")?.addEventListener("click", event => {
  event.preventDefault();
  location.hash = "voicemail";
  location.reload();
});

// The sound players on the Voicemail page: play, a bar and the time. The
// browser's own player stays if this script does not run.
const playIcon = '<svg viewBox="0 0 16 16" aria-hidden="true"><path d="M4 2.5v11l9-5.5z" fill="currentColor"/></svg>';
const pauseIcon = '<svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3.5 2.5h3v11h-3zM9.5 2.5h3v11h-3z" fill="currentColor"/></svg>';
for (const sound of document.querySelectorAll("#voicemail audio")) {
  const clock = seconds => Math.floor(seconds / 60) + ":" + String(Math.floor(seconds % 60)).padStart(2, "0");
  const length = () => Number.isFinite(sound.duration) && sound.duration > 0 ? sound.duration : Number(sound.dataset.seconds) || 0;
  const name = sound.getAttribute("aria-label");
  const player = document.createElement("div"), toggle = document.createElement("button"), bar = document.createElement("input"), time = document.createElement("span");
  player.className = "player";
  toggle.type = "button";
  toggle.className = "player-toggle";
  bar.type = "range"; bar.min = 0; bar.step = 0.1; bar.value = 0;
  bar.setAttribute("aria-label", "Position in: " + name);
  time.className = "player-time";
  const show = () => {
    const at = Math.min(sound.currentTime, length());
    bar.max = length() || 1;
    bar.value = at;
    bar.setAttribute("aria-valuetext", clock(at) + " of " + clock(Math.round(length())));
    time.textContent = clock(at) + " / " + clock(Math.round(length()));
    toggle.innerHTML = sound.paused ? playIcon : pauseIcon;
    toggle.setAttribute("aria-label", (sound.paused ? "Play: " : "Pause: ") + name);
  };
  toggle.addEventListener("click", () => {
    if (!sound.paused) { sound.pause(); return; }
    for (const other of document.querySelectorAll("#voicemail audio")) if (other !== sound) other.pause();
    sound.play().catch(() => { time.textContent = "Could not play"; });
  });
  bar.addEventListener("input", () => { sound.currentTime = Number(bar.value); show(); });
  for (const event of ["play", "pause", "timeupdate", "loadedmetadata", "seeked"]) sound.addEventListener(event, show);
  sound.addEventListener("ended", () => { sound.currentTime = 0; show(); });
  sound.controls = false;
  player.append(toggle, bar, time);
  sound.after(player);
  show();
}

// A field that is not right cannot be pointed at inside closed options.
document.addEventListener("invalid", event => {
  const options = event.target.closest(".more-options");
  if (options) options.open = true;
}, true);

// Voicemail: playing a message marks it as heard.
for (const player of document.querySelectorAll("[data-voicemail]")) {
  player.addEventListener("play", () => {
    const item = player.closest(".voicemail-message");
    if (!item.classList.contains("new") || item.dataset.telling) return; // once, also when paused and played again
    item.dataset.telling = "yes";
    const token = document.querySelector('#clear-voicemail [name="token"]').value;
    fetch("/voicemail/message", { method: "POST", body: new URLSearchParams({ token, id: player.dataset.voicemail, action: "heard" }) }).then(reply => {
      if (!reply.ok) return;
      item.classList.remove("new");
      item.querySelector(".voicemail-new")?.remove();
      showVoicemailCount(Number(document.querySelector(".nav-count").textContent) - 1);
    }).catch(() => {}).finally(() => { delete item.dataset.telling; });
  });
}
document.getElementById("clear-voicemail")?.addEventListener("submit", event => {
  if (!window.confirm("Delete all voicemail messages? They cannot be brought back.")) event.preventDefault();
});

// The greeting is turned into the format Ringmeow plays (16 kHz mono WAV)
// here in the browser, which can read whatever a phone or computer recorded.
const greetingForm = document.getElementById("greeting-form");
if (greetingForm) {
  const input = greetingForm.querySelector('input[type="file"]');
  const note = document.getElementById("greeting-status");
  const record = document.getElementById("greeting-record");
  const rate = 16000, longest = 60;
  const toWAV = async data => {
    const context = new (window.AudioContext || window.webkitAudioContext)();
    let sound;
    try { sound = await context.decodeAudioData(data); } finally { context.close(); }
    if (sound.duration > longest + 0.5) throw new Error("long");
    const length = Math.min(Math.ceil(sound.duration * rate), longest * rate);
    const offline = new OfflineAudioContext(1, Math.max(length, 1), rate);
    const source = offline.createBufferSource();
    source.buffer = sound;
    source.connect(offline.destination);
    source.start();
    const samples = (await offline.startRendering()).getChannelData(0);
    // An even, clear volume: the loudest moment at about 70 percent.
    let peak = 0;
    for (const sample of samples) peak = Math.max(peak, Math.abs(sample));
    const gain = peak > 0.001 ? Math.min(0.7 / peak, 8) : 1;
    const view = new DataView(new ArrayBuffer(44 + samples.length * 2));
    const text = (at, value) => { for (let i = 0; i < value.length; i++) view.setUint8(at + i, value.charCodeAt(i)); };
    text(0, "RIFF"); view.setUint32(4, 36 + samples.length * 2, true); text(8, "WAVEfmt ");
    view.setUint32(16, 16, true); view.setUint16(20, 1, true); view.setUint16(22, 1, true);
    view.setUint32(24, rate, true); view.setUint32(28, rate * 2, true); view.setUint16(32, 2, true); view.setUint16(34, 16, true);
    text(36, "data"); view.setUint32(40, samples.length * 2, true);
    samples.forEach((sample, i) => view.setInt16(44 + i * 2, Math.max(-1, Math.min(1, sample * gain)) * 32767, true));
    return new File([view], "greeting.wav", { type: "audio/wav" });
  };
  // The last choice counts: an earlier one may still be being prepared.
  let choice = 0, ready = false;
  const use = async (sound, mine) => {
    note.textContent = "Preparing the greeting…";
    try {
      const file = await toWAV(await sound.arrayBuffer());
      if (mine !== choice) return;
      const files = new DataTransfer();
      files.items.add(file);
      input.files = files.files;
      ready = true;
      note.textContent = "Ready. Press Save greeting to use it.";
    } catch (problem) {
      if (mine !== choice) return;
      input.value = "";
      note.textContent = problem.message === "long" ? "That recording is longer than 60 seconds. Choose a shorter one." : "This browser cannot read that sound file. Try an MP3, M4A or WAV file, or another browser.";
    }
  };
  input.addEventListener("change", async () => {
    const file = input.files[0], mine = ++choice;
    ready = false;
    if (!file) { note.textContent = ""; return; }
    if (file.size > 50 * 1024 * 1024) { input.value = ""; note.textContent = "That file is too large for a greeting."; return; }
    await use(file, mine);
  });
  greetingForm.addEventListener("submit", event => {
    if (event.submitter?.value === "reset") { input.value = ""; return; }
    if (!input.files.length) { event.preventDefault(); note.textContent = "Choose or record a greeting first."; }
    else if (!ready) { event.preventDefault(); note.textContent = "Still preparing the greeting. Press Save greeting again when it says Ready."; }
  });
  // Browsers allow the microphone only on HTTPS (or on this computer).
  if (navigator.mediaDevices?.getUserMedia && window.MediaRecorder) {
    record.hidden = false;
    const label = record.innerHTML;
    let recorder = null, asking = false;
    record.addEventListener("click", async () => {
      if (recorder) { recorder.stop(); return; }
      if (asking) return; // the browser is still asking for the microphone
      asking = true;
      let stream;
      try { stream = await navigator.mediaDevices.getUserMedia({ audio: true }); }
      catch { note.textContent = "The microphone could not be used. Allow it in the browser, or choose a recording instead."; return; }
      finally { asking = false; }
      const parts = [];
      let stopTimer = 0;
      recorder = new MediaRecorder(stream);
      recorder.addEventListener("dataavailable", event => parts.push(event.data));
      recorder.addEventListener("stop", async () => {
        clearTimeout(stopTimer);
        for (const track of stream.getTracks()) track.stop();
        recorder = null;
        record.innerHTML = label;
        ready = false;
        await use(new Blob(parts), ++choice);
      });
      recorder.start();
      record.textContent = "■ Stop recording";
      note.textContent = "Recording. Press Stop when you have finished (60 seconds at most).";
      stopTimer = setTimeout(() => recorder?.stop(), longest * 1000);
    });
  } else {
    note.textContent = "To record here, open the Dashboard over HTTPS. A recording made on your phone or computer works either way.";
  }
}
