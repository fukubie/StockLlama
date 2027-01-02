// Optional end-to-end checks. Start StockLlama first; then npm run test:gui.
// Defined by ui/app.js and used inside page.evaluate:
/* global boardData:writable, api, clickSquare, drawBoard, openRoom, playSounds, played, profile, replies, setCoachOpen, sounds, state */
const { chromium } = require("playwright");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");

(async () => {
  const options = { headless: true };
  if (process.env.CHROME_PATH) options.executablePath = process.env.CHROME_PATH;
  else if (process.platform === "win32")
    options.executablePath = path.join(
      process.env.PROGRAMFILES,
      "Google",
      "Chrome",
      "Application",
      "chrome.exe",
    );
  const browser = await chromium.launch(options);
  let page, originalSettings;
  try {
    page = await browser.newPage({ viewport: { width: 1200, height: 900 } });
    const errors = [];
    const percentages = [];
    page.on("pageerror", (e) => errors.push(e.message));
    // Chrome reports every CSP violation (such as a blocked inline style) as a console message.
    const cspViolations = [];
    const patternErrors = [];
    page.on("console", (m) => {
      if (m.text().includes("Content Security Policy"))
        cspViolations.push(m.text());
      // Chrome ignores a pattern attribute that is not valid with the regex v flag (#412).
      if (m.text().includes("Pattern attribute value"))
        patternErrors.push(m.text());
    });
    // An automated accessibility guard (#284). The CSP blocks addScriptTag, so the axe source runs
    // through page.evaluate, and a serious or critical violation fails the suite.
    const axeSource = fs.readFileSync(
      require.resolve("axe-core/axe.min.js"),
      "utf8",
    );
    const scanA11y = async (where) => {
      await page.evaluate(axeSource);
      // Every scanned page is checked in the dark theme and again in the light one (#389).
      for (const theme of ["dark", "light"]) {
        const bad = await page.evaluate(async (theme) => {
          const root = document.documentElement;
          if (theme === "light") root.dataset.theme = theme;
          const scheme = getComputedStyle(root).colorScheme;
          // Buttons fade between colours, so let that finish before measuring contrast.
          await Promise.allSettled(
            document.getAnimations().map((a) => a.finished),
          );
          const r = await window.axe.run(document, {
            resultTypes: ["violations"],
          });
          delete root.dataset.theme;
          if (scheme !== theme) return [`the ${theme} theme did not apply`];
          return r.violations
            .filter((v) => v.impact === "serious" || v.impact === "critical")
            .map(
              (v) =>
                `${v.id} (${v.impact}): ${v.nodes.length} node(s), first ${v.nodes[0].target.join(" ")}`,
            );
        }, theme);
        assert.deepEqual(
          bad,
          [],
          `${where}, ${theme} theme: serious or critical accessibility violations`,
        );
      }
    };
    page.on("response", async (r) => {
      if (r.url().endsWith("/api/progress")) {
        try {
          percentages.push((await r.json()).percent);
        } catch {
          // The page can navigate away before the body is read.
        }
      }
    });
    // Record each sound and still play it (#453).
    await page.addInitScript(() => {
      window.played = [];
      const play = HTMLMediaElement.prototype.play;
      HTMLMediaElement.prototype.play = function () {
        played.push(this.src.match(/(\w+)\.mp3$/)[1]);
        return play.call(this);
      };
    });
    const soundRequests = [];
    page.on("request", (r) => {
      if (r.url().endsWith(".mp3")) soundRequests.push(r.url());
    });
    await page.goto(process.env.STOCKLLAMA_URL || "http://127.0.0.1:8765");
    originalSettings = await page.evaluate(() =>
      fetch("/api/settings", {
        headers: {
          "X-StockLlama": document.querySelector("meta[name=session]").content,
        },
      }).then((r) => r.json()),
    );
    await page.waitForFunction(() =>
      document
        .querySelector("#engineNote")
        .textContent.includes("Stockfish ready"),
    );
    // The home checks below cover the tools in More options as well (#266).
    await page.evaluate(() => {
      document.querySelector("#moreOptions").open = true;
    });
    await scanA11y("home");
    // The landing card holds only the main action; the second account stays part of its form (#265).
    assert.deepEqual(
      await page
        .locator("#home .panel")
        .locator("input:visible, select:visible, button:visible")
        .evaluateAll((all) => all.map((e) => e.id)),
      ["site", "username", "learnButton"],
    );
    // The home page fills a wide window with two columns, keeps one on tablets and phones,
    // and the status and Cancel controls stay under the fetch card (#455).
    for (const width of [320, 390, 768, 1024, 1920]) {
      const where = `the home page at ${width}px`;
      await page.setViewportSize({ width, height: 900 });
      const home = await page.evaluate(() => {
        const card = document.querySelector("#learnForm").closest(".panel");
        const cardBox = card.getBoundingClientRect();
        const toolsBox = document
          .querySelector(".entry-tools")
          .getBoundingClientRect();
        const main = document.querySelector(".entry-main");
        return {
          scrolls: document.documentElement.scrollWidth > innerWidth,
          width: document.querySelector("#home").getBoundingClientRect().width,
          beside: toolsBox.left >= cardBox.right - 1,
          fits: cardBox.left >= 0 && toolsBox.right <= innerWidth + 0.5,
          controlsByCard: ["homeStatus", "cancelButton"].every((id) =>
            main.contains(document.getElementById(id)),
          ),
          mainAction: [...card.querySelectorAll(".primary")].filter((b) =>
            b.checkVisibility(),
          ).length,
        };
      });
      assert.equal(home.scrolls, false, `${where}: no sideways scroll`);
      assert.equal(home.fits, true, `${where}: the content fits`);
      assert.equal(
        home.controlsByCard,
        true,
        `${where}: the status and Cancel controls stay by the card`,
      );
      assert.equal(home.mainAction, 1, `${where}: the card holds one action`);
      assert.equal(
        home.beside,
        width >= 1001,
        `${where}: the tools sit ${width >= 1001 ? "beside" : "under"} the card`,
      );
      if (width === 1920)
        assert(
          home.width >= width * 0.6,
          `${where}: the content uses ${home.width}px of the window`,
        );
    }
    await page.setViewportSize({ width: 1200, height: 900 });
    for (const id of ["#otherSite", "#otherUsername"])
      assert.equal(
        await page.locator(id).evaluate((e) => e.form?.id),
        "learnForm",
      );
    for (const id of ["#username", "#otherUsername"])
      assert.deepEqual(
        await page.locator(id).evaluate((e) => {
          const valid = ["bad name!", "Good_na-me"].map((name) => {
            e.value = name;
            return e.checkValidity();
          });
          e.value = "";
          return valid;
        }),
        [false, true],
        `${id}: "bad name!" is refused and "Good_na-me" is accepted`,
      );
    assert.deepEqual(patternErrors, []);
    // Skip link and landmarks: the first Tab reaches the skip link, Enter moves focus to main (#246).
    const skip = page.locator(".skip-link");
    assert.equal(
      await skip.evaluate((e) => e.getBoundingClientRect().bottom <= 0),
      true,
    );
    await page.keyboard.press("Tab");
    assert.equal(
      await page.evaluate(() =>
        document.activeElement.classList.contains("skip-link"),
      ),
      true,
    );
    await page.waitForFunction(
      () =>
        document.querySelector(".skip-link").getBoundingClientRect().top >= 0,
    );
    await page.keyboard.press("Enter");
    await page.waitForFunction(() => document.activeElement.id === "main");
    assert.equal(
      await page
        .getByRole("complementary", {
          name: "Coach and notes",
          exact: true,
          includeHidden: true,
        })
        .count(),
      1,
    );
    for (const name of ["Player notes", "Coach"])
      assert.equal(
        await page
          .getByRole("region", { name, exact: true, includeHidden: true })
          .count(),
        1,
      );
    // Each view shows one h1, and the header shows the room controls only in the room (#246, #267).
    const roomControls = [
      "#back",
      "#playerTitle",
      "#modeButton",
      "#export",
      "#toggleCoach",
    ];
    const assertHeader = async (inRoom) => {
      assert.equal(await page.getByRole("heading", { level: 1 }).count(), 1);
      for (const id of roomControls)
        assert.equal(await page.locator("header " + id).isVisible(), inRoom);
      for (const id of ["#themeButton", "#soundButton", "#openSettings"])
        assert.equal(await page.locator("header " + id).isVisible(), true);
    };
    await assertHeader(false);
    // The header fits every width without overlaps, and its buttons are easy to tap on small screens (#450).
    const assertHeaderFits = async (view) => {
      for (const width of [320, 390, 768, 1024, 1280, 1920]) {
        const where = `${view} at ${width}px`;
        await page.setViewportSize({ width, height: 900 });
        const header = await page.evaluate(() => {
          const boxes = [
            ...document.querySelectorAll(".brand, #playerTitle, header button"),
          ]
            .filter((e) => e.checkVisibility())
            .map((e) => e.getBoundingClientRect());
          return {
            oneRow:
              Math.max(...boxes.map((b) => b.top)) <
              Math.min(...boxes.map((b) => b.bottom)),
            fits:
              document.documentElement.scrollWidth <= innerWidth &&
              boxes.every((b) => b.left >= 0 && b.right <= innerWidth),
            overlaps: boxes.some((a, i) =>
              boxes
                .slice(i + 1)
                .some(
                  (b) =>
                    a.left < b.right &&
                    b.left < a.right &&
                    a.top < b.bottom &&
                    b.top < a.bottom,
                ),
            ),
            buttonHeight: Math.min(
              ...[...document.querySelectorAll("header button")]
                .filter((e) => e.checkVisibility())
                .map((e) => e.getBoundingClientRect().height),
            ),
            nameWidth: document.querySelector("#playerTitle").clientWidth,
          };
        });
        assert.equal(header.fits, true, `the header fits, ${where}`);
        assert.equal(header.overlaps, false, `nothing overlaps, ${where}`);
        if (view === "room")
          assert(header.nameWidth >= 70, `the name is readable, ${where}`);
        if (width >= 1024)
          assert.equal(header.oneRow, true, `one header row, ${where}`);
        if (width <= 760)
          assert(header.buttonHeight >= 44, `buttons are 44px high, ${where}`);
      }
      await page.setViewportSize({ width: 1200, height: 900 });
    };
    await assertHeaderFits("home");
    // An older installed release shows the update note and the Update label; a matching or empty one keeps today's text.
    for (const [release, note, label] of [
      [
        "sf_17",
        "Stockfish update available (sf_17 → sf_18). Open Settings to install it.",
        "Update Stockfish",
      ],
      ["sf_18", "Stockfish ready", "Install Stockfish"],
      ["", "Stockfish ready", "Install Stockfish"],
    ]) {
      await page.route("**/api/state", async (route) => {
        const r = await route.fetch();
        return route.fulfill({
          response: r,
          json: {
            ...(await r.json()),
            engine_installed: true,
            engine_release: release,
            engine_release_pinned: "sf_18",
          },
        });
      });
      await page.reload();
      await page.waitForFunction(
        (n) => document.querySelector("#engineNote").textContent === n,
        note,
      );
      assert.equal(await page.locator("#installEngine").textContent(), label);
      await page.unroute("**/api/state");
    }
    await page.reload();
    await page.waitForFunction(() =>
      document
        .querySelector("#engineNote")
        .textContent.includes("Stockfish ready"),
    );
    // The classes of the icon parts in use, which differ between the two states of a toggle (#448).
    const shownIcon = (button) =>
      button
        .locator("[class]:visible")
        .evaluateAll((parts) => parts.map((e) => e.getAttribute("class")));
    // The header button switches themes and the choice survives a reload (#390).
    const assertTheme = async (p, theme, color, name) => {
      assert.deepEqual(
        await p.evaluate(() => [
          getComputedStyle(document.documentElement).colorScheme,
          document.querySelector("meta[name=theme-color]").content,
        ]),
        [theme, color],
      );
      const button = p.getByRole("button", { name, exact: true });
      await button.waitFor();
      // The icon is the theme the button switches to (#448).
      assert.deepEqual(await shownIcon(button), [
        theme === "dark" ? "sun" : "moon",
      ]);
    };
    // Hold app.js until the initial theme can be checked, before the main script runs (#405).
    const assertBeforeApp = async (p, theme) => {
      let resume;
      const delayed = new Promise((resolve) => {
        resume = resolve;
      });
      await p.route("**/app.js", async (route) => {
        await delayed;
        await route.continue();
      });
      const requested = p.waitForRequest("**/app.js");
      try {
        await p.reload({ waitUntil: "commit" });
        await requested;
        await p.locator("#themeButton").waitFor({ state: "attached" });
        assert.deepEqual(
          await p.evaluate(() => [
            document.documentElement.getAttribute("data-theme"),
            getComputedStyle(document.documentElement).colorScheme,
          ]),
          [theme === "light" ? "light" : null, theme],
        );
      } finally {
        resume();
        await p.waitForLoadState("load");
        await p.unroute("**/app.js");
      }
    };
    const dark = ["dark", "#262421", "Switch to light theme"];
    const light = ["light", "#f5f3ef", "Switch to dark theme"];
    await assertBeforeApp(page, "dark");
    await assertTheme(page, ...dark);
    await page.locator("#themeButton").click();
    await assertTheme(page, ...light);
    await assertBeforeApp(page, "light");
    await assertTheme(page, ...light);
    await page.locator("#themeButton").press("Enter");
    await assertTheme(page, ...dark);
    await page.reload();
    await assertTheme(page, ...dark);
    // An unknown saved value means dark.
    await page.evaluate(() => localStorage.setItem("theme", "other"));
    await assertBeforeApp(page, "dark");
    await assertTheme(page, ...dark);
    await page.evaluate(() => localStorage.removeItem("theme"));
    // With storage blocked the app still starts and the button still works.
    const blocked = await browser.newPage();
    await blocked.addInitScript(() =>
      Object.defineProperty(window, "localStorage", {
        get() {
          throw new DOMException("Blocked", "SecurityError");
        },
      }),
    );
    await blocked.goto(page.url());
    await blocked
      .locator("#engineNote", { hasText: "Stockfish ready" })
      .waitFor();
    await assertBeforeApp(blocked, "dark");
    await assertTheme(blocked, ...dark);
    await blocked.locator("#themeButton").click();
    await assertTheme(blocked, ...light);
    const blockedSound = blocked.getByRole("button", {
      name: "Sound",
      exact: true,
    });
    assert.equal(await blockedSound.getAttribute("aria-pressed"), "true");
    await blockedSound.click();
    assert.equal(await blockedSound.getAttribute("aria-pressed"), "false");
    assert.deepEqual(await shownIcon(blockedSound), ["off"]);
    await blocked.close();
    // More options starts open only when there are saved players (#266).
    const moreOptions = page.locator("#moreOptions");
    const assertMoreOptions = async (open) => {
      assert.equal(await moreOptions.evaluate((e) => e.open), open);
      for (const id of [
        "#otherSite",
        "#otherUsername",
        "#syncButton",
        "#downloadGames",
        "#importFile",
        "#importButton",
      ])
        assert.equal(await page.locator(id).isVisible(), open, id);
    };
    let savedPlayers;
    await page.route("**/api/state", async (route) => {
      const response = await route.fetch();
      const json = { ...(await response.json()), profiles: savedPlayers };
      return route.fulfill({ response, json });
    });
    for (savedPlayers of [["practicepartner"], []]) {
      await page.reload();
      await page
        .locator("#engineNote", { hasText: "Stockfish ready" })
        .waitFor();
      await assertMoreOptions(savedPlayers.length > 0);
      assert.equal(
        await page.locator("#loadButton").isVisible(),
        savedPlayers.length > 0,
      );
    }
    // The keyboard opens and closes it, right after the fetch button.
    await page.locator("#learnButton").focus();
    await page.keyboard.press("Tab");
    await page.keyboard.press("Enter");
    await assertMoreOptions(true);
    await page.keyboard.press("Space");
    await assertMoreOptions(false);
    // A wrong second name in the closed section opens it, so the browser can show what to fix.
    await page.locator("#username").fill("PracticePartner");
    await page.locator("#otherUsername").evaluate((e) => {
      e.value = "bad name!";
    });
    await page.locator("#learnButton").click();
    await assertMoreOptions(true);
    assert.equal(
      await page.evaluate(() => document.activeElement.id),
      "otherUsername",
    );
    await page.locator("#otherUsername").fill("");
    // The first saved player opens it on the way back home, and closing it lasts after that.
    const backHome = () =>
      Promise.all([
        page.waitForResponse("**/api/state"),
        page.locator("#back").evaluate((e) => e.click()),
      ]);
    await moreOptions.locator("summary").click();
    await assertMoreOptions(false);
    savedPlayers = ["practicepartner"];
    await backHome();
    await page.locator("#loadButton").waitFor();
    await assertMoreOptions(true);
    await moreOptions.locator("summary").click();
    savedPlayers = ["practicepartner", "sparringfriend"];
    await backHome();
    await page
      .locator("#saved option")
      .nth(1)
      .waitFor({ state: "attached" });
    await assertMoreOptions(false);
    await moreOptions.locator("summary").click();
    await page.unroute("**/api/state");
    // Set the viewport before opening each native dialog (#456).
    const dialogViewports = [
      { width: 320, height: 568 },
      { width: 844, height: 390 },
    ];
    const checkMobileDialog = async (selector, controls) => {
      const dialog = page.locator(selector);
      await dialog.waitFor({ state: "visible" });
      const bounds = await dialog.evaluate((el) => {
        const rect = el.getBoundingClientRect();
        return {
          documentFits: document.documentElement.scrollWidth <= document.documentElement.clientWidth,
          dialogFits: el.scrollWidth <= el.clientWidth,
          inViewport: rect.left >= 0 && rect.right <= innerWidth &&
            rect.top >= 0 && rect.bottom <= innerHeight,
        };
      });
      assert.equal(bounds.documentFits, true, `${selector} document overflow`);
      assert.equal(bounds.dialogFits, true, `${selector} horizontal overflow`);
      assert.equal(bounds.inViewport, true, `${selector} outside viewport`);
      for (const control of controls) {
        const element = dialog.locator(control);
        await element.scrollIntoViewIfNeeded();
        assert(await element.isVisible(), `${selector} ${control} hidden`);
        assert(await element.evaluate((el) => {
          const r = el.getBoundingClientRect();
          const d = el.closest("dialog").getBoundingClientRect();
          return r.left >= d.left && r.right <= d.right &&
            r.top >= d.top && r.bottom <= d.bottom;
        }), `${selector} ${control} unreachable`);
      }
      await page.keyboard.press("Escape");
      await dialog.waitFor({ state: "hidden" });
    };
    for (const viewport of dialogViewports) {
      await page.setViewportSize(viewport);
      // Each coach shows its own fields.
      for (const [provider, fields] of [
        ["builtin", []],
        ["ollama", ["#endpoint", "#folder", "#browse", "summary", "#model", "#detect"]],
        ["api", ["#endpoint", "#apiKey", "#clearKey", "#model", "#detect"]],
      ]) {
        await page.locator("#openSettings").click();
        await page.locator("#provider").selectOption(provider);
        await checkMobileDialog("#settingsDialog", [
          "#closeSettings", "#provider", ...fields, "#useGPU", "#engine",
          "#installEngine", "#settingsForm button[type=submit]",
        ]);
      }
    }
    await page.setViewportSize({ width: 1200, height: 900 });
    await page.locator("#openSettings").click();
    await page.locator("#settingsDialog").waitFor({ state: "visible" });
    await scanA11y("settings dialog");
    await page.locator("#provider").selectOption("ollama");
    assert.equal(await page.locator("#useGPU").isEnabled(), true);
    await page.locator("#useGPU").uncheck();
    await page.locator("#provider").selectOption("api");
    await page.locator("#endpoint").fill("https://example.com/v1");
    await page.locator("#apiKey").fill("gui-test-secret");
    await page.locator("#settingsForm button[type=submit]").click();
    await page.waitForFunction(() =>
      document.querySelector("#settingsStatus").textContent.startsWith("Saved"),
    );
    const publicState = await page.evaluate(() =>
      fetch("/api/state", {
        headers: {
          "X-StockLlama": document.querySelector("meta[name=session]").content,
        },
      }).then((r) => r.text()),
    );
    assert(!publicState.includes("gui-test-secret"));
    assert(!publicState.includes(process.env.USERPROFILE));
    assert.equal(
      await page.evaluate(() => fetch("/api/settings").then((r) => r.status)),
      403,
    );
    await page.locator("#clearKey").check();
    await page.locator("#provider").selectOption("builtin");
    await page.locator("#settingsForm button[type=submit]").click();
    await page.waitForFunction(
      () => document.querySelector("#apiKey").value === "",
    );
    await page.locator("#closeSettings").click();
    // Sync all games sends the selected account, waits for the job and shows its result. Mocked so no site is contacted.
    let syncBody, releaseSync;
    const syncHeld = new Promise((r) => (releaseSync = r));
    await page.route("**/api/sync", (route) => {
      syncBody = route.request().postDataJSON();
      return route.fulfill({ json: { started: true } });
    });
    await page.route("**/api/progress", async (route) => {
      await syncHeld;
      return route.fulfill({
        json: {
          busy: false,
          percent: 100,
          message: "Added 3 games (5 stored)",
        },
      });
    });
    await page.locator("#site").selectOption("lichess");
    await page.locator("#username").fill("SyncPartner");
    await page.locator("#syncButton").click();
    await page.waitForFunction(
      () =>
        document.querySelector("#syncButton").disabled &&
        document.querySelector("#learnButton").disabled,
    );
    releaseSync();
    await page.waitForFunction(
      () =>
        document.querySelector("#homeStatus").textContent ===
        "Added 3 games (5 stored)",
    );
    assert.deepEqual(syncBody, { site: "lichess", username: "SyncPartner" });
    // The result shows just before the page reads its state again and enables the buttons.
    await page.locator("#syncButton:enabled").waitFor();
    // Download games saves the stored PGN of the selected account.
    let pgnRequest;
    await page.route("**/api/games.pgn?*", (route) => {
      pgnRequest = route.request();
      return route.fulfill({
        body: '[Event "Sync"]\n\n1. e4 *\n',
        contentType: "application/x-chess-pgn",
      });
    });
    const [pgnDownload] = await Promise.all([
      page.waitForEvent("download"),
      page.locator("#downloadGames").click(),
    ]);
    assert.equal(pgnDownload.suggestedFilename(), "lichess-SyncPartner.pgn");
    assert.equal(
      new URL(pgnRequest.url()).search,
      "?site=lichess&username=SyncPartner",
    );
    assert.equal(
      pgnRequest.headers()["x-stockllama"],
      await page.locator("meta[name=session]").getAttribute("content"),
    );
    assert(
      fs
        .readFileSync(await pgnDownload.path(), "utf8")
        .startsWith('[Event "Sync"]'),
    );
    await page.unrouteAll();
    await page.locator("#site").selectOption("chesscom");
    // The site picker reaches preview and learn, and changing it needs a new preview. Mocked so no site is contacted.
    const sent = [];
    let sample = { available: 60, cached: false, recommended: 20 };
    await page.route("**/api/preview", (route) => {
      sent.push(["preview", route.request().postDataJSON()]);
      return route.fulfill({ json: sample });
    });
    await page.route("**/api/learn", (route) => {
      sent.push(["learn", route.request().postDataJSON()]);
      return route.fulfill({ json: {} });
    });
    await page.route("**/api/progress", (route) =>
      route.fulfill({
        json: { busy: false, percent: 0, message: "Cancelled" },
      }),
    );
    assert.equal(await page.locator("#site").inputValue(), "chesscom");
    await page.locator("#site").selectOption("lichess");
    await page.locator("#username").fill("PracticePartner");
    const checkPreviewError = async (message) => {
      await page.locator("#toast.error", { hasText: message }).waitFor();
      assert.equal(await page.locator("#homeStatus").textContent(), "");
    };
    await page.route(
      "**/api/preview",
      (route) => route.fulfill({ status: 503, json: { error: "Fetch failed" } }),
      { times: 1 },
    );
    await page.locator("#learnButton").click();
    await checkPreviewError("Fetch failed");
    await page.locator("#importFile").setInputFiles({
      name: "large.pgn",
      mimeType: "application/x-chess-pgn",
      buffer: Buffer.alloc(12 * 1024 * 1024 + 1),
    });
    await page.locator("#importButton").click();
    await checkPreviewError("Choose a file smaller than 12 MB");
    await page.locator("#learnButton").click();
    await page.locator("#samplePanel").waitFor({ state: "visible" });
    // The limit defaults to the recommendation and allows every available game, up to 50.
    assert.equal(await page.locator("#limit").getAttribute("max"), "50");
    assert.equal(await page.locator("#limit").inputValue(), "20");
    sample = { available: 2, cached: false, recommended: 1 };
    await page.locator("#site").selectOption("chesscom");
    await page.locator("#samplePanel").waitFor({ state: "hidden" });
    await page.locator("#site").selectOption("lichess");
    await page.locator("#learnButton").click();
    await page.locator("#samplePanel").waitFor({ state: "visible" });
    assert.equal(await page.locator("#limit").getAttribute("max"), "2");
    assert.equal(await page.locator("#limit").inputValue(), "1");
    await page.locator("#analyseButton").click();
    await page.waitForFunction(() =>
      document.querySelector("#homeStatus").textContent.startsWith("Cancelled"),
    );
    // The second account's help text is visible, linked, and fits narrow screens (#387).
    assert.equal(
      await page.locator("#otherUsername").getAttribute("aria-describedby"),
      "otherHelp",
    );
    for (const width of [760, 390]) {
      await page.setViewportSize({ width, height: 844 });
      assert(await page.locator("#otherHelp").isVisible());
      assert(
        await page.evaluate(
          () => document.documentElement.scrollWidth <= innerWidth,
        ),
      );
    }
    await page.setViewportSize({ width: 1200, height: 900 });
    // With the "Also include" row empty, the learn request is unchanged.
    assert.equal(await page.locator("#otherUsername").inputValue(), "");
    assert.deepEqual(sent, [
      ["preview", { site: "lichess", username: "PracticePartner" }],
      ["preview", { site: "lichess", username: "PracticePartner" }],
      ["learn", { username: "PracticePartner", site: "lichess", limit: 1 }],
    ]);
    // With it filled in, learn sends both accounts, the main one first.
    await page.locator("#otherSite").selectOption("chesscom");
    await page.locator("#otherUsername").fill("SparringFriend");
    await Promise.all([
      page.waitForResponse("**/api/learn"),
      page.locator("#analyseButton").click(),
    ]);
    await page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    assert.deepEqual(sent.at(-1), [
      "learn",
      {
        accounts: [
          { site: "lichess", username: "PracticePartner" },
          { site: "chesscom", username: "SparringFriend" },
        ],
        limit: 1,
      },
    ]);
    // Linked accounts learn from stored games; with none stored, the server's error is shown.
    await page.unroute("**/api/progress");
    await page.route("**/api/progress", (route) =>
      route.fulfill({
        json: {
          busy: false,
          percent: 0,
          message: "Failed",
          error: "no stored games for these accounts. Sync them first",
        },
      }),
    );
    await page.locator("#analyseButton").click();
    await page.waitForFunction(() =>
      document
        .querySelector("#toast.error")
        ?.textContent.includes("no stored games"),
    );
    await page.locator("#otherUsername").fill("");
    await page.locator("#toast").waitFor({ state: "hidden" });
    await page.unrouteAll();
    await page.locator("#site").selectOption("chesscom");
    // Real offline PGN import through the file picker.
    await page.locator("#username").fill("PracticePartner");
    await page.locator("#importFile").setInputFiles("examples/demo.pgn");
    await page.locator("#importButton").click();
    await page.locator("#samplePanel").waitFor({ state: "visible" });
    assert.equal(await page.locator("#limit").inputValue(), "1");
    // Cancel shows only while a job runs and returns to idle without an error.
    assert.equal(await page.locator("#cancelButton").isVisible(), false);
    await page.locator("#analyseButton").click();
    await page.locator("#cancelButton").click();
    await page.waitForFunction(() =>
      document.querySelector("#homeStatus").textContent.startsWith("Cancelled"),
    );
    await page.locator("#cancelButton").waitFor({ state: "hidden" });
    await page.locator("#waitBar").waitFor({ state: "hidden" });
    assert.equal(await page.locator("#room").isVisible(), false);
    assert.equal(await page.locator("#toast.error").isVisible(), false);
    await page.locator("#analyseButton").click();
    await page.locator("#room").waitFor({ state: "visible", timeout: 120000 });
    assert.equal(await page.locator("#homeStatus").textContent(), "Ready");
    assert.equal(await page.locator("#toast").isVisible(), false);
    // A linked account without stored games is named in the room, for longer than a usual toast (#386).
    const warning =
      "No stored games for SparringFriend on Lichess, so sync that account and build again to include them";
    await page.route("**/api/learn", (route) => route.fulfill({ json: {} }));
    await page.route("**/api/progress", (route) =>
      route.fulfill({ json: { busy: false, percent: 100, message: warning } }),
    );
    await page.locator("#back").click();
    await page.locator("#otherUsername").fill("SparringFriend");
    await page.locator("#analyseButton").click();
    await page.locator("#room").waitFor({ state: "visible" });
    assert.equal(await page.locator("#toast").textContent(), warning);
    await page.waitForTimeout(8000);
    assert.equal(await page.locator("#toast").isVisible(), true);
    await page.locator("#toast").waitFor({ state: "hidden" });
    await page.unrouteAll();
    await page.evaluate(() => {
      document.querySelector("#otherUsername").value = "";
    });
    assert.equal(await page.locator("#board button").count(), 64);
    // Biggest leaks: hidden for a profile without tagged mistakes, shown above the facts for one with them (#314).
    for (const id of ["#leaksTitle", "#leakHeadline", "#leaks"])
      assert.equal(await page.locator(id).isVisible(), false);
    const leaks = [
      "You lose the most points in the middlegame (3/4 mistakes)",
      "3 mistakes were hung pieces",
    ];
    await page.evaluate((leaks) => {
      state.profile = {
        ...state.profile,
        headline: "Hung pieces in the middlegame",
        leaks,
      };
      openRoom();
    }, leaks);
    assert.equal(
      await page.locator("#leakHeadline").textContent(),
      "Hung pieces in the middlegame",
    );
    assert.deepEqual(await page.locator("#leaks li").allTextContents(), leaks);
    assert.equal(await page.locator("#leaksTitle").isVisible(), true);
    await scanA11y("room");
    // axe skips the coordinates because a pseudo-element draws them, so check them here (#248).
    for (const square of ["a1", "h1"]) {
      const ratio = await page
        .locator(`[data-square=${square}]`)
        .evaluate((b) => {
          const luminance = (rgb) =>
            rgb
              .match(/\d+/g)
              .map((v) => v / 255)
              .map((v) =>
                v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4,
              )
              .reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i], 0);
          const [low, high] = [
            getComputedStyle(b, "::before").color,
            getComputedStyle(b).backgroundColor,
          ]
            .map(luminance)
            .sort((x, y) => x - y);
          return (high + 0.05) / (low + 0.05);
        });
      assert(ratio >= 4.5, `${square} coordinate contrast is ${ratio}`);
    }
    // The header is one row on desktop and never scrolls sideways, even with the longest name (#267).
    await assertHeader(true);
    const shortName = await page.evaluate(() => {
      const name = state.profile.username;
      state.profile.username = "W".repeat(30);
      openRoom();
      return name;
    });
    await assertHeaderFits("room");
    await page.evaluate((name) => {
      state.profile.username = name;
      openRoom();
    }, shortName);
    // On desktop the room fills the window: a large square board that keeps its size as moves are
    // added, and only the panel and the move list scroll (#268).
    await page.setViewportSize({ width: 1440, height: 900 });
    const layoutWith = (plies) =>
      page.evaluate((plies) => {
        const $ = (sel) => document.querySelector(sel);
        const { fen, history } = boardData;
        const leaks = [...$("#leaks").children];
        boardData.history = Array(plies).fill({ san: "Nf3", uci: "g1f3", fen });
        drawBoard();
        // The coach's hint stays in view under the notes and leaks, before the panel is scrolled.
        const hint = document.createRange();
        hint.selectNodeContents($("#coachText"));
        const hintBox = hint.getBoundingClientRect();
        const coachBox = $("#coachPanel").getBoundingClientRect();
        const stackBox = $(".stack").getBoundingClientRect();
        const hintVisible =
          hintBox.height > 0 &&
          hintBox.top >= Math.max(coachBox.top, stackBox.top) &&
          hintBox.bottom <= Math.min(coachBox.bottom, stackBox.bottom);
        // The first move also shows the note about an earlier position.
        $("#moveList button")?.click();
        for (let i = 0; i < 60; i++) $("#leaks").append(leaks[0].cloneNode(true));
        const box = (sel) => $(sel).getBoundingClientRect();
        const scrolls = (e) => e.scrollHeight > e.clientHeight;
        const root = document.documentElement;
        const result = {
          board: [box("#board").width, box("#board").height],
          hintVisible,
          panelWidth: box(".stack").width,
          panelScrolls: scrolls($(".stack")),
          listHeight: box("#moveList").height,
          listScrolls: scrolls($("#moveList")),
          listClear:
            box("#moves").left >= box("#board").right &&
            box("#moves").bottom <= box(".stack").top,
          pageScrolls: scrolls(root) || root.scrollWidth > innerWidth,
          // The move bar keeps the highlighted move in view (#262).
          currentInView:
            !plies ||
            ["#lastMove", "#firstMove"].every((id) => {
              $(id).click();
              const move = box("#moveList [aria-current]");
              const list = box("#moveList");
              return move.top >= list.top && move.bottom <= list.bottom;
            }),
        };
        $("#leaks").replaceChildren(...leaks);
        boardData.history = history;
        drawBoard();
        return result;
      }, plies);
    await page.waitForFunction(() =>
      document.querySelector("#coachText").textContent.startsWith("Play "),
    );
    const empty = await layoutWith(0);
    const [boardWidth, boardHeight] = empty.board;
    assert(boardWidth >= 700, `the board is ${boardWidth}px wide`);
    assert(Math.abs(boardWidth - boardHeight) < 1, "the board is square");
    for (const plies of [0, 2, 124]) {
      const layout = await layoutWith(plies);
      const where = `with ${plies} plies`;
      assert.deepEqual(layout.board, empty.board, `board size ${where}`);
      assert(layout.panelWidth >= 320, `panel width ${where}`);
      assert.equal(layout.panelScrolls, true, `the panel scrolls ${where}`);
      assert.equal(layout.pageScrolls, false, `no page scroll ${where}`);
      assert.equal(layout.hintVisible, true, `the hint is in view ${where}`);
      if (!plies) continue;
      assert(layout.listHeight >= 100, `the list is usable ${where}`);
      assert.equal(layout.listScrolls, plies > 100, `list scroll ${where}`);
      assert.equal(layout.listClear, true, `the list has its own room ${where}`);
      assert.equal(layout.currentInView, true, `current move in view ${where}`);
    }
    await page.setViewportSize({ width: 1200, height: 900 });
    // One focus ring for every control, drawn inside board squares so the board does not clip it (#245).
    const ringAfterTab = async (from) => {
      await page.locator(from).focus();
      await page.keyboard.press("Tab");
      return page.evaluate(() => {
        const e = document.activeElement,
          s = getComputedStyle(e);
        return {
          square: e.classList.contains("square"),
          visible: e.matches(":focus-visible"),
          style: s.outlineStyle,
          width: s.outlineWidth,
          offset: s.outlineOffset,
        };
      });
    };
    assert.deepEqual(await ringAfterTab("#move"), {
      square: false,
      visible: true,
      style: "solid",
      width: "3px",
      offset: "2px",
    });
    assert.deepEqual(await ringAfterTab("#soundButton"), {
      square: true,
      visible: true,
      style: "solid",
      width: "3px",
      offset: "-3px",
    });
    await page.locator("#closeCoach").click();
    assert.equal(
      await page.locator("#toggleCoach").getAttribute("aria-expanded"),
      "false",
    );
    await page.locator("#toggleCoach").click();
    assert.equal(
      await page.locator("#toggleCoach").getAttribute("aria-expanded"),
      "true",
    );
    assert(Number(await page.locator("#puzzleCount").textContent()) > 0);
    const e4 = await page.locator("[data-square=e4]").elementHandle();
    // Each square's accessible name gives its piece and state, without the glyph or coordinate (#258).
    const named = async (...names) => {
      for (const name of names)
        assert.equal(
          await page
            .locator("#board")
            .getByRole("button", { name, exact: true })
            .count(),
          1,
          name,
        );
    };
    await named("e2, white pawn", "e4, empty");
    await page.locator("[data-square=e2]").click();
    await named("e2, white pawn, selected", "e4, empty, legal move");
    await page.locator("[data-square=e5]").click();
    await named("e2, white pawn", "e4, empty");
    await page.locator("[data-square=e2]").click();
    await page.locator("[data-square=e4]").click();
    await page.waitForFunction(() =>
      document.querySelector("#workStatus").textContent.includes("learned"),
    );
    await named("e2, empty", "e4, white pawn");
    // The move pair is announced once, by the hidden live region and not also by the status (#259).
    const announced = () => page.locator("#moveStatus").textContent();
    const statusLive = () =>
      page.locator("#workStatus").getAttribute("aria-live");
    assert.match(
      await announced(),
      /^You played e4\. Opponent played [a-z0-9 ,]+\.$/,
    );
    assert.equal(await statusLive(), "off");
    // Squares are updated in place, not rebuilt (#251).
    assert(
      await e4.evaluate(
        (b) =>
          b === document.querySelector("[data-square=e4]") &&
          b.textContent !== "",
      ),
    );
    // The last move's from and to squares are highlighted; the highlight follows the next move and a new game clears it (#252).
    const lastSquares = () =>
      page
        .locator("#board .square.last")
        .evaluateAll((bs) => bs.map((b) => b.dataset.square).sort());
    const lastMove = () => page.evaluate(() => boardData.last_move);
    const firstLast = await lastMove();
    assert.deepEqual(
      await lastSquares(),
      [firstLast.slice(0, 2), firstLast.slice(2, 4)].sort(),
    );
    const next = await page.evaluate(() => boardData.legal[0]);
    await page.locator(`[data-square=${next.slice(0, 2)}]`).click();
    await page.locator(`[data-square=${next.slice(2, 4)}]`).click();
    await page.waitForFunction(
      (m) =>
        boardData.last_move !== m && !document.body.hasAttribute("aria-busy"),
      firstLast,
    );
    const secondLast = await lastMove();
    assert.deepEqual(
      await lastSquares(),
      [secondLast.slice(0, 2), secondLast.slice(2, 4)].sort(),
    );
    await page.locator("#newGame").click();
    await page.waitForFunction(
      () =>
        boardData.last_move === "" && !document.body.hasAttribute("aria-busy"),
    );
    assert.deepEqual(await lastSquares(), []);
    // The board is one Tab stop, and e2-e4 can be played with only the keyboard (#257).
    const press = async (...keys) => {
      for (const key of keys) await page.keyboard.press(key);
    };
    const focused = () =>
      page.evaluate(
        () =>
          document.activeElement.dataset.square || document.activeElement.id,
      );
    // The sound icon is the last control in the header, just before the board (#267, #448).
    await page.locator("#soundButton").focus();
    await press("Tab");
    const entered = await focused();
    assert.match(entered, /^[a-h][1-8]$/);
    await press("Tab");
    assert.equal(await focused(), "move");
    await press("Shift+Tab");
    assert.equal(await focused(), entered);
    await press("Shift+Tab");
    assert.equal(await focused(), "soundButton");
    await press("Tab");
    assert.equal(await focused(), entered);
    // Eight steps each way reach the corner and stop at the edges.
    await press(...Array(8).fill("ArrowLeft"), ...Array(8).fill("ArrowDown"));
    assert.equal(await focused(), "a1");
    // Arrows do not scroll the page, even at an edge, and browser shortcuts such as Alt+Left still work.
    assert.deepEqual(
      await page.evaluate(() =>
        [false, true].map((altKey) =>
          document.activeElement.dispatchEvent(
            new KeyboardEvent("keydown", {
              key: "ArrowLeft",
              altKey,
              bubbles: true,
              cancelable: true,
            }),
          ),
        ),
      ),
      [false, true],
    );
    await press(...Array(4).fill("ArrowRight"), "ArrowUp", "Enter");
    await named("e2, white pawn, selected", "e4, empty, legal move");
    await press("Escape");
    await named("e2, white pawn", "e4, empty");
    await press("Enter", "ArrowUp", "ArrowUp", "Space");
    await page.waitForFunction(
      () =>
        boardData.last_move !== "" && !document.body.hasAttribute("aria-busy"),
    );
    await named("e2, empty", "e4, white pawn");
    assert.equal(await focused(), "e4");
    // A clicked square becomes the Tab stop.
    await page.locator("[data-square=g1]").click();
    assert.deepEqual(
      await page
        .locator('#board [tabindex="0"]')
        .evaluateAll((bs) => bs.map((b) => b.dataset.square)),
      ["g1"],
    );
    // A king in check is highlighted, also on a last-move or selected square, and the highlight clears with the check (#253).
    // The engine's replies vary, so the checked position is mocked.
    const checked = page.locator("#board .square.check");
    assert.equal(await checked.count(), 0);
    await page.route("**/api/play", async (route) => {
      const r = await route.fetch();
      return route.fulfill({
        response: r,
        json: {
          ...(await r.json()),
          fen: "4k3/8/8/8/8/8/4q3/4K3 w - - 0 1",
          check: "e1",
          last_move: "d1e1",
          legal: ["e1e2"],
        },
      });
    });
    await page.locator("#newGame").click();
    await checked.waitFor();
    await page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    await page.locator("[data-square=e1]").click();
    assert.equal(await checked.getAttribute("data-square"), "e1");
    assert.match(await checked.getAttribute("class"), / last check selected$/);
    assert.match(
      await checked.evaluate((b) => getComputedStyle(b).backgroundImage),
      /^radial-gradient/,
    );
    await page.locator("#board").screenshot({ path: "test-results/check.png" });
    await page.unroute("**/api/play");
    await page.locator("#newGame").click();
    await checked.waitFor({ state: "detached" });
    await page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    // a1 is dark and h1 is light from both sides (#378).
    for (const [color, bottomLeft] of [
      ["black", "h8"],
      ["white", "a1"],
    ]) {
      await page.locator("#color").selectOption(color);
      await page.locator("#newGame").click();
      await page.waitForFunction(
        (sq) =>
          document.querySelectorAll("#board button")[56].dataset.square ===
            sq && !document.body.hasAttribute("aria-busy"),
        bottomLeft,
      );
      await page.locator("[data-square=a1].dark").waitFor({ timeout: 5000 });
      await page.locator("[data-square=h1].light").waitFor({ timeout: 5000 });
      // The arrow keys follow the screen from both sides (#257).
      await page.locator(`[data-square=${bottomLeft}]`).focus();
      await press("ArrowUp", "ArrowRight");
      assert.equal(await focused(), color === "black" ? "g7" : "b2");
      // As Black the opponent opens; as White a new game clears the last announcement (#259).
      assert.match(
        await announced(),
        color === "black" ? /^Opponent played [a-z0-9 ]+\.$/ : /^$/,
      );
      assert.equal(await statusLive(), color === "black" ? "off" : "polite");
    }
    // Pieces can be dragged with the mouse (#254).
    const centre = async (p, square) => {
      const r = await p.locator(`[data-square=${square}]`).boundingBox();
      return [r.x + r.width / 2, r.y + r.height / 2];
    };
    const drag = async (from, to) => {
      await page.mouse.move(...(await centre(page, from)));
      await page.mouse.down();
      await page.mouse.move(...(await centre(page, to)), { steps: 5 });
      await page.mouse.up();
    };
    const moved = (p) =>
      p.waitForFunction(
        () =>
          boardData.history.length > 0 &&
          !document.body.hasAttribute("aria-busy"),
      );
    const newGame = async (p) => {
      await p.locator("#newGame").click();
      await p.waitForFunction(
        () =>
          boardData.last_move === "" &&
          !document.body.hasAttribute("aria-busy"),
      );
    };
    const recordPlays = (p) => {
      const plays = [];
      p.on("request", (r) => {
        if (r.url().endsWith("/api/play")) plays.push(r.postDataJSON());
      });
      return plays;
    };
    // After a drag the dragged square is the one Tab stop, and the keyboard still works from it.
    const keysWorkFrom = async (p, square, above) => {
      const stops = () =>
        p
          .locator('#board [tabindex="0"]')
          .evaluateAll((bs) => bs.map((b) => b.dataset.square));
      const focused = () =>
        p.evaluate(() => document.activeElement.dataset.square);
      assert.deepEqual(await stops(), [square]);
      assert.equal(await focused(), square);
      await p.keyboard.press("ArrowUp");
      assert.deepEqual(await stops(), [above]);
      assert.equal(await focused(), above);
      await p.evaluate(() => clickSquare(boardData.legal[0].slice(0, 2)));
      assert.equal(await p.locator("#board .square.selected").count(), 1);
      await p.keyboard.press("Escape");
      assert.equal(await p.locator("#board .square.selected").count(), 0);
    };
    const plays = recordPlays(page);
    const copy = page.locator(".drag-piece");
    const selectedSquares = page.locator("#board .square.selected");
    // The copy follows the pointer without covering the square below it or being read out.
    const e5 = await centre(page, "e5");
    await page.mouse.move(...(await centre(page, "e2")));
    await page.mouse.down();
    await page.mouse.move(...e5, { steps: 5 });
    assert.equal(await copy.getAttribute("aria-hidden"), "true");
    const box = await copy.boundingBox();
    assert(Math.abs(box.x + box.width / 2 - e5[0]) < 2);
    assert(Math.abs(box.y + box.height / 2 - e5[1]) < 2);
    assert.equal(
      await page.evaluate(
        ([x, y]) => document.elementFromPoint(x, y).dataset.square,
        e5,
      ),
      "e5",
    );
    // An illegal drop snaps back, also off the board or on another own piece, and is not a click.
    await page.mouse.up();
    assert.equal(await copy.count(), 0);
    assert.equal(await selectedSquares.count(), 0);
    await drag("e2", "d2");
    assert.equal(await selectedSquares.count(), 0);
    await page.mouse.move(...(await centre(page, "e2")));
    await page.mouse.down();
    await page.mouse.move(5, 5, { steps: 5 });
    await page.mouse.up();
    assert.equal(await copy.count(), 0);
    assert.equal(await selectedSquares.count(), 0);
    // Escape cancels a drag.
    await page.mouse.move(...(await centre(page, "e2")));
    await page.mouse.down();
    await page.mouse.move(...(await centre(page, "e4")), { steps: 5 });
    await page.keyboard.press("Escape");
    assert.equal(await copy.count(), 0);
    await page.mouse.up();
    assert.equal(await selectedSquares.count(), 0);
    // The secondary button does not drag.
    await page.mouse.move(...(await centre(page, "e2")));
    await page.mouse.down({ button: "right" });
    await page.mouse.move(...e5, { steps: 5 });
    assert.equal(await copy.count(), 0);
    await page.mouse.up({ button: "right" });
    assert.deepEqual(plays, []);
    await named("e2, white pawn", "e5, empty");
    // A legal drop sends one move and selects nothing.
    await drag("e2", "e4");
    await moved(page);
    assert.deepEqual(plays, [{ move: "e2e4" }]);
    assert.equal(await copy.count(), 0);
    assert.equal(await selectedSquares.count(), 0);
    await keysWorkFrom(page, "e2", "e3");
    // A press that barely moves is still a click, and click-to-move works after a drag.
    await newGame(page);
    plays.length = 0;
    await page.mouse.move(...(await centre(page, "d2")));
    await page.mouse.down();
    await page.mouse.move(...(await centre(page, "d2")).map((v) => v + 2));
    await page.mouse.up();
    assert.equal(await selectedSquares.getAttribute("data-square"), "d2");
    await page.locator("[data-square=d4]").click();
    await moved(page);
    assert.deepEqual(plays, [{ move: "d2d4" }]);
    // A promotion asks for the piece, from both sides and in both modes (#256). The position is mocked.
    const promotionDialog = page.locator("#promotionDialog");
    const promotionPiece = (name) =>
      promotionDialog.getByRole("button", { name: `Promote to ${name}` });
    const idle = () =>
      page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    const mockPromotion = (path, postData, human) =>
      page.route(path, async (route) => {
        const r = await route.fetch({ postData });
        const [fen, move] =
          human === "black"
            ? ["4k3/8/8/8/8/8/p7/4K3 b - - 0 1", "a2a1"]
            : ["4k3/P7/8/8/8/8/8/4K3 w - - 0 1", "a7a8"];
        return route.fulfill({
          response: r,
          json: {
            ...(await r.json()),
            fen,
            human,
            turn: human,
            legal: ["q", "r", "b", "n"].map((piece) => move + piece),
          },
        });
      });
    const assertCancelled = async (focus) => {
      await promotionDialog.waitFor({ state: "hidden" });
      await page.waitForFunction(
        () => !document.querySelector("#board .selected"),
      );
      assert.equal(await focused(), focus);
      assert.equal(await copy.count(), 0);
      assert.deepEqual(plays, []);
    };
    await mockPromotion("**/api/play", { reset: true }, "black");
    await page.locator("#newGame").click();
    await page.locator("[data-square=a2].black").waitFor();
    await idle();
    plays.length = 0;
    for (const viewport of dialogViewports) {
      await page.setViewportSize(viewport);
      await page.locator("[data-square=a2]").click();
      await page.locator("[data-square=a1]").click();
      await checkMobileDialog("#promotionDialog", [
        "button[aria-label='Cancel promotion']", "button[aria-label='Promote to queen']",
        "button[aria-label='Promote to rook']", "button[aria-label='Promote to bishop']",
        "button[aria-label='Promote to knight']",
      ]);
      await assertCancelled("a1");
    }
    await page.setViewportSize({ width: 1200, height: 900 });
    // Escape puts a dragged pawn back.
    await drag("a2", "a1");
    await promotionDialog.waitFor();
    assert(
      await promotionPiece("queen").evaluate(
        (b) => b === document.activeElement,
      ),
    );
    await scanA11y("promotion dialog");
    await page.keyboard.press("Escape");
    await assertCancelled("a2");
    await named("a2, black pawn", "a1, empty");
    await drag("a2", "a1");
    await Promise.all([
      page.waitForRequest("**/api/play"),
      promotionPiece("knight").click(),
    ]);
    await idle();
    assert.deepEqual(plays, [{ move: "a2a1n" }]);
    // The next Escape does not reuse that choice.
    plays.length = 0;
    await page.locator("[data-square=a2]").click();
    await page.locator("[data-square=a1]").click();
    await promotionDialog.waitFor();
    await page.keyboard.press("Escape");
    await assertCancelled("a1");
    // The close button cancels too, for touch screens without an Escape key.
    await drag("a2", "a1");
    await promotionDialog.getByRole("button", { name: "Cancel" }).click();
    await assertCancelled("a2");
    // A choice made for an earlier position is not sent.
    await drag("a2", "a1");
    await page.evaluate(() => {
      boardData = { ...boardData };
    });
    await promotionPiece("queen").click();
    await assertCancelled("a2");
    // White promotes with the keyboard alone.
    await page.unroute("**/api/play");
    await mockPromotion("**/api/play", { reset: true }, "white");
    await page.locator("#color").selectOption("white");
    await page.locator("#newGame").click();
    await page.locator("[data-square=a7].white").waitFor();
    await idle();
    plays.length = 0;
    await page.locator("[data-square=a7]").focus();
    await press("Enter", "ArrowUp", "Enter");
    await promotionDialog.waitFor();
    await press("Escape");
    await assertCancelled("a8");
    await press("ArrowDown", "Enter", "ArrowUp", "Enter");
    await promotionDialog.waitFor();
    await Promise.all([
      page.waitForRequest("**/api/play"),
      press("Tab", "Enter"),
    ]);
    await idle();
    assert.deepEqual(plays, [{ move: "a7a8r" }]);
    assert.equal(await focused(), "a8");
    // A typed move names its piece, so it is sent as it is.
    plays.length = 0;
    await page.locator("#move").fill("a8=N");
    await page.locator("#moveButton").click();
    await idle();
    assert.deepEqual(plays, [{ move: "a8=N" }]);
    await page.unroute("**/api/play");
    await newGame(page);
    // Each coach reply is kept with the position it is about, also when it arrives late (#274).
    let hints = 0,
      heldHints; // an array while replies are held back
    await page.route("**/api/hint", async (route) => {
      const text = `hint ${++hints}`;
      if (heldHints) await new Promise((r) => heldHints.push(r));
      await route.fulfill({ json: { text } });
    });
    const held = async (n) => {
      while (heldHints.length < n) await page.waitForTimeout(20);
      return heldHints;
    };
    const releaseHints = async () => {
      for (const release of heldHints) release();
      heldHints = undefined;
      // A later round trip and a pause let the page handle the released replies.
      await page.evaluate(() => api("state"));
      await page.waitForTimeout(100);
    };
    const kept = () => page.evaluate(() => Object.entries(replies));
    const waitKept = (ply, text) =>
      page.waitForFunction(([ply, text]) => replies[ply] === text, [ply, text]);
    const playLegal = async (index = 0) => {
      const plies = await page.evaluate(() => boardData.history.length);
      await page
        .locator("#move")
        .fill(await page.evaluate((i) => boardData.legal[i], index));
      await page.locator("#moveButton").click();
      await page.waitForFunction(
        (n) =>
          boardData.history.length === n + 2 &&
          !document.body.hasAttribute("aria-busy"),
        plies,
      );
    };
    // The Undo button is not built yet, so this does what it will do.
    const undo = () =>
      page.evaluate(async () => {
        boardData = await api("undo", {});
        drawBoard();
      });
    await newGame(page);
    await waitKept(0, "hint 1");
    for (const n of [1, 2, 3]) {
      await playLegal();
      await waitKept(n * 2, `hint ${n + 1}`);
    }
    assert.deepEqual(await kept(), [
      ["0", "hint 1"],
      ["2", "hint 2"],
      ["4", "hint 3"],
      ["6", "hint 4"],
    ]);
    // A coach answer is kept with the same position.
    await page.route("**/api/coach", (route) =>
      route.fulfill({ json: { text: "coach answer" } }),
    );
    await page.locator("#coachButton").click();
    await waitKept(6, "coach answer");
    await page.unroute("**/api/coach");
    // A new game clears the replies, and drops one still on its way from the old game.
    heldHints = [];
    await newGame(page);
    assert.deepEqual(await kept(), []);
    await newGame(page);
    const [oldGame, thisGame] = await held(2);
    heldHints = [oldGame];
    await releaseHints();
    assert.deepEqual(await kept(), []);
    // A reply that arrives after the next move is kept with its own position.
    heldHints = [thisGame];
    await playLegal();
    await held(2);
    await releaseHints();
    assert.deepEqual(await kept(), [
      ["0", "hint 6"],
      ["2", "hint 7"],
    ]);
    // After an undo and a different move, nothing from the abandoned line stays, stored or late.
    await playLegal();
    await waitKept(4, "hint 8");
    heldHints = [];
    await undo();
    assert.deepEqual(await kept(), [
      ["0", "hint 6"],
      ["2", "hint 7"],
    ]);
    await playLegal();
    await undo();
    await playLegal(1);
    // Held in order: the undo, the abandoned move, the second undo and the new move.
    const [undone, abandoned, undoneAgain, newLine] = await held(4);
    heldHints = [abandoned];
    await releaseHints();
    assert.deepEqual(await kept(), [
      ["0", "hint 6"],
      ["2", "hint 7"],
    ]);
    heldHints = [newLine];
    await releaseHints();
    await waitKept(4, "hint 12");
    // Opening the coach while a move is being sent stores nothing for the old position.
    let releasePlay;
    const playHeld = new Promise((r) => (releasePlay = r));
    await page.route("**/api/play", async (route) => {
      await playHeld;
      await route.continue();
    });
    await page.locator("#closeCoach").click();
    await page
      .locator("#move")
      .fill(await page.evaluate(() => boardData.legal[0]));
    await page.locator("#moveButton").click();
    await page.locator("#toggleCoach").click();
    await page.locator("#coachText", { hasText: "hint 13" }).waitFor();
    assert.equal(await page.evaluate(() => replies[4]), "hint 12");
    releasePlay();
    await waitKept(6, "hint 14");
    await page.unroute("**/api/play");
    // Changing mode and loading a player clear them too, and drop replies still on their way.
    heldHints = [undone, undoneAgain];
    await page.locator("#modeButton").click();
    await page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    assert.deepEqual(await kept(), []);
    await releaseHints();
    assert.deepEqual(await kept(), []); // a drill is not a game
    await page.locator("#modeButton").click();
    await page.waitForFunction(() => replies[6]);
    heldHints = [];
    await page.evaluate(() => openRoom());
    assert.deepEqual(await kept(), []);
    await held(1);
    await releaseHints();
    await page.unroute("**/api/hint");
    await newGame(page);
    // A finger drags too, without scrolling the page, and a cancelled touch snaps back (#254).
    const touchContext = await browser.newContext({
      viewport: { width: 390, height: 500 },
      hasTouch: true,
      isMobile: true,
    });
    const phone = await touchContext.newPage();
    phone.on("pageerror", (e) => errors.push(e.message));
    await phone.goto(page.url());
    await phone.waitForFunction(() => state?.profile);
    await phone.evaluate(() => openRoom());
    await phone.evaluate(() =>
      document.querySelector("#board").scrollIntoView({ block: "center" }),
    );
    const cdp = await touchContext.newCDPSession(phone);
    const touch = (type, ...points) =>
      cdp.send("Input.dispatchTouchEvent", {
        type,
        touchPoints: points.map(([x, y], id) => ({ x, y, id })),
      });
    const touchDrag = async (from, to, end) => {
      const [x, y] = await centre(phone, from);
      const [x2, y2] = await centre(phone, to);
      await touch("touchStart", [x, y]);
      for (let i = 1; i <= 5; i++)
        await touch("touchMove", [
          x + ((x2 - x) * i) / 5,
          y + ((y2 - y) * i) / 5,
        ]);
      assert.equal(await phone.locator(".drag-piece").count(), 1);
      // Rest before lifting: Chrome drops a tap that comes soon after a fling.
      await phone.waitForTimeout(150);
      await touch("touchMove", [x2, y2]);
      await touch(end);
    };
    const touchPlays = recordPlays(phone);
    const scrollY = await phone.evaluate(() => window.scrollY);
    await touchDrag("e2", "e4", "touchCancel");
    await phone.locator(".drag-piece").waitFor({ state: "detached" });
    assert.equal(await phone.locator("#board .selected").count(), 0);
    assert.deepEqual(touchPlays, []);
    await touchDrag("e2", "e4", "touchEnd");
    await moved(phone);
    assert.deepEqual(touchPlays, [{ move: "e2e4" }]);
    assert.equal(await phone.evaluate(() => window.scrollY), scrollY);
    assert.equal(await phone.locator(".drag-piece").count(), 0);
    await keysWorkFrom(phone, "e2", "e3");
    // Tapping two squares still moves.
    await newGame(phone);
    touchPlays.length = 0;
    await phone.locator("[data-square=d2]").tap();
    await phone.locator("[data-square=d4]").tap();
    await moved(phone);
    assert.deepEqual(touchPlays, [{ move: "d2d4" }]);
    await touchContext.close();
    // The move list follows the game, and an earlier position is read-only (#261).
    const listed = page.locator("#moveList button");
    const current = page.locator("#moveList [aria-current=true]");
    const history = () => page.evaluate(() => boardData.history);
    const boardPlacement = () =>
      page.evaluate(() =>
        [...Array(8).keys()]
          .map((y) =>
            [..."abcdefgh"]
              .map((file) => {
                const [, color, piece] =
                  document
                    .querySelector(`[data-square=${file}${8 - y}]`)
                    .ariaLabel.match(/, (white|black) (\w+)/) || [];
                const letter = piece && (piece === "knight" ? "n" : piece[0]);
                return color === "white" ? letter.toUpperCase() : letter || 1;
              })
              .join("")
              .replace(/1+/g, (empty) => empty.length),
          )
          .join("/"),
      );
    const assertList = async () => {
      const played = await history();
      assert.deepEqual(
        await listed.allTextContents(),
        played.map((m) => m.san),
      );
      assert.equal(
        await page.locator("#moveList li").count(),
        Math.ceil(played.length / 2),
      );
      assert.equal(await current.count(), 1);
      assert.equal(await current.textContent(), played.at(-1).san);
      assert.equal(await listed.last().getAttribute("aria-current"), "true");
    };
    const playText = async (move) => {
      const before = (await history()).length;
      await page.locator("#move").fill(move);
      await page.locator("#moveButton").click();
      await page.waitForFunction(
        (n) =>
          boardData.history.length === n + 2 &&
          !document.body.hasAttribute("aria-busy"),
        before,
      );
    };
    // The phone above played in the same game on the server.
    await newGame(page);
    assert.equal(await page.locator("#moves").isVisible(), false);
    await playText("e4");
    await assertList();
    await playText("a3");
    await assertList();
    await scanA11y("move list");
    const game = await history();
    // The move bar steps through the same positions and stops at both ends (#262).
    const assertStep = async (name, ply) => {
      const button = page.getByRole("button", { name, exact: true });
      await button.focus();
      await page.keyboard.press("Enter");
      assert.equal(await current.count(), 1, name);
      assert.equal(
        await listed.nth(ply).getAttribute("aria-current"),
        "true",
        name,
      );
      assert.equal(await boardPlacement(), game[ply].fen.split(" ")[0], name);
      assert.deepEqual(
        await page
          .locator("#moveNav button")
          .evaluateAll((all) => all.map((b) => b.ariaDisabled === "true")),
        [ply === 0, ply === 0, ply === 3, ply === 3],
        name,
      );
      // Reaching an end must not drop the keyboard focus.
      assert(await button.evaluate((b) => b === document.activeElement), name);
    };
    assert.equal(game.length, 4);
    for (const [name, ply] of [
      ["Next move", 3],
      ["Previous move", 2],
      ["First move", 0],
      ["Previous move", 0],
      ["Next move", 1],
      ["Previous move", 0],
      ["Last move", 3],
    ])
      await assertStep(name, ply);
    // The arrow keys, Home and End do the same from anywhere but a field or the board (#264).
    const assertKey = async (key, ply, handled) => {
      await page.evaluate(() =>
        window.addEventListener(
          "keydown",
          (e) => (window.keyHandled = e.defaultPrevented),
          { once: true },
        ),
      );
      await page.keyboard.press(key);
      assert.equal(
        await listed.nth(ply).getAttribute("aria-current"),
        "true",
        key,
      );
      assert.equal(await boardPlacement(), game[ply].fen.split(" ")[0], key);
      assert.equal(await page.evaluate(() => window.keyHandled), handled, key);
    };
    await page.evaluate(() => document.activeElement.blur());
    for (const [key, ply, handled] of [
      ["ArrowRight", 3, false],
      ["ArrowLeft", 2, true],
      ["Home", 0, true],
      ["ArrowLeft", 0, false],
      ["ArrowRight", 1, true],
      ["Alt+ArrowRight", 1, false],
      ["Control+End", 1, false],
      ["Shift+ArrowLeft", 1, false],
    ])
      await assertKey(key, ply, handled);
    const stepKeys = ["ArrowLeft", "ArrowRight", "Home", "End"];
    // Typing a coach question or a move, or choosing a color, leaves the position alone.
    await page.locator("#question").fill("Why");
    for (const field of ["#question", "#move", "#color"]) {
      await page.locator(field).focus();
      for (const key of stepKeys) await assertKey(key, 1, false);
    }
    await page.locator("#question").fill("");
    await page.locator("#color").selectOption("white");
    // On the board the arrows move between squares.
    await page.locator("[data-square=d4]").focus();
    await assertKey("ArrowLeft", 1, true);
    assert.equal(await focused(), "c4");
    await assertKey("End", 1, false);
    // A scrollable coach log keeps its native Home/End scrolling (#487).
    const chatLog = page.locator("#chatLog");
    const coachWasOpen = await page.evaluate(() => {
      const open = !document.getElementById("coachPanel").classList.contains("closed");
      if (!open) setCoachOpen(true);
      return open;
    });
    await page.locator("#closeCoach").waitFor();
    await chatLog.evaluate((log) => {
      const message = document.createElement("p");
      message.dataset.testChatMessage = "";
      message.textContent = "Coach reply";
      for (let i = 0; i < 40; i++) log.append(message.cloneNode(true));
      log.scrollTop = log.scrollHeight;
    });
    await chatLog.focus();
    assert(await chatLog.evaluate((log) => log === document.activeElement));
    assert(await chatLog.evaluate((log) => log.scrollTop > 0));
    await assertKey("Home", 1, false);
    await page.waitForFunction(
      () => document.getElementById("chatLog").scrollTop === 0,
    );
    await chatLog.focus();
    assert(await chatLog.evaluate((log) => log === document.activeElement));
    await assertKey("End", 1, false);
    await page.waitForFunction(() => {
      const log = document.getElementById("chatLog");
      return log.scrollHeight - log.clientHeight - log.scrollTop <= 1;
    });
    await chatLog.locator("[data-test-chat-message]").evaluateAll((messages) =>
      messages.forEach((message) => message.remove()),
    );
    if (!coachWasOpen) await page.evaluate(() => setCoachOpen(false));
    // An open dialog keeps its keys, even when nothing in it has the focus.
    await page.locator("#openSettings").click();
    await page.locator("#settingsDialog[open]").waitFor();
    await page.evaluate(() => document.activeElement.blur());
    for (const key of stepKeys) await assertKey(key, 1, false);
    await page.locator("#closeSettings").click();
    // The home screen scrolls as usual after leaving a game.
    await page.evaluate(
      () => (document.getElementById("room").hidden = true),
    );
    for (const key of stepKeys) await assertKey(key, 1, false);
    await page.evaluate(
      () => (document.getElementById("room").hidden = false),
    );
    await page.locator("#modeButton").focus();
    await assertKey("End", 3, true);
    const said = await announced();
    plays.length = 0;
    // The keyboard opens the first position; every way to move is then blocked.
    await listed.first().focus();
    await page.keyboard.press("Enter");
    assert.equal(await current.textContent(), "e4");
    assert.equal(
      await page.evaluate(() => document.activeElement.textContent),
      "e4",
    );
    assert.equal(await boardPlacement(), game[0].fen.split(" ")[0]);
    assert.deepEqual(await lastSquares(), ["e2", "e4"]);
    assert.match(
      await page.locator("#viewNote").textContent(),
      /^Viewing an earlier position/,
    );
    const legal = await page.evaluate(() =>
      boardData.legal.find((m) => m === "d2d4" || m === "h2h3"),
    );
    const [from, to] = [legal.slice(0, 2), legal.slice(2, 4)];
    await page.locator(`[data-square=${from}]`).click();
    assert.equal(await selectedSquares.count(), 0);
    await page.locator(`[data-square=${to}]`).click();
    await drag(from, to);
    await page.locator(`[data-square=${from}]`).focus();
    await press("Enter");
    assert.equal(await selectedSquares.count(), 0);
    await page.locator("#move").fill(legal);
    await page.locator("#move").press("Enter");
    await page.locator("#moveButton").click();
    assert.match(await page.locator("#toast").textContent(), /last move/);
    assert.equal(await page.locator("body[aria-busy]").count(), 0);
    assert.deepEqual(plays, []);
    assert.equal(await boardPlacement(), game[0].fen.split(" ")[0]);
    // The last move brings the game back, without announcing it again.
    await listed.last().click();
    assert.equal(await boardPlacement(), game.at(-1).fen.split(" ")[0]);
    assert.equal(await page.locator("#viewNote").textContent(), "");
    assert.equal(await announced(), said);
    await drag(from, to);
    await page.waitForFunction(
      (n) =>
        boardData.history.length > n &&
        !document.body.hasAttribute("aria-busy"),
      game.length,
    );
    assert.deepEqual(plays, [{ move: legal }]);
    await assertList();
    // Practice hides the list, and coming back shows the latest position.
    await listed.first().click();
    await page.locator("#modeButton").click();
    await page.waitForFunction(
      () => !boardData.history && !document.body.hasAttribute("aria-busy"),
    );
    assert.equal(await page.locator("#moves").isVisible(), false);
    await page.locator("#modeButton").click();
    await page.waitForFunction(
      () => boardData.history && !document.body.hasAttribute("aria-busy"),
    );
    await assertList();
    assert.equal(
      await boardPlacement(),
      (await history()).at(-1).fen.split(" ")[0],
    );
    // A new game resets the view too.
    await listed.first().click();
    await newGame(page);
    assert.equal(await page.locator("#moves").isVisible(), false);
    await named("e2, white pawn", "e4, empty");
    // An earlier check marks that position's king and not the latest one. The game is mocked.
    await page.route("**/api/play", async (route) => {
      const r = await route.fetch({ postData: { reset: true } });
      const fens = [
        "rnbqkbnr/ppppp1pp/8/5p2/4P3/8/PPPP1PPP/RNBQKBNR w KQkq - 0 2",
        "rnbqkbnr/ppppp1pp/8/5p1Q/4P3/8/PPPP1PPP/RNB1KBNR b KQkq - 1 2",
        "rnbqkbnr/ppppp2p/6p1/5p1Q/4P3/8/PPPP1PPP/RNB1KBNR w KQkq - 0 3",
      ];
      return route.fulfill({
        response: r,
        json: {
          ...(await r.json()),
          fen: fens[2],
          last_move: "g7g6",
          history: [
            { san: "e4", uci: "e2e4", fen: fens[0] },
            { san: "f5", uci: "f7f5", fen: fens[0] },
            { san: "Qh5+", uci: "d1h5", fen: fens[1] },
            { san: "g6", uci: "g7g6", fen: fens[2] },
          ],
        },
      });
    });
    await page.locator("#newGame").click();
    await listed.nth(3).waitFor();
    assert.equal(await checked.count(), 0);
    await listed.nth(2).click();
    assert.equal(await checked.getAttribute("data-square"), "e8");
    assert.deepEqual(await lastSquares(), ["d1", "h5"]);
    await listed.nth(3).click();
    assert.equal(await checked.count(), 0);
    await page.unroute("**/api/play");
    await page.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    await newGame(page);
    // Hint draws one arrow for the suggested move, and only on the position it was asked for (#433).
    const hintButton = page.locator("#hint");
    const arrow = page.locator(".hint-arrow path[d]:not(.drawn-arrow)");
    const hintText = () => page.locator("#hintText").textContent();
    // The squares under both ends, which also shows that the pointer reaches them.
    const arrowSquares = (shape = arrow) =>
      shape.evaluate((path) => {
        const tip = Number(path.getAttribute("d").match(/L(\S+) 0/)[1]);
        return [0, tip].map((x) => {
          const p = new DOMPoint(x, 0).matrixTransform(path.getScreenCTM());
          return document
            .elementFromPoint(p.x, p.y)
            .closest(".square").dataset.square;
        });
      });
    const assertNoArrow = async () => {
      assert.equal(await arrow.count(), 0);
      assert.equal(await hintText(), "");
    };
    // The right button draws the user's own arrow (#476).
    const drawn = page.locator(".drawn-arrow[d]");
    const rightDrag = async (from, to) => {
      await page.mouse.move(...(await centre(page, from)));
      await page.mouse.down({ button: "right" });
      await page.mouse.move(...to, { steps: 5 });
      await page.mouse.up({ button: "right" });
    };
    let suggestion, hintGate;
    await page.route("**/api/hint", async (route) => {
      const json = { text: `Play ${suggestion}`, move: suggestion };
      await hintGate;
      await route.fulfill({ json });
    });
    for (const [color, move] of [
      ["black", "g8f6"],
      ["white", "g1f3"],
    ]) {
      suggestion = move;
      await page.locator("#color").selectOption(color);
      await page.locator("#newGame").click();
      await page.waitForFunction(
        (c) =>
          boardData.human === c && !document.body.hasAttribute("aria-busy"),
        color,
      );
      await page.locator("#coachText", { hasText: `Play ${move}` }).waitFor();
      await assertNoArrow();
      await hintButton.click();
      await arrow.waitFor();
      assert.deepEqual(await arrowSquares(), [move.slice(0, 2), move.slice(2)]);
      assert.equal(await hintText(), `Play ${move}`);
      await page
        .locator("#board")
        .screenshot({ path: `test-results/hint-${color}.png` });
      // The user's arrow shows with the hint from both sides, and a new one replaces it.
      for (const to of ["e4", "b5"]) {
        await rightDrag("e2", await centre(page, to));
        assert.deepEqual(await arrowSquares(drawn), ["e2", to]);
        assert.deepEqual(await arrowSquares(), [
          move.slice(0, 2),
          move.slice(2),
        ]);
      }
      await page
        .locator("#board")
        .screenshot({ path: `test-results/arrows-${color}.png` });
    }
    // The arrow is its own colour, and drawing it selects and plays nothing.
    const fill = (shape) => shape.evaluate((p) => getComputedStyle(p).fill);
    assert.notEqual(await fill(drawn), await fill(arrow));
    assert.equal(await selectedSquares.count(), 0);
    assert.equal(await page.evaluate(() => boardData.history.length), 0);
    // A left click clears it but keeps the hint. A release on the same square or off the board draws nothing.
    await page.locator("[data-square=e5]").click();
    assert.equal(await drawn.count(), 0);
    assert.equal(await arrow.count(), 1);
    await rightDrag("e2", await centre(page, "e2"));
    await rightDrag("e2", [5, 5]);
    // That press is forgotten, so a later one that starts off the board draws nothing either.
    await page.mouse.down({ button: "right" });
    await page.mouse.move(...(await centre(page, "e4")), { steps: 5 });
    await page.mouse.up({ button: "right" });
    assert.equal(await drawn.count(), 0);
    // A left press drops an unfinished arrow, and a right press leaves a left drag alone.
    for (const [first, second] of [
      ["right", "left"],
      ["left", "right"],
    ]) {
      await page.mouse.move(...(await centre(page, "e2")));
      await page.mouse.down({ button: first });
      await page.mouse.move(...(await centre(page, "e5")), { steps: 5 });
      await page.mouse.down({ button: second });
      assert.equal(await copy.count(), first === "left" ? 1 : 0);
      await page.mouse.up({ button: second });
      await page.mouse.up({ button: first });
      assert.equal(await drawn.count(), 0);
      assert.equal(await copy.count(), 0);
      assert.equal(await selectedSquares.count(), 0);
    }
    // Only the board stops the browser menu.
    const menuOpens = (selector) =>
      page
        .locator(selector)
        .evaluate((el) =>
          el.dispatchEvent(
            new MouseEvent("contextmenu", { bubbles: true, cancelable: true }),
          ),
        );
    assert.equal(await menuOpens("[data-square=e2]"), false);
    assert.equal(await menuOpens("#workStatus"), true);
    await rightDrag("e2", await centre(page, "e4"));
    assert.equal(await drawn.count(), 1);
    // Selecting a piece keeps the arrow, and dragging the piece under it plays the move.
    await page.locator("[data-square=g1]").click();
    assert.equal(await selectedSquares.getAttribute("data-square"), "g1");
    assert.equal(await arrow.count(), 1);
    await drag("g1", "f3");
    await moved(page);
    await assertNoArrow();
    // A change of position clears the user's arrow too.
    await rightDrag("e2", await centre(page, "e4"));
    assert.equal(await drawn.count(), 1);
    // An earlier position clears the arrow and has no hint.
    await hintButton.click();
    await arrow.waitFor();
    await listed.first().click();
    await assertNoArrow();
    assert.equal(await drawn.count(), 0);
    assert.equal(await hintButton.isDisabled(), true);
    await listed.last().click();
    assert.equal(await hintButton.isDisabled(), false);
    // A late reply draws nothing on an earlier or a newer position.
    for (const leave of [() => listed.first().click(), () => newGame(page)]) {
      let release;
      hintGate = new Promise((r) => (release = r));
      await Promise.all([
        page.waitForRequest("**/api/hint"),
        hintButton.click(),
      ]);
      await leave();
      const late = page.waitForResponse("**/api/hint");
      release();
      await late;
      await page.waitForTimeout(100);
      await assertNoArrow();
      if (await listed.count()) await listed.last().click();
    }
    // Without a suggestion the reason is shown instead.
    suggestion = "";
    await hintButton.click();
    await page.locator("#toast", { hasText: "Play" }).waitFor();
    await assertNoArrow();
    // Flip board turns the board, its coordinates and both arrows, and a new game turns it back (#263).
    const flipButton = page.getByRole("button", { name: "Flip board" });
    const assertSide = async (bottom, pressed) => {
      const shownSide = await page.evaluate(() => {
        const edge = [...document.querySelectorAll("#board .square")].filter(
          (_, i) => i % 8 === 0 || i >= 56,
        );
        return {
          squares: edge.map((b) => b.dataset.square),
          coords: edge.map((b) =>
            getComputedStyle(b, "::before").content.replaceAll('"', ""),
          ),
        };
      });
      const files = [..."abcdefgh"],
        ranks = [..."8765432"];
      if (bottom === "black") {
        files.reverse();
        ranks.splice(0, 7, ..."1234567");
      }
      const last = bottom === "black" ? "8" : "1";
      assert.deepEqual(shownSide, {
        squares: [
          ...ranks.map((rank) => files[0] + rank),
          ...files.map((file) => file + last),
        ],
        coords: [...ranks, ...files],
      });
      assert.equal(
        await flipButton.getAttribute("aria-pressed"),
        String(pressed),
      );
    };
    for (const [color, other, move] of [
      ["black", "white", "g8f6"],
      ["white", "black", "g1f3"],
    ]) {
      suggestion = move;
      const ends = [move.slice(0, 2), move.slice(2)];
      await page.locator("#color").selectOption(color);
      await page.locator("#newGame").click();
      await page.waitForFunction(
        (c) =>
          boardData.human === c && !document.body.hasAttribute("aria-busy"),
        color,
      );
      await assertSide(color, false);
      await hintButton.click();
      await arrow.waitFor();
      await rightDrag("e2", await centre(page, "b5"));
      // Selected with the keyboard, because a left click clears the user's arrow.
      await page.locator(`[data-square=${ends[0]}]`).press("Enter");
      await flipButton.press("Enter");
      await assertSide(other, true);
      assert.equal(await focused(), "flipBoard");
      assert.deepEqual(await arrowSquares(), ends);
      assert.deepEqual(await arrowSquares(drawn), ["e2", "b5"]);
      assert.equal(await selectedSquares.getAttribute("data-square"), ends[0]);
      // The Tab stop stays on its square, and the arrow keys follow the screen.
      await press("Shift+Tab", "Shift+Tab", "Shift+Tab", "Shift+Tab");
      assert.equal(await focused(), ends[0]);
      await press("ArrowDown");
      assert.equal(await focused(), color === "white" ? "g2" : "g7");
      await page
        .locator("#board")
        .screenshot({ path: `test-results/flip-${color}.png` });
    }
    // The flip stays during the game, where a piece can still be dragged, and a second press ends it.
    await drag("g1", "f3");
    await moved(page);
    await named("f3, white knight");
    await assertSide("black", true);
    await listed.first().click();
    await assertSide("black", true);
    await flipButton.click();
    await assertSide("white", false);
    await flipButton.click();
    await newGame(page);
    await assertSide("white", false);
    await page.unroute("**/api/hint");
    // Special moves are put into words. The replies are mocked because the engine's moves vary (#259).
    for (const [human, turn, outcome, sans, text] of [
      [
        "white",
        "white",
        "*",
        ["e4", "e5", "Nf3", "Nbd7"],
        "You played knight f3. Opponent played knight b d7.",
      ],
      [
        "black",
        "black",
        "*",
        ["e4", "O-O", "exd8=Q+"],
        "You played kingside castling. Opponent played e takes d8 promotes to queen, check.",
      ],
      [
        "white",
        "black",
        "1-0",
        ["O-O-O", "a6", "Qxf7#"],
        "You played queen takes f7, checkmate. Game finished 1-0.",
      ],
      [
        "white",
        "white",
        "0-1",
        ["g4", "Qh4#"],
        "You played g4. Opponent played queen h4, checkmate. Game finished 0-1.",
      ],
    ]) {
      await page.route("**/api/play", async (route) => {
        const r = await route.fetch({ postData: { reset: true } });
        return route.fulfill({
          response: r,
          json: {
            ...(await r.json()),
            human,
            turn,
            outcome,
            history: sans.map((san) => ({ san })),
          },
        });
      });
      await page.locator("#move").fill("e4");
      await page.locator("#moveButton").click();
      await page.waitForFunction(
        () =>
          document.querySelector("#move").value === "" &&
          !document.body.hasAttribute("aria-busy"),
      );
      assert.equal(await announced(), text);
      assert.equal(await hintButton.isDisabled(), outcome !== "*");
      await page.unroute("**/api/play");
    }
    // Moves, captures and checks sound different, and the reply sounds after the move (#435, #453).
    const heard = async () => {
      await page.waitForTimeout(1200); // up to three sounds, 400 ms apart
      return page.evaluate(() => played.splice(0));
    };
    await page.locator("#color").selectOption("white");
    await newGame(page);
    await heard();
    const soundsLoaded = soundRequests.length;
    const playMocked = async (sans, outcome = "*") => {
      await page.route("**/api/play", async (route) => {
        const r = await route.fetch({ postData: { reset: true } });
        return route.fulfill({
          response: r,
          json: {
            ...(await r.json()),
            outcome,
            history: sans.map((san) => ({ san })),
          },
        });
      });
      await page.locator("#move").fill("e4");
      await page.locator("#moveButton").click();
      await page.waitForFunction(
        (n) =>
          boardData.history.length === n &&
          !document.body.hasAttribute("aria-busy"),
        sans.length,
      );
      await page.unroute("**/api/play");
      return heard();
    };
    for (const [sans, outcome, names] of [
      [["e4", "d5"], "*", ["Move", "Move"]],
      [["exd5", "O-O"], "*", ["Capture", "Move"]],
      [["Bb5+", "Qxe2+"], "*", ["Check", "Check"]],
      [["a3", "Qxf2#"], "0-1", ["Move", "Check"]],
      [["Kxa2"], "1/2-1/2", ["Capture", "GenericNotify"]],
    ]) {
      await newGame(page);
      assert.deepEqual(await playMocked(sans, outcome), names);
    }
    // The files load once per page, not once per move, and only from the app.
    assert.equal(soundRequests.length, soundsLoaded);
    // A new game, a rejected move, an earlier position and an undo are silent.
    await newGame(page);
    await page.locator("#move").fill("e5");
    await page.locator("#moveButton").click();
    await idle();
    assert.equal((await history()).length, 0);
    assert.deepEqual(await heard(), []);
    await playText("e4");
    assert.equal((await heard()).length, 2);
    await listed.first().click();
    await listed.last().click();
    await undo();
    assert.deepEqual(await heard(), []);
    // As Black, the opponent's first move sounds.
    await page.locator("#color").selectOption("black");
    await page.locator("#newGame").click();
    await moved(page);
    assert.equal((await heard()).length, 1);
    // The Sound button works from the keyboard, at once, and the choice survives a reload (#436).
    const soundButton = page.getByRole("button", { name: "Sound", exact: true });
    const soundPressed = async () => {
      const pressed = await soundButton.getAttribute("aria-pressed");
      // The icon shows the state without colour (#448).
      assert.deepEqual(await shownIcon(soundButton), [
        pressed === "true" ? "on" : "off",
      ]);
      return pressed;
    };
    const reopen = async () => {
      await page.reload();
      await page.waitForFunction(() => state?.profile);
      await page.evaluate(() => openRoom());
      await page.locator("#color").selectOption("white");
    };
    assert.equal(await soundPressed(), "true");
    await page.locator("#color").selectOption("white");
    await newGame(page);
    await soundButton.press("Enter");
    assert.equal(await soundPressed(), "false");
    assert.deepEqual(await heard(), []);
    await playText("a3");
    assert.deepEqual(await heard(), []);
    await reopen();
    assert.equal(await soundPressed(), "false");
    await newGame(page);
    await playText("e4");
    assert.deepEqual(await heard(), []);
    await soundButton.press("Space");
    assert.equal(await soundPressed(), "true");
    await playText("a3");
    assert.equal((await heard()).length, 2);
    await reopen();
    assert.equal(await soundPressed(), "true");
    // Turning sounds off stops the current sound and drops the waiting ones, also when turned on again.
    assert.deepEqual(
      await page.evaluate(async () => {
        const button = document.querySelector("#soundButton");
        await sounds.GenericNotify.play();
        playSounds(["e4", "d5"]);
        button.click();
        button.click();
        return sounds.GenericNotify.paused;
      }),
      true,
    );
    assert.deepEqual(await heard(), ["GenericNotify"]);
    // Blocked autoplay causes no page error.
    await page.reload();
    await page.waitForFunction(() => state?.profile);
    await page.evaluate(() => {
      HTMLMediaElement.prototype.play = () =>
        Promise.reject(new DOMException("Blocked", "NotAllowedError"));
      openRoom();
    });
    await page.locator("#color").selectOption("white");
    await newGame(page);
    await playText("e4");
    await assertList();
    await page.reload();
    await page.waitForFunction(() => state?.profile);
    await page.evaluate(() => openRoom());
    // One button names the mode on the board and switches to the other one (#449).
    const modeButton = page.locator("#modeButton");
    const headerSize = () =>
      page.evaluate(() =>
        [...document.querySelectorAll("header, header button")].map((e) => {
          const { x, y, width, height } = e.getBoundingClientRect();
          return [x, y, width, height];
        }),
      );
    const assertMode = async (word, other) => {
      assert.equal((await modeButton.innerText()).trim(), word);
      await page
        .getByRole("button", { name: `${word}, switch to ${other}`, exact: true })
        .waitFor();
      const drill = word === "Tactical practice";
      assert.equal(await page.locator("#drillControls").isVisible(), drill);
      assert.equal(await page.locator("#playControls").isVisible(), !drill);
      assert.equal(await page.evaluate(() => !boardData.history), drill);
    };
    const sparring = ["Sparring", "Tactical practice"];
    const practice = ["Tactical practice", "Sparring"];
    // A failed request leaves the word, the controls and the board as they were.
    const failSwitch = async (path, ...words) => {
      await page.route(path, (route) =>
        route.fulfill({ status: 500, json: { error: "Switch failed" } }),
      );
      await modeButton.click();
      await page.locator("#toast", { hasText: "Switch failed" }).waitFor();
      await idle();
      await assertMode(...words);
      await page.unroute(path);
    };
    await assertMode(...sparring);
    const sparringHeader = await headerSize();
    await failSwitch("**/api/drill", ...sparring);
    await modeButton.press("Enter");
    await idle();
    await assertMode(...practice);
    assert.deepEqual(await headerSize(), sparringHeader);
    await failSwitch("**/api/state", ...practice);
    await modeButton.press("Space");
    await idle();
    await assertMode(...sparring);
    // Without practice positions there is nothing to switch to.
    for (const count of [0, await page.evaluate(() => profile.puzzle_count)]) {
      await page.evaluate((n) => {
        state.profile.puzzle_count = n;
        openRoom();
      }, count);
      assert.equal(await modeButton.isDisabled(), count === 0);
    }
    await modeButton.click();
    // Practice was opened before, so the text alone does not show that the new reply has arrived.
    await page.waitForFunction(
      () =>
        /^1 \/ \d+ · 0 solved · (Opening|Middlegame|Endgame) · [a-z ]+ · Turning point · win chance −\d+ %$/.test(
          document.querySelector("#drillCount").textContent,
        ) && !document.body.hasAttribute("aria-busy"),
    );
    // Practice says nothing about the game and leaves the status live (#259).
    assert.equal(await announced(), "");
    assert.equal(await statusLive(), "polite");
    // Practice asks for the promotion piece as well (#256).
    const openFirstDrill = async () => {
      await page.evaluate(() => {
        boardData.next = 0;
      });
      await page.locator("#nextDrill").click();
      await idle();
    };
    await mockPromotion("**/api/drill", { index: 0 }, "white");
    await openFirstDrill();
    await page.locator("[data-square=a7].white").click();
    await page.locator("[data-square=a8]").click();
    const [drillRequest] = await Promise.all([
      page.waitForRequest("**/api/drill"),
      promotionPiece("bishop").click(),
    ]);
    assert.deepEqual(drillRequest.postDataJSON(), { index: 0, move: "a7a8b" });
    await idle();
    await page.unroute("**/api/drill");
    await openFirstDrill();
    // Practice starts from White's side and keeps a flip until the mode changes (#263).
    await assertSide("white", false);
    await flipButton.click();
    await openFirstDrill();
    await assertSide("black", true);
    await modeButton.click();
    await idle();
    await assertSide("white", false);
    await modeButton.click();
    await idle();
    await assertSide("white", false);
    // Practice names no move until Hint is clicked (#437).
    const coachText = () => page.locator("#coachText").textContent();
    const assertNoHint = async () => {
      await assertNoArrow();
      assert.equal(await coachText(), "Find the best move or click Hint");
    };
    const reopenCoach = async () => {
      await page.locator("#closeCoach").click();
      await page.locator("#toggleCoach").click();
    };
    await assertNoHint();
    await reopenCoach();
    await assertNoHint();
    // A late reply from an earlier position or from Sparring stays hidden too.
    for (const [ask, leave] of [
      [() => hintButton.click(), openFirstDrill],
      [() => modeButton.click(), () => modeButton.click()],
    ]) {
      let release;
      const gate = new Promise((r) => (release = r));
      await page.route("**/api/hint", async (route) => {
        await gate;
        await route.fulfill({ json: { text: "Play e2e4", move: "e2e4" } });
      });
      await Promise.all([page.waitForRequest("**/api/hint"), ask()]);
      await idle();
      await leave();
      await idle();
      const late = page.waitForResponse("**/api/hint");
      release();
      await late;
      await page.waitForTimeout(100);
      await assertNoHint();
      await page.unroute("**/api/hint");
    }
    // Hint shows the engine's own reply as text and as an arrow (#433), until the next position.
    await hintButton.click();
    await arrow.waitFor();
    assert.match(await hintText(), /^Play /);
    assert.equal(await coachText(), await hintText());
    // Only one of the two is read out.
    assert.equal(
      await page.locator("#coachText").getAttribute("aria-live"),
      "off",
    );
    await reopenCoach();
    assert.equal(await coachText(), await hintText());
    await openFirstDrill();
    await assertNoHint();
    await page.locator("#reveal").click();
    await page.waitForFunction(() =>
      document
        .querySelector("#workStatus")
        .textContent.startsWith("Engine preferred"),
    );
    // A failed Next position leaves the board on the position the user can see, and Hint still asks
    // about that position rather than the one the click could not load (#474).
    const drillAsks = [];
    page.on("request", (r) => {
      if (r.url().endsWith("/api/drill")) drillAsks.push(r.postDataJSON()?.index);
    });
    await openFirstDrill();
    const shownIndex = drillAsks.at(-1);
    // The next position is a different one, as it is whenever the profile holds more than one.
    await page.evaluate((i) => {
      boardData.next = i === 1 ? 0 : 1;
    }, shownIndex);
    const shownDrill = () =>
      page.evaluate(() => ({
        fen: boardData.fen,
        counter: document.querySelector("#drillCount").textContent,
        status: document.querySelector("#workStatus").textContent,
      }));
    const before = await shownDrill();
    await page.route("**/api/drill", (route) =>
      route.fulfill({ status: 500, json: { error: "Next failed" } }),
    );
    await page.locator("#nextDrill").click();
    await page.locator("#toast", { hasText: "Next failed" }).waitFor();
    await idle();
    assert.deepEqual(await shownDrill(), before);
    const [hintAsk] = await Promise.all([
      page.waitForRequest("**/api/hint"),
      hintButton.click(),
    ]);
    assert.equal(hintAsk.postDataJSON().index, shownIndex);
    await idle();
    await page.unroute("**/api/drill");
    const [retryAsk] = await Promise.all([
      page.waitForRequest("**/api/drill"),
      page.locator("#nextDrill").click(),
    ]);
    assert.notEqual(retryAsk.postDataJSON().index, shownIndex);
    // The turning point label stays accessible and fits a narrow screen (#332).
    await scanA11y("drill");
    await page.setViewportSize({ width: 320, height: 844 });
    assert(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    );
    await page.screenshot({
      path: "test-results/drill-mobile.png",
      fullPage: true,
    });
    await page.setViewportSize({ width: 1200, height: 900 });
    await page.locator("#coachButton").click();
    await page.waitForFunction(() =>
      document
        .querySelector("#chatLog")
        .textContent.includes("PracticePartner"),
    );
    assert.match(
      await page.locator("#chatLog").textContent(),
      /Turning point win chance fell \d+ points/,
    );
    assert(
      (await page.locator("#chatLog").textContent()).split(/\s+/).length <= 40,
    );
    // Save/export round-trip and responsive layout.
    const [download] = await Promise.all([
      page.waitForEvent("download"),
      page.locator("#export").click(),
    ]);
    fs.mkdirSync("test-results", { recursive: true });
    const exported = path.join("test-results", "export.json");
    await download.saveAs(exported);
    const saved = JSON.parse(fs.readFileSync(exported, "utf8"));
    assert.equal(saved.username, "PracticePartner");
    // Import three drills with the second already solved, for the Next check below (#322). The third has no win_drop, like an old profile (#332).
    const drill = saved.puzzles[0];
    saved.puzzles = [
      drill,
      { ...drill, solved: true },
      { ...drill, win_drop: undefined },
    ];
    fs.writeFileSync(exported, JSON.stringify(saved));
    await page.locator("#back").click();
    await assertHeader(false);
    await page.locator("#importFile").setInputFiles(exported);
    let replaceMessage = "";
    page.once("dialog", (d) => {
      replaceMessage = d.message();
      d.dismiss();
    });
    await page.locator("#importButton").click();
    await page.waitForFunction(
      () =>
        document.querySelector("#homeStatus").textContent ===
        "Import cancelled",
    );
    assert(replaceMessage.includes("PracticePartner"));
    page.once("dialog", (d) => d.accept());
    await page.locator("#importButton").click();
    await page.locator("#room").waitFor({ state: "visible", timeout: 10000 });
    await page.setViewportSize({ width: 390, height: 844 });
    assert(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth,
      ),
    );
    await scanA11y("mobile room");
    await page.screenshot({ path: "test-results/mobile.png", fullPage: true });
    await page.setViewportSize({ width: 1200, height: 900 });
    await page.screenshot({
      path: "test-results/workspace.png",
      fullPage: true,
    });
    // Reduced motion: one rule turns off every transition and animation (#247).
    const transitionOf = (sel) =>
      page
        .locator(sel)
        .first()
        .evaluate((e) =>
          [...new Set(getComputedStyle(e).transitionDuration.split(", "))].join(
            ", ",
          ),
        );
    await page.emulateMedia({ reducedMotion: "no-preference" });
    assert.equal(await transitionOf("#back"), "0.15s");
    assert.equal(await transitionOf("#coachPanel"), "0.15s");
    await page.emulateMedia({ reducedMotion: "reduce" });
    assert.equal(await transitionOf("#back"), "0s");
    assert.equal(await transitionOf("#coachPanel"), "0s");
    await page.emulateMedia({ reducedMotion: "no-preference" });
    // The two older rules are replaced by that one rule.
    const css = await page.evaluate(() =>
      fetch("/app.css").then((r) => r.text()),
    );
    assert.equal((css.match(/prefers-reduced-motion/g) || []).length, 1);
    assert(!css.includes("prefers-reduced-motion:no-preference"));
    // A correct move raises the solved count, and Next skips solved drills until all are solved (#322).
    const drillShows = (start) =>
      page.waitForFunction(
        (s) =>
          document.querySelector("#drillCount").textContent.startsWith(s) &&
          !document.body.hasAttribute("aria-busy"),
        start,
      );
    const solveDrill = async () => {
      await page.locator("#move").fill(drill.best_move);
      await page.locator("#moveButton").click();
    };
    await page.locator("#modeButton").click();
    await drillShows("1 / 3 · 1 solved · ");
    const otherMove = await page.evaluate(
      (best) => boardData.legal.find((m) => m !== best),
      drill.best_move,
    );
    // Only the correct answer sounds, as a capture when it is one (#435).
    await heard();
    await page.locator("#move").fill(otherMove);
    await page.locator("#moveButton").click();
    await page.locator("#workStatus", { hasText: "Try again" }).waitFor();
    await idle();
    // A wrong move does not reveal the answer (#437).
    await assertNoHint();
    assert.deepEqual(await heard(), []);
    await solveDrill();
    await drillShows("1 / 3 · 2 solved · ");
    const solution = await page.evaluate(() => boardData.solution);
    assert.deepEqual(await heard(), [
      /[+#]$/.test(solution)
        ? "Check"
        : solution.includes("x")
          ? "Capture"
          : "Move",
    ]);
    // The solved position stays on the board, without a hint or another move, until the next drill (#426).
    const solvedBoard = () =>
      page.evaluate(() => ({
        fen: boardData.fen,
        last: [...document.querySelectorAll("#board .last")]
          .map((b) => b.dataset.square)
          .sort(),
        hint: document.querySelector("#coachText").textContent,
      }));
    const solved = await solvedBoard();
    assert.notEqual(solved.fen, drill.fen);
    assert.deepEqual(
      solved.last,
      [drill.best_move.slice(0, 2), drill.best_move.slice(2, 4)].sort(),
    );
    assert.equal(solved.hint, "");
    assert.equal(await hintButton.isDisabled(), true);
    await page.locator("#move").fill(otherMove);
    await page.locator("#moveButton").click();
    await page.waitForFunction(
      () => !document.body.hasAttribute("aria-busy"),
    );
    assert.deepEqual(await solvedBoard(), solved);
    await page.locator("#nextDrill").click();
    await drillShows("3 / 3 · 2 solved · ");
    assert(
      !(await page.locator("#drillCount").textContent()).includes(
        "Turning point",
      ),
    );
    await page.locator("#reveal").click();
    await page.waitForFunction(
      () =>
        document
          .querySelector("#workStatus")
          .textContent.startsWith("Engine preferred") &&
        !document.body.hasAttribute("aria-busy"),
    );
    await page.locator("#nextDrill").click();
    await page.waitForFunction(
      () =>
        document.querySelector("#workStatus").textContent ===
          "Find the strongest reply" &&
        !document.body.hasAttribute("aria-busy"),
    );
    await drillShows("3 / 3 · 2 solved · ");
    // Dragging the answer solves a drill too (#254).
    await drag(drill.best_move.slice(0, 2), drill.best_move.slice(2, 4));
    await drillShows("3 / 3 · 3 solved · ");
    await page.locator("#nextDrill").click();
    await drillShows("2 / 3 · 3 solved · ");
    if (process.env.STOCKLLAMA_LIVE_TEST === "1") {
      await page.locator("#back").click();
      await page
        .locator("#username")
        .fill(process.env.CHESS_USERNAME || "Hikaru");
      await page.locator("#learnButton").click();
      await page
        .locator("#samplePanel")
        .waitFor({ state: "visible", timeout: 30000 });
      const recommended = Number(await page.locator("#limit").inputValue());
      assert(recommended >= 1 && recommended <= 20);
      await page.locator("#limit").fill("1");
      await page.locator("#analyseButton").click();
      await page
        .locator("#room")
        .waitFor({ state: "visible", timeout: 180000 });
      assert(
        (await page.locator("#playerTitle").textContent())
          .toLowerCase()
          .includes((process.env.CHESS_USERNAME || "Hikaru").toLowerCase()),
      );
      await page.screenshot({
        path: "test-results/live-profile.png",
        fullPage: true,
      });
    }
    // One bar covers the first load, home and the room (#458). The clock is paused, so only runFor moves the bar.
    const slow = await browser.newPage({
      viewport: { width: 1200, height: 900 },
    });
    slow.on("pageerror", (e) => errors.push(e.message));
    await slow.clock.install({ time: 0 });
    await slow.clock.pauseAt(1000);
    const waitBar = slow.locator("#waitBar");
    const waitPercent = slow.locator("#waitPercent");
    const layout = () =>
      slow.evaluate(() =>
        ["header", "main"].map((e) =>
          JSON.stringify(document.querySelector(e).getBoundingClientRect()),
        ),
      );
    // Holds the request that start makes, runs during, then lets the request finish.
    const holdRequest = async (path, start, during, failure) => {
      let release;
      const held = new Promise((r) => (release = r));
      await slow.route(path, async (route) => {
        await held;
        return failure ? route.fulfill(failure) : route.continue();
      });
      await Promise.all([slow.waitForRequest(path), start()]);
      await during();
      release();
      await slow.waitForFunction(
        () => !document.body.hasAttribute("aria-busy"),
      );
      await slow.unroute(path);
    };
    const assertSlow = async (path, start, failure) => {
      const during = async () => {
        const before = await layout();
        await slow.clock.runFor(199);
        assert.equal(await waitBar.isVisible(), false);
        await slow.clock.runFor(1);
        assert.equal(await waitBar.isVisible(), true);
        let last = 0;
        for (let i = 0; i < 20; i++) {
          const value = await waitBar.evaluate((e) => e.value);
          assert(value > last && value < 90, `${path}: ${last} to ${value}`);
          assert.equal(
            await waitPercent.innerText(),
            `${Math.round(value)}%`,
          );
          last = value;
          await slow.clock.runFor(1000);
        }
        assert.deepEqual(await layout(), before);
        // It has a name, and a fixed text in place of each percent.
        const named = slow.getByRole("progressbar", { name: "Loading" });
        assert.equal(await named.count(), 1);
        assert.equal(
          await named.getAttribute("aria-valuetext"),
          "Please wait",
        );
        assert.equal(await slow.locator("[aria-live] #waitBar").count(), 0);
      };
      await holdRequest(path, start, during, failure);
      assert.equal(await waitBar.evaluate((e) => e.value), 100);
      assert.equal(await waitPercent.innerText(), "100%");
      await slow.clock.runFor(200);
      assert.equal(await waitBar.isVisible(), false);
      assert.equal(await waitPercent.isVisible(), false);
    };
    const failure = { status: 500, json: { error: "Request failed" } };
    await assertSlow("**/api/state", () => slow.goto(page.url()));
    const load = () => slow.locator("#loadButton").click();
    await assertSlow("**/api/load", load, failure);
    await assertSlow("**/api/load", load);
    await slow.locator("#room").waitFor();
    const switchMode = () => slow.locator("#modeButton").click();
    await assertSlow("**/api/drill", switchMode, failure);
    // A fast request never shows the bar, also after it is done.
    await holdRequest("**/api/drill", switchMode, () => slow.clock.runFor(199));
    assert.equal(await waitBar.isVisible(), false);
    await slow.clock.runFor(1000);
    assert.equal(await waitBar.isVisible(), false);
    // The same bar shows the real percentage of a job (#459).
    await slow.locator("#back").click();
    const status = slow.locator("#homeStatus");
    let job;
    await slow.route("**/api/progress", (route) => route.fulfill({ json: job }));
    for (const path of ["learn", "sync", "engine/install"])
      await slow.route(`**/api/${path}`, (route) => route.fulfill({ json: {} }));
    await slow.route("**/api/preview", (route) =>
      route.fulfill({ json: { available: 1, recommended: 1 } }),
    );
    // The job reports a percentage while it runs, and the bar follows at its next step.
    const jobReports = async (message, percent, start) => {
      job = { busy: true, message, percent };
      await (start ? start() : slow.clock.runFor(250));
      await status.filter({ hasText: message }).waitFor();
      await slow.clock.runFor(200);
    };
    const assertOnlyPercent = async (percent) => {
      assert.equal(await waitBar.evaluate((e) => e.value), percent);
      assert.equal(
        await waitBar.getAttribute("aria-valuetext"),
        `${percent}%`,
      );
      assert.equal(await slow.locator("progress:visible").count(), 1);
      assert.deepEqual(
        await slow.evaluate(() => document.body.innerText.match(/\d+%/g)),
        [`${percent}%`],
      );
    };
    const jobEnds = async (message, error = "") => {
      job = { busy: false, message, percent: 42, error };
      await slow.clock.runFor(250);
      await slow.waitForFunction(
        () => !document.body.hasAttribute("aria-busy"),
      );
      assert.equal(await status.textContent(), message);
      await slow.clock.runFor(200);
      assert.equal(await waitBar.isVisible(), false);
      assert.equal(await waitPercent.isVisible(), false);
      assert.equal(await slow.locator("#cancelButton").isVisible(), false);
    };
    await slow.locator("#username").fill("PracticePartner");
    await slow.locator("#learnButton").click();
    const build = () => slow.locator("#analyseButton").click();
    for (const [message, error] of [
      ["Cancelled"],
      ["Task failed", "Engine stopped"],
      ["Ready"],
    ]) {
      await slow.clock.runFor(6000); // an earlier error toast is gone by then
      await jobReports("Starting", 0, build);
      await assertOnlyPercent(0);
      for (const percent of [10, 42]) {
        await jobReports(`Analysing game ${percent}`, percent);
        await assertOnlyPercent(percent);
      }
      assert.equal(await slow.locator("#cancelButton").isVisible(), true);
      await jobEnds(message, error);
      assert.equal(
        await slow.locator("#toast.error").isVisible(),
        Boolean(error),
      );
    }
    await slow.locator("#room").waitFor();
    await slow.locator("#back").click();
    // A sync has no real percentage, so it keeps the estimate.
    await jobReports("Syncing games", 0, () =>
      slow.locator("#syncButton").click(),
    );
    assert((await waitBar.evaluate((e) => e.value)) > 0);
    await jobEnds("Added 3 games");
    // An install shows it above the open settings dialog, and closing the dialog keeps it.
    await slow.locator("#openSettings").click();
    await slow.locator("#settingsDialog").waitFor();
    await slow.waitForFunction(() => !document.body.hasAttribute("aria-busy"));
    await jobReports("Downloading", 30, () =>
      slow.locator("#installEngine").click(),
    );
    await assertOnlyPercent(30);
    assert.equal(
      await slow.evaluate(() => document.elementFromPoint(600, 2).id),
      "waitBar",
    );
    await slow.locator("#closeSettings").click();
    await waitBar.waitFor(); // the close event comes just after the click
    await assertOnlyPercent(30);
    await jobEnds("Ready");
    // A job that already runs when the page opens shows it too, and never moves the bar back.
    await slow.route("**/api/state", async (route) => {
      const json = await (await route.fetch()).json();
      await slow.clock.runFor(1000);
      return route.fulfill({ json: { ...json, job: { busy: true } } });
    });
    await jobReports("Analysing", 5, () => slow.reload());
    assert((await waitBar.evaluate((e) => e.value)) > 5);
    await jobReports("Analysing", 55);
    await assertOnlyPercent(55);
    await slow.close();
    // Remove the saved player from the home list.
    await page.locator("#back").click();
    await page.locator("#saved").selectOption("practicepartner");
    page.once("dialog", (d) => d.accept());
    await page.locator("#removeButton").click();
    await page.waitForFunction(
      () =>
        ![...document.querySelectorAll("#saved option")].some(
          (o) => o.value === "practicepartner",
        ),
    );
    assert(percentages.includes(100));
    assert(percentages.every((p) => p >= 0 && p <= 100));
    assert.deepEqual(errors, []);
    assert.deepEqual(cspViolations, []);
    assert.deepEqual(
      [...new Set(soundRequests.map((url) => new URL(url).origin))],
      [new URL(page.url()).origin],
    );
    console.log(
      "GUI PASS: wide home layout, settings, secret redaction, sync and download games, site picker, linked accounts, PGN import, board moves, piece dragging, last-move highlight, move list, move sounds, sound button, mode toggle, wait bar, job percentages, drills, biggest leaks, coaching, export/import, mobile layout, accessibility" +
        (process.env.STOCKLLAMA_LIVE_TEST === "1"
          ? ", live username import"
          : ""),
    );
  } catch (e) {
    // Leave something to look at when CI fails: a screenshot of where it stopped
    // and the error next to the page it happened on.
    if (page) {
      try {
        fs.mkdirSync("test-results", { recursive: true });
        await page.screenshot({
          path: "test-results/failure.png",
          fullPage: true,
        });
        fs.writeFileSync(
          "test-results/failure.txt",
          `${e && e.stack ? e.stack : e}\nURL: ${page.url()}\n`,
        );
      } catch {
        // Saving the artifacts must not hide the original error.
      }
    }
    throw e;
  } finally {
    if (page && originalSettings)
      await page
        .evaluate(
          (s) =>
            fetch("/api/settings", {
              method: "POST",
              headers: {
                "Content-Type": "application/json",
                "X-StockLlama":
                  document.querySelector("meta[name=session]").content,
              },
              body: JSON.stringify({ ...s, clear_key: true }),
            }),
          originalSettings,
        )
        .catch(() => {});
    await browser.close();
  }
})().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
