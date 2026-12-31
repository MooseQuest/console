// Browser regression check for the Status page auto-refresh with dotted keys
// (issue #175). Not part of CI: it needs Node and Playwright browsers.
//
//   npm i playwright && npx playwright install chromium webkit
//   go build -o /tmp/console ./cmd/console
//   CONSOLE_BIN=/tmp/console node scripts/e2e/status-dotted-keys.mjs
//
// Starts a real `console serve` (SQLite, temp dir, loopback, 5s refresh), adds
// http components whose keys use dots, dashes, underscores and a colon, then
// per browser asserts: zero htmx:swapError, polls swap, keyboard focus stays on
// a dotted-key Check now button across polls, Check now posts exactly once,
// and zero CSP violations. Exits non-zero on any failure.
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium, webkit } from "playwright";

const bin = process.env.CONSOLE_BIN || "console";
const port = Number(process.env.PORT || 18583);
const base = `http://127.0.0.1:${port}`;
const keys = ["example.service", "a.b", "a-b", "a_b", "svc:one", "plain"];
const focusKey = "example.service";

const dir = mkdtempSync(join(tmpdir(), "console-e2e-"));
const srv = spawn(bin, ["serve", "-addr", `127.0.0.1:${port}`, "-db", join(dir, "c.db")], {
  env: { ...process.env, CONSOLE_AUTH: "disabled", CONSOLE_STATUS_REFRESH: "5s" },
  stdio: "ignore",
});
const stop = () => { srv.kill(); rmSync(dir, { recursive: true, force: true }); };
process.on("exit", stop);

async function waitUp() {
  for (let i = 0; i < 100; i++) {
    try { if ((await fetch(`${base}/healthz`)).ok) return; } catch {}
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error("server did not start");
}

let failed = 0;
const check = (ok, msg) => { console.log(`${ok ? "ok  " : "FAIL"} ${msg}`); if (!ok) failed++; };

async function run(name, type) {
  const browser = await type.launch();
  const page = await browser.newPage();
  const swapErrors = [], pageErrors = [], csp = [], posts = [];
  let polls = 0, swaps = 0;
  page.on("pageerror", (e) => pageErrors.push(String(e)));
  page.on("console", (m) => { if (/Content Security Policy|swapError/i.test(m.text())) csp.push(m.text()); });
  page.on("request", (r) => {
    if (r.method() === "POST" && /\/status\/.+\/check$/.test(r.url())) posts.push(r.url());
    if (r.url().endsWith("/status/fragment")) polls++;
  });
  await page.addInitScript(() => {
    window.__e = { swapError: 0, afterSwap: 0, csp: 0 };
    document.addEventListener("htmx:swapError", () => window.__e.swapError++);
    document.addEventListener("htmx:afterSwap", () => window.__e.afterSwap++);
    document.addEventListener("securitypolicyviolation", () => window.__e.csp++);
  });
  await page.goto(`${base}/status`);
  const btn = page.locator(`button[data-check-now]:has(.sr-only:text-is(" ${focusKey}"))`);
  await btn.waitFor();
  const idBefore = await btn.getAttribute("id");
  const ids = await page.$$eval("[id]", (els) => els.map((e) => e.id));
  check(new Set(ids).size === ids.length, `${name}: all element ids unique (${ids.length})`);
  check(ids.every((i) => /^[A-Za-z][A-Za-z0-9_-]*$/.test(i)), `${name}: all ids are plain identifiers`);

  await btn.focus();
  const p0 = polls;
  await page.waitForFunction(() => window.__e.afterSwap >= 2, null, { timeout: 20000 }).catch(() => {});
  await page.waitForTimeout(500); // let htmx:afterSettle run the focus restore
  const e = await page.evaluate(() => window.__e);
  swaps = e.afterSwap;
  check(e.swapError === 0, `${name}: htmx:swapError count ${e.swapError}`);
  check(swaps >= 2 && polls - p0 >= 2, `${name}: polls swapped (afterSwap ${swaps}, polls ${polls - p0})`);
  check((await btn.getAttribute("id")) === idBefore, `${name}: button id stable across polls`);
  const focused = await page.evaluate(() => document.activeElement && document.activeElement.id);
  check(focused === idBefore, `${name}: focus kept on dotted-key Check now (${focused})`);

  await btn.click();
  await page.waitForTimeout(1500);
  check(posts.length === 1, `${name}: Check now posted once (${posts.length})`);
  const e2 = await page.evaluate(() => window.__e);
  check(e2.swapError === 0, `${name}: htmx:swapError after Check now ${e2.swapError}`);
  check(e2.csp === 0 && csp.filter((t) => /Content Security Policy/i.test(t)).length === 0, `${name}: CSP violations ${e2.csp}`);
  check(pageErrors.length === 0, `${name}: page errors ${pageErrors.length} ${pageErrors[0] || ""}`);
  await browser.close();
}

try {
  await waitUp();
  for (const k of keys) {
    const r = await fetch(`${base}/api/components`, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ key: k, group: "G", provider: "http", config: { url: `${base}/healthz` } }),
    });
    if (!r.ok) throw new Error(`create ${k}: ${r.status} ${await r.text()}`);
  }
  await run("chromium", chromium);
  await run("webkit", webkit);
} finally {
  stop();
}
console.log(failed ? `${failed} check(s) failed` : "all checks passed");
process.exit(failed ? 1 : 0);
