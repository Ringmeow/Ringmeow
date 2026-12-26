// Runs the Dashboard's activity reporting from admin_assets/dashboard.js with a
// controlled clock, timers and network, and checks how it behaves
// (CodeRabbit, PR #21). Run by TestActivityReportingBehaviour.
"use strict";
const fs = require("fs");
const src = fs.readFileSync(process.argv[2], "utf8");
const start = src.indexOf("// The Dashboard signs out after 30 minutes without use.");
const end = src.indexOf("\n})();\n", start);
if (start < 0 || end < 0) { console.log("FAIL could not find the activity code"); process.exit(1); }
const block = src.slice(start, end + 7);
const MIN = 60000;

// network(now) returns a status number, "drop" for a network error, or
// "hold" to keep the response pending until the steps call release().
async function scenario(network, steps) {
  let now = 1_000_000;
  const timers = [], reports = [], listeners = {}, docListeners = {}, held = [];
  let signedOut = 0;
  const document = {
    visibilityState: "visible",
    querySelector: s => (s.includes("token") ? { value: "t" } : {}),
    addEventListener: (k, f) => { docListeners[k] = f; },
  };
  const window = { addEventListener: (k, f) => { (listeners[k] ||= []).push(f); } };
  const fetch = async (url, opts) => {
    reports.push({ at: now, ago: Number(opts.body.get("ago")), keepalive: opts.keepalive });
    let r = network(now);
    if (r === "hold") r = await new Promise(resolve => held.push(resolve));
    if (r === "drop") throw new TypeError("network error");
    return { status: r };
  };
  const setTimeout = (f, ms) => { timers.push({ f, at: now + ms }); return timers.length; };
  const clearTimeout = id => { if (id) timers[id - 1].f = null; };
  new Function("Date", "document", "window", "fetch", "setTimeout", "clearTimeout", "signedOut", block)(
    { now: () => now }, document, window, fetch, setTimeout, clearTimeout, () => { signedOut++; });
  const settle = () => new Promise(r => setImmediate(r));
  const until = async t => {
    for (;;) {
      const next = timers.filter(x => x.f && x.at <= t).sort((a, b) => a.at - b.at)[0];
      if (!next) break;
      now = Math.max(now, next.at); // a suspended tab runs overdue timers late
      const f = next.f; next.f = null; f();
      await settle();
    }
    now = t;
  };
  const api = {
    get now() { return now; },
    wait: async ms => until(now + ms),
    click: async () => { listeners.pointerdown.forEach(f => f()); await settle(); },
    hide: async () => { document.visibilityState = "hidden"; docListeners.visibilitychange(); await settle(); },
    // The page goes away for good: the tab closes, or a navigation or reload
    // that does not keep it.
    close: async () => { listeners.pagehide.forEach(f => f({ persisted: false })); await settle(); },
    // A navigation that keeps the page in the back/forward cache.
    park: async () => { listeners.pagehide.forEach(f => f({ persisted: true })); await settle(); },
    sleep: ms => { now += ms; }, // the tab is suspended: no timers run
    // Releases the oldest held response, or the newest with newest: true.
    release: async (result, newest = false) => { (newest ? held.pop() : held.shift())(result); await settle(); await settle(); },
    reports, timers: () => timers.filter(x => x.f).length, signedOut: () => signedOut,
  };
  await steps(api);
  return api;
}

let failed = 0;
const check = (name, ok, detail) => { console.log(`${ok ? "PASS" : "FAIL"} ${name}${ok ? "" : " " + JSON.stringify(detail)}`); if (!ok) failed++; };

(async () => {
  let clicked;
  // 1. The report sent as the tab is hidden fails once; it is retried a minute
  //    later with the input's true age, then nothing is left waiting.
  let fail = 0;
  let s = await scenario(now => (now === fail ? "drop" : 200), async t => {
    await t.wait(70_000); await t.click();          // reported at once
    await t.wait(10_000); await t.click(); clicked = t.now;
    await t.wait(5_000); fail = t.now; await t.hide();
    await t.wait(60 * MIN);
  });
  check("dropped report is retried a minute later with its true age",
    s.reports.length === 3 && s.reports[1].keepalive === true && s.reports[2].at - s.reports[1].at === MIN &&
    s.reports[2].at - s.reports[2].ago === clicked && s.timers() === 0, s.reports);

  // 2. A 5xx is retried too; a 403 and a 401 are not, and 401 signs out.
  for (const [status, retried] of [[503, true], [403, false], [401, false]]) {
    let first = true;
    s = await scenario(() => (first ? (first = false, status) : 200), async t => {
      await t.wait(70_000); await t.click(); await t.wait(10 * MIN);
    });
    check(`status ${status} ${retried ? "is" : "is not"} retried`,
      s.reports.length === (retried ? 2 : 1) && s.signedOut() === (status === 401 ? 1 : 0), { reports: s.reports, out: s.signedOut() });
  }

  // 3. Fresh input while a retry waits goes out when its own minute is up,
  //    not at the retry's later time, and carries the latest input's age.
  fail = 0;
  s = await scenario(now => (now === fail ? "drop" : 200), async t => {
    await t.wait(70_000); await t.click();          // reported at once
    await t.wait(1_000); await t.click();           // waits for its minute
    await t.wait(29_000); fail = t.now; await t.hide();  // fails, retry in 60 s
    await t.wait(10_000); await t.click(); clicked = t.now;
    await t.wait(10 * MIN);
  });
  const fresh = s.reports[2];
  check("fresh input is not held back by a waiting retry",
    s.reports.length === 3 && fresh.at === s.reports[0].at + 1_000 + MIN && fresh.at - fresh.ago === clicked &&
    fresh.at < s.reports[1].at + MIN && s.timers() === 0, s.reports);

  // 4. A retry whose tab slept past the 30 minutes sends nothing.
  fail = 0;
  s = await scenario(now => (now === fail ? "drop" : 200), async t => {
    await t.wait(70_000); await t.click();
    await t.wait(10_000); await t.click();
    await t.wait(5_000); fail = t.now; await t.hide();
    t.sleep(40 * MIN); await t.wait(1);
    await t.wait(60 * MIN);
  });
  check("a retry after the tab slept past 30 minutes sends nothing",
    s.reports.length === 2 && s.timers() === 0, s.reports);

  // 4b. The same, but the tab is hidden before the overdue retry runs.
  fail = 0;
  s = await scenario(now => (now === fail ? "drop" : 200), async t => {
    await t.wait(70_000); await t.click();
    await t.wait(10_000); await t.click();
    await t.wait(5_000); fail = t.now; await t.hide();
    t.sleep(40 * MIN); await t.hide();
    await t.wait(60 * MIN);
  });
  check("a slept tab hidden before its overdue retry sends nothing",
    s.reports.length === 2 && s.timers() === 0, s.reports);

  // 5. With Ringmeow never reachable the retries stop before the input is 30
  //    minutes old, and no timer is left.
  s = await scenario(() => "drop", async t => {
    await t.wait(70_000); await t.click(); await t.wait(120 * MIN);
  });
  const last = s.reports[s.reports.length - 1];
  check("retries stop before the input is 30 minutes old",
    last.ago >= 29 * MIN && last.ago < 30 * MIN && s.reports.length === 30 && s.timers() === 0, { n: s.reports.length, last });

  // 5b. Input arrives while a report is still on its way; it is reported when
  //     its minute is up whether that report then succeeds or fails, and a
  //     failure of the older report is not retried (CodeRabbit, PR #21).
  for (const result of [200, "drop", 503]) {
    let hold = true;
    s = await scenario(() => (hold ? (hold = false, "hold") : 200), async t => {
      await t.wait(70_000); await t.click();          // report on its way
      await t.wait(20_000); await t.click(); clicked = t.now;
      await t.wait(5_000); await t.release(result);
      await t.wait(10 * MIN);
    });
    const later = s.reports[1];
    check(`input during a report that ends ${result} is reported once its minute is up`,
      s.reports.length === 2 && later && later.at === s.reports[0].at + MIN && later.at - later.ago === clicked && s.timers() === 0, s.reports);
  }

  // 5c. An older report fails only after newer input has been reported: the
  //     older input is not retried, as the newer report covered it.
  {
    let hold = true;
    s = await scenario(() => (hold ? (hold = false, "hold") : 200), async t => {
      await t.wait(70_000); await t.click();          // report on its way
      await t.wait(20_000); await t.click();          // reported at its minute
      await t.wait(50_000); await t.release("drop");  // the old report fails
      await t.wait(10 * MIN);
    });
    check("an older report failing after a newer one is not retried",
      s.reports.length === 2 && s.timers() === 0, s.reports);
  }

  // 5d. Two reports on their way at once; the newer finishes first and
  //     succeeds, then the older fails: nothing more is sent.
  s = await scenario(() => "hold", async t => {
    await t.wait(70_000); await t.click();          // report A on its way
    await t.wait(20_000); await t.click();          // report B at its minute
    await t.wait(45_000); await t.release(200, true);    // B succeeds first
    await t.release("drop");                              // then A fails
    await t.wait(10 * MIN);
  });
  check("newer report finishing first, then the older failing, sends nothing more",
    s.reports.length === 2 && s.timers() === 0, s.reports);

  // 5e. Two clicks in the same millisecond: the older report failing after
  //     the newer one succeeded is not retried (CodeRabbit, PR #21).
  {
    let n = 0;
    s = await scenario(() => (n++ === 0 ? "hold" : 200), async t => {
      await t.wait(70_000); await t.click(); await t.click(); // same instant
      await t.wait(70_000); await t.release("drop");
      await t.wait(10 * MIN);
    });
    check("clicks in the same millisecond: the older failure is not retried",
      s.reports.length === 2 && s.timers() === 0, s.reports);
  }

  // 5f. During an outage, hiding the tab again does not send a waiting retry
  //     early; closing the tab sends it once (CodeRabbit, PR #21).
  s = await scenario(() => "drop", async t => {
    await t.wait(70_000); await t.click();          // fails, retry in 60 s
    await t.wait(10_000); await t.hide();
    await t.wait(10_000); await t.hide();
    await t.wait(10_000);
  });
  check("hiding the tab does not send a waiting retry early",
    s.reports.length === 1, s.reports);
  s = await scenario(() => "drop", async t => {
    await t.wait(70_000); await t.click();
    await t.wait(10_000); await t.close();
  });
  check("closing the tab sends a waiting retry once",
    s.reports.length === 2 && s.reports[1].keepalive === true, s.reports);

  // 5g. During an outage, leaving for a page that keeps this one in the
  //     back/forward cache does not send a waiting retry early, however
  //     often it happens; the retry still goes when its minute is up.
  s = await scenario(() => "drop", async t => {
    await t.wait(70_000); await t.click();          // fails, retry in 60 s
    await t.wait(10_000); await t.park();
    await t.wait(10_000); await t.park();
    await t.wait(30_000);                           // 50 s after the failure
    clicked = t.reports.length;           // reports so far
    await t.wait(10_000);                           // the retry's minute is up
  });
  check("leaving a page kept in the back/forward cache does not send a retry early",
    clicked === 1 && s.reports.length === 2 && s.reports[1].at - s.reports[0].at === MIN, s.reports);

  // 5h. Input waiting for its minute is still sent when the page is parked.
  s = await scenario(() => 200, async t => {
    await t.wait(70_000); await t.click();
    await t.wait(10_000); await t.click();          // waits for its minute
    await t.wait(5_000); await t.park();
  });
  check("input waiting for its minute is sent when the page is parked",
    s.reports.length === 2 && s.reports[1].keepalive === true, s.reports);

  // 6. Without input nothing is ever sent.
  s = await scenario(() => 200, async t => { await t.wait(120 * MIN); await t.hide(); });
  check("no input, no reports and no timers", s.reports.length === 0 && s.timers() === 0, s.reports);

  process.exit(failed ? 1 : 0);
})();
