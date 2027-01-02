const $ = (id) => document.getElementById(id);
// The head script has already selected the initial theme (#405).
function setTheme(light) {
  const root = document.documentElement;
  if (light) root.dataset.theme = "light";
  else delete root.dataset.theme;
  document.querySelector("meta[name=theme-color]").content =
    getComputedStyle(root).getPropertyValue("--bg");
  $("themeButton").ariaLabel = `Switch to ${light ? "dark" : "light"} theme`;
}
setTheme(document.documentElement.dataset.theme === "light");
$("themeButton").onclick = () => {
  const light = document.documentElement.dataset.theme !== "light";
  setTheme(light);
  try {
    localStorage.setItem("theme", light ? "light" : "dark");
  } catch {
    // The theme still changes, but only until a reload.
  }
};
const token = document.querySelector("meta[name=session]").content;
const clean = (text) =>
  String(text)
    .replace(/[.·:;→←↓…]/g, " ")
    .replace(/ +/g, " ")
    .trim();
let state,
  profile,
  boardData,
  shown, // what the board draws: boardData, or an earlier position without legal moves
  mode = "play",
  drillIndex = 0,
  selected = "",
  flipped = false, // the board is turned from its default side
  busy = false,
  sampleUser = "",
  sampleSite,
  hintVersion = 0,
  replies = [], // coach text of the current game, indexed by history length
  toastTimer,
  waitTimer,
  jobPercent; // the real percentage of a running job, if it reports one
const pieceNames = {
  k: "king",
  q: "queen",
  r: "rook",
  b: "bishop",
  n: "knight",
  p: "pawn",
};
const pieces = {
  K: "♚",
  Q: "♛",
  R: "♜",
  B: "♝",
  N: "♞",
  P: "♟",
  k: "♚",
  q: "♛",
  r: "♜",
  b: "♝",
  n: "♞",
  p: "♟",
};
async function api(path, data) {
  const r = await fetch("/api/" + path, {
    method: data === undefined ? "GET" : "POST",
    headers: { "Content-Type": "application/json", "X-StockLlama": token },
    body: data === undefined ? undefined : JSON.stringify(data),
  });
  const text = await r.text();
  let value;
  try {
    value = JSON.parse(text);
  } catch {
    throw Error("Service unavailable");
  }
  if (!r.ok) throw Error(clean(value.error || "Request failed"));
  return value;
}
function toast(text, error = false, ms = 6000) {
  clearTimeout(toastTimer);
  $("toast").textContent = clean(text);
  $("toast").classList.toggle("error", error);
  $("toast").hidden = false;
  toastTimer = setTimeout(() => ($("toast").hidden = true), ms);
}
function setWait(percent) {
  $("waitBar").value = percent;
  const text = Math.round(percent) + "%";
  $("waitPercent").textContent = text;
  // Screen readers can read a real percentage, but not an estimate.
  $("waitBar").ariaValueText = jobPercent === undefined ? "Please wait" : text;
}
// Only jobs report progress, so for other requests the percentage is an estimate.
// It slows down towards 90% and reaches 100% when the work is done.
function startWait() {
  const bar = $("waitBar");
  clearInterval(waitTimer);
  bar.hidden = true;
  jobPercent = undefined;
  setWait(0);
  // The first step is also what shows the bar, so a quick request never does.
  waitTimer = setInterval(() => {
    bar.hidden = false;
    // A job can start after a slow request, so its percentage never moves the bar back.
    const estimate = bar.value + (90 - bar.value) * 0.05;
    setWait(Math.max(bar.value, jobPercent ?? estimate));
  }, 200);
}
function endWait() {
  clearInterval(waitTimer);
  setWait(100);
  waitTimer = setTimeout(() => ($("waitBar").hidden = true), 200);
}
async function action(fn) {
  if (busy) return;
  busy = true;
  startWait();
  document.body.setAttribute("aria-busy", "true");
  for (const id of [
    "learnButton",
    "importButton",
    "analyseButton",
    "moveButton",
    "coachButton",
    "syncButton",
    "downloadGames",
  ])
    $(id).disabled = true;
  try {
    await fn();
  } catch (e) {
    toast(e.message, true);
  } finally {
    busy = false;
    endWait();
    document.body.removeAttribute("aria-busy");
    for (const id of [
      "learnButton",
      "importButton",
      "analyseButton",
      "moveButton",
      "coachButton",
      "syncButton",
      "downloadGames",
    ])
      $(id).disabled = false;
  }
}
async function refresh() {
  state = await api("state");
  const update =
    state.engine_release &&
    state.engine_release !== state.engine_release_pinned;
  $("engineNote").textContent = update
    ? `Stockfish update available (${state.engine_release} → ${state.engine_release_pinned}). Open Settings to install it.`
    : state.engine_installed
      ? "Stockfish ready"
      : "Open Settings to install Stockfish";
  $("installEngine").textContent = update
    ? "Update Stockfish"
    : "Install Stockfish";
  // Saved players open the section when they first appear. After that it stays as the user left it.
  if ($("savedArea").hidden && state.profiles.length)
    $("moreOptions").open = true;
  $("savedArea").hidden = !state.profiles.length;
  const old = $("saved").value;
  $("saved").replaceChildren(
    ...state.profiles.map((name) => {
      const o = document.createElement("option");
      o.value = name;
      o.textContent = name;
      return o;
    }),
  );
  if (state.profiles.includes(old)) $("saved").value = old;
  coachLabel();
  return state;
}
function coachLabel() {
  const p = state.settings.provider;
  $("providerTag").textContent =
    p === "builtin" ? "Stockfish" : p === "ollama" ? "Ollama" : "API coach";
  $("cloudNote").textContent =
    p === "api"
      ? "Ask sends the position summary to your API provider"
      : p === "ollama"
        ? "Ask uses your local model Hints use Stockfish"
        : "Move recommendations work offline without a language model";
}
async function fields() {
  const s = await api("settings");
  for (const id of ["provider", "endpoint", "model", "folder", "engine"])
    $(id).value = s[id] || "";
  $("useGPU").checked = !!s.use_gpu;
  $("apiKey").value = "";
  $("apiKey").placeholder = state.has_key
    ? "Key loaded for this session"
    : "Paste your API key";
  $("clearKey").checked = false;
  showProvider();
  hardware();
}
function showProvider() {
  const p = $("provider").value;
  document
    .querySelectorAll(".model-field")
    .forEach((e) => (e.hidden = p === "builtin"));
  document
    .querySelectorAll(".ollama-field")
    .forEach((e) => (e.hidden = p !== "ollama"));
  document
    .querySelectorAll(".api-field")
    .forEach((e) => (e.hidden = p !== "api"));
  $("useGPU").disabled = p !== "ollama";
}
async function hardware() {
  try {
    const g = await api("hardware");
    $("gpuStatus").textContent = g.active
      ? "✓ GPU active for the selected model"
      : g.detected
        ? "✓ GPU detected " + clean(g.name)
        : "GPU not confirmed Ollama can still try automatic detection";
  } catch {
    $("gpuStatus").textContent = "GPU status unavailable";
  }
}
function settingsPayload() {
  const s = {};
  for (const id of ["provider", "endpoint", "model", "folder", "engine"])
    s[id] = $(id).value.trim();
  s.api_key = $("apiKey").value;
  s.clear_key = $("clearKey").checked;
  s.use_gpu = $("useGPU").checked;
  return s;
}
async function saveSettings() {
  await api("settings", settingsPayload());
  $("apiKey").value = "";
  $("clearKey").checked = false;
  await refresh();
  $("settingsStatus").textContent = "Saved";
}
async function detectModels() {
  await saveSettings();
  $("modelStatus").textContent = "Looking for models";
  const r = await api("models", {});
  $("models").replaceChildren(
    ...r.models.map((name) => {
      const o = document.createElement("option");
      o.value = name;
      return o;
    }),
  );
  if (!$("model").value && r.models.length) $("model").value = r.models[0];
  $("modelStatus").textContent = clean(r.message);
  hardware();
}
function showProgress(j) {
  const text = clean(j.message);
  $("homeStatus").textContent = text;
  $("settingsStatus").textContent = text;
  $("cancelButton").hidden = !j.busy;
  // A sync cannot know how much is left and always reports 0, so it keeps the estimate.
  if (j.busy && !text.startsWith("Syncing")) jobPercent = j.percent;
}
async function waitForJob(open = true) {
  for (;;) {
    const j = await api("progress");
    showProgress(j);
    if (j.error) throw Error(j.error);
    if (!j.busy) {
      await refresh();
      if (open && state.profile && j.message !== "Cancelled") {
        openRoom();
        // The room hides the home status, so a build warning needs the toast.
        if (j.message !== "Ready") toast(j.message, false, 12000);
      }
      return;
    }
    await new Promise((r) => setTimeout(r, 250));
  }
}
async function preview(file) {
  const username = $("username").value.trim(),
    input = file ? { username } : { site: $("site").value, username };
  $("homeStatus").textContent = "Fetching recent games";
  let r;
  try {
    if (file) {
      if (file.size > 12 * 1024 * 1024)
        throw Error("Choose a file smaller than 12 MB");
      input.filename = file.name;
      input.content = await file.text();
    }
    r = await api("preview", input);
  } finally {
    $("homeStatus").textContent = "";
  }
  if (r.profile) {
    if (
      r.exists &&
      !confirm(
        "Replace saved player " +
          JSON.parse(input.content).username +
          " with this profile",
      )
    ) {
      $("homeStatus").textContent = "Import cancelled";
      return;
    }
    await api("learn", input);
    await waitForJob();
    return;
  }
  sampleUser = username;
  sampleSite = input.site;
  $("limit").max = Math.min(50, r.available);
  $("limit").value = r.recommended;
  $("sampleText").textContent =
    `${r.available} games in this sample We recommend ${r.recommended}`;
  $("samplePanel").hidden = false;
  $("homeStatus").textContent = r.cached
    ? "Using saved games No download needed"
    : "Games ready";
}
function openRoom() {
  profile = state.profile;
  mode = "play";
  drillIndex = 0;
  $("home").hidden = true;
  $("room").hidden = false;
  $("roomBar").hidden = false;
  $("playerTitle").textContent = profile.username;
  $("playerTitle").title = profile.username; // the header can cut a long name short
  $("gameCount").textContent = profile.games;
  $("moveCount").textContent = profile.analysed_moves;
  $("puzzleCount").textContent = profile.puzzle_count;
  for (const id of ["leaksTitle", "leakHeadline", "leaks"])
    $(id).hidden = !profile.headline && !profile.leaks.length;
  $("leakHeadline").textContent = profile.headline;
  $("leaks").replaceChildren(
    ...profile.leaks.map((text) => {
      const li = document.createElement("li");
      li.textContent = text;
      return li;
    }),
  );
  $("openings").replaceChildren(
    ...Object.entries(profile.openings)
      .sort((a, b) => b[1] - a[1])
      .slice(0, 3)
      .map(([name, n]) => {
        const p = document.createElement("p");
        p.textContent = clean(name) + " in " + n + " games";
        return p;
      }),
  );
  setCoachOpen(true);
  $("chatLog").replaceChildren();
  $("modeButton").disabled = !profile.puzzle_count;
  boardData = state.board;
  setModeUI();
  drawBoard();
  window.scrollTo(0, 0);
}
function setModeUI() {
  setFlipped(false);
  const names = ["Sparring", "Tactical practice"];
  if (mode === "drill") names.reverse();
  $("modeName").textContent = names[0];
  $("modeButton").ariaLabel = `${names[0]}, switch to ${names[1]}`;
  $("playControls").hidden = mode !== "play";
  $("drillControls").hidden = mode !== "drill";
  $("moveButton").textContent = mode === "play" ? "Play" : "Check";
  $("color").value = boardData.human || "white";
  // In practice #hintText already reads the hint out, so the coach panel does not repeat it.
  $("coachText").ariaLive = mode === "drill" ? "off" : "polite";
  viewPly();
  replies = [];
}
// The last move pair in words, or a single ply when the opponent opened or did not reply.
function moveSentence() {
  const { history, human, turn, outcome } = boardData;
  const said = history
    .slice(turn === human ? -2 : -1)
    .map(({ san }, i, plies) => {
      const move = san
        .replace("O-O-O", "queenside castling")
        .replace("O-O", "kingside castling")
        .replace(/^[KQRBN]/, (p) => pieceNames[p.toLowerCase()] + " ")
        .replace(/([a-h1-8])(?=[a-h][1-8])/, "$1 ") // Nbd2 is "knight b d2"
        .replace(/ ?x/, " takes ")
        .replace(
          /=(.)/,
          (_, p) => " promotes to " + pieceNames[p.toLowerCase()],
        )
        .replace("+", ", check")
        .replace("#", ", checkmate");
      const mine = (i === plies.length - 1) === (turn !== human);
      return `${mine ? "You" : "Opponent"} played ${move}.`;
    });
  if (said.length && outcome !== "*") said.push(`Game finished ${outcome}.`);
  return said.join(" ");
}
// Drills are single positions without a history.
const playedMoves = () =>
  (mode === "play" && boardData.history) || [];
function drawMoves() {
  const rows = [];
  playedMoves().forEach(({ san }, ply) => {
    // Every game starts from the usual position, so White has the even plies.
    if (ply % 2 === 0) rows.push(document.createElement("li"));
    const b = document.createElement("button");
    b.type = "button";
    b.className = "quiet";
    b.textContent = san;
    b.onclick = () => viewPly(ply);
    rows.at(-1).append(b);
  });
  $("moveList").replaceChildren(...rows);
}
// Puts the position after a ply on the board. Only the latest one, the default, can be played.
function viewPly(ply = playedMoves().length - 1) {
  const history = playedMoves(),
    last = history.length - 1,
    latest = ply === last;
  if (latest) shown = boardData;
  else {
    const { fen, uci, san } = history[ply];
    shown = { fen, last_move: uci, inCheck: /[+#]$/.test(san) };
  }
  selected = "";
  renderSquares();
  hintPath.removeAttribute("d");
  drawnPath.removeAttribute("d");
  $("hintText").textContent = "";
  // A drawn game can still have legal moves.
  $("hint").disabled =
    !shown.legal?.length || (shown.outcome || "*") !== "*";
  $("moves").hidden = !history.length;
  $("viewNote").textContent = latest
    ? ""
    : "Viewing an earlier position. Choose the last move to play on. The coach follows the latest position.";
  $("moveList")
    .querySelectorAll("button")
    .forEach((b, i) => {
      if (i === ply) b.setAttribute("aria-current", "true");
      else b.removeAttribute("aria-current");
    });
  const targets = {
    firstMove: 0,
    previousMove: Math.max(ply - 1, 0),
    nextMove: Math.min(ply + 1, last),
    lastMove: last,
  };
  for (const [id, target] of Object.entries(targets)) {
    const atEnd = target === ply;
    // Unlike disabled, aria-disabled keeps the keyboard focus on the button.
    $(id).ariaDisabled = atEnd;
    $(id).onclick = atEnd ? null : () => stepTo(target);
  }
}
// The page stays still, and only the list scrolls to the highlighted move.
function stepTo(ply) {
  viewPly(ply);
  const list = $("moveList");
  list.scrollTop =
    list.querySelector("[aria-current]").offsetTop - list.clientHeight / 2;
}
// Fields, the board and the chat log keep their own keyboard behavior.
document.addEventListener("keydown", (e) => {
  const id = {
    ArrowLeft: "previousMove",
    ArrowRight: "nextMove",
    Home: "firstMove",
    End: "lastMove",
  }[e.key];
  if (!id || e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
  if (e.target.closest("input, textarea, select, #board, #chatLog")) return;
  if ($("room").hidden || $("moves").hidden) return;
  if (document.querySelector("dialog[open]")) return;
  const step = $(id).onclick; // Empty at the ends.
  if (!step) return;
  e.preventDefault();
  step();
});
function drawBoard(announcement = "") {
  // After an undo, drop the replies to moves that were taken back.
  replies.splice(playedMoves().length + 1);
  drawMoves();
  viewPly();
  $("moveList").scrollTop = $("moveList").scrollHeight;
  // The sentence covers the status text, so only one of the two is read out.
  $("workStatus").ariaLive = announcement ? "off" : "polite";
  $("moveStatus").textContent = announcement;
  $("workStatus").textContent = clean(boardData.message || "Your move");
  if (boardData.outcome && boardData.outcome !== "*")
    $("workStatus").textContent = "Game finished " + boardData.outcome;
  if (mode === "drill") {
    const phase = boardData.phase || "";
    $("drillCount").textContent = [
      `${drillIndex + 1} / ${profile.puzzle_count}`,
      `${boardData.solved_count} solved`,
      phase.charAt(0).toUpperCase() + phase.slice(1),
      (boardData.kind || "").replaceAll("_", " "),
      boardData.win_drop
        ? `Turning point · win chance −${boardData.win_drop} %`
        : "",
    ]
      .filter(Boolean)
      .join(" · ");
  }
  updateHint();
}
// Call before asking the coach. The returned function stores the answer with the position it is about,
// unless that position has since left the game.
function replyKeeper() {
  if (mode !== "play" || !boardData.history) return () => {};
  const game = replies,
    ply = boardData.history.length,
    fenAt = () => boardData.history[ply - 1]?.fen,
    fen = fenAt();
  return (text) => {
    if (game === replies && boardData.history.length >= ply && fenAt() === fen)
      replies[ply] = text;
  };
}
async function updateHint(store = true) {
  if ($("coachPanel").classList.contains("closed")) return;
  const revision = ++hintVersion;
  // Practice names a move only after Hint is clicked, and not once it is solved.
  if (mode === "drill") {
    $("coachText").textContent = boardData.correct
      ? ""
      : $("hintText").textContent || "Find the best move or click Hint";
    return;
  }
  $("coachText").textContent = "Finding a reply";
  const keep = replyKeeper();
  try {
    const r = await api("hint", { mode, index: drillIndex });
    if (store) keep(r.text);
    if (revision === hintVersion) $("coachText").textContent = r.text;
  } catch (e) {
    if (revision === hintVersion) $("coachText").textContent = clean(e.message);
  }
}
// The 64 squares are created once, in screen order, and renderSquares updates them in place.
const squares = Array.from({ length: 64 }, (_, i) => {
  const b = document.createElement("button");
  b.type = "button";
  b.tabIndex = i ? -1 : 0;
  return b;
});
const svgNS = "http://www.w3.org/2000/svg",
  hintArrow = document.createElementNS(svgNS, "svg"),
  hintPath = document.createElementNS(svgNS, "path"),
  drawnPath = document.createElementNS(svgNS, "path");
hintArrow.setAttribute("class", "hint-arrow");
hintArrow.setAttribute("viewBox", "0 0 8 8");
hintArrow.setAttribute("aria-hidden", "true");
drawnPath.setAttribute("class", "drawn-arrow");
hintArrow.append(hintPath, drawnPath);
$("board").append(...squares, hintArrow);
// The squares are in screen order, so their places already follow the board's orientation.
function drawArrow(path, move) {
  path.dataset.move = move;
  const [from, to] = [move.slice(0, 2), move.slice(2, 4)].map((sq) =>
      squares.findIndex((b) => b.dataset.square === sq),
    ),
    x = from % 8,
    y = Math.floor(from / 8),
    dx = (to % 8) - x,
    dy = Math.floor(to / 8) - y,
    length = Math.hypot(dx, dy),
    neck = length - 0.4;
  // Drawn pointing right from the start square's centre, then turned.
  path.setAttribute(
    "d",
    `M.25-.09H${neck}v-.17L${length} 0 ${neck} .26v-.17H.25Z`,
  );
  path.setAttribute(
    "transform",
    `translate(${x + 0.5} ${y + 0.5}) rotate(${(Math.atan2(dy, dx) * 180) / Math.PI})`,
  );
}
$("board").onclick = (e) => {
  // Firefox fires a click after a drag. Keyboard clicks have no detail.
  if (dragged && e.detail) return;
  const b = e.target.closest(".square");
  if (!b) return;
  b.focus(); // Safari does not focus a clicked button.
  clickSquare(b.dataset.square);
};
// Only the last focused square is a Tab stop; the arrow keys reach the others.
$("board").addEventListener("focusin", (e) => {
  for (const b of squares) b.tabIndex = b === e.target ? 0 : -1;
});
$("board").onkeydown = (e) => {
  if (e.altKey || e.ctrlKey || e.metaKey) return;
  if (e.key === "Escape") {
    selected = "";
    renderSquares();
    return;
  }
  const step = {
    ArrowLeft: [-1, 0],
    ArrowRight: [1, 0],
    ArrowUp: [0, -1],
    ArrowDown: [0, 1],
  }[e.key];
  if (!step) return;
  e.preventDefault();
  const i = squares.indexOf(e.target),
    x = (i % 8) + step[0],
    y = Math.floor(i / 8) + step[1];
  if (x >= 0 && x < 8 && y >= 0 && y < 8) squares[y * 8 + x].focus();
};
function setFlipped(on) {
  flipped = on;
  $("flipBoard").ariaPressed = on;
}
$("flipBoard").onclick = () => {
  setFlipped(!flipped);
  renderSquares();
  // The Tab stop and the arrows stay with their squares.
  const i = squares.findIndex((b) => b.tabIndex === 0);
  squares[i].tabIndex = -1;
  squares[63 - i].tabIndex = 0;
  for (const path of [hintPath, drawnPath])
    if (path.hasAttribute("d")) drawArrow(path, path.dataset.move);
};
function renderSquares() {
  const cells = {},
    [placement, turn] = shown.fen.split(" ");
  placement
    .split("/")
    .forEach((row, y) => {
      let x = 0;
      for (const ch of row) {
        if (/[1-8]/.test(ch)) x += Number(ch);
        else {
          cells[String.fromCharCode(97 + x) + (8 - y)] = ch;
          x++;
        }
      }
    });
  const flip = flipped !== (mode === "play" && boardData.human === "black"),
    last = shown.last_move || "",
    king = turn === "w" ? "K" : "k",
    check = shown.inCheck
      ? Object.keys(cells).find((sq) => cells[sq] === king)
      : shown.check;
  for (let y = 0; y < 8; y++)
    for (let x = 0; x < 8; x++) {
      const file = flip ? 7 - x : x,
        rank = flip ? y + 1 : 8 - y,
        sq = String.fromCharCode(97 + file) + rank,
        ch = cells[sq],
        b = squares[y * 8 + x];
      let cls =
        "square " +
        ((file + rank) % 2 ? "dark" : "light") +
        (ch ? (ch === ch.toUpperCase() ? " white" : " black") : "");
      if (last && (sq === last.slice(0, 2) || sq === last.slice(2, 4)))
        cls += " last";
      if (sq === check) cls += " check";
      let state = "";
      if (sq === selected) {
        cls += " selected";
        state = ", selected";
      }
      if (
        selected &&
        (shown.legal || []).some((m) => m.startsWith(selected + sq))
      ) {
        cls += " target";
        state = ", legal move";
      }
      if (b.className !== cls) b.className = cls;
      const label =
        sq +
        (ch
          ? ", " +
            (ch === ch.toUpperCase() ? "white " : "black ") +
            pieceNames[ch.toLowerCase()]
          : ", empty") +
        state;
      // The label names the square, its piece and its state, so the rest is unchanged when it is.
      if (b.getAttribute("aria-label") === label) continue;
      b.setAttribute("aria-label", label);
      b.dataset.square = sq;
      b.textContent = "";
      // The square's name comes from the label above, so the glyph and the coordinate are drawn
      // for the eye only; leaving them exposed made the visible text disagree with the name (#284).
      if (ch) {
        const span = document.createElement("span");
        span.textContent = pieces[ch];
        span.setAttribute("aria-hidden", "true");
        b.append(span);
      }
      if (x === 0 || y === 7) b.dataset.coord = y === 7 ? sq[0] : sq[1];
    }
}
function clickSquare(sq) {
  if (busy) return;
  const legal = shown.legal || [];
  if (selected) {
    const candidates = legal.filter((m) => m.startsWith(selected + sq));
    if (candidates.length) {
      if (candidates.length > 1) pickPromotion(selected + sq);
      else action(() => sendMove(candidates[0]));
      return;
    }
  }
  selected = legal.some((m) => m.startsWith(sq)) ? sq : "";
  renderSquares();
}
function pickPromotion(move) {
  const dialog = $("promotionDialog"),
    position = boardData;
  dialog.returnValue = ""; // Escape would keep the last choice.
  dialog.onclose = () => {
    const piece = dialog.returnValue;
    // A choice made for an earlier position is dropped.
    if (piece && boardData === position)
      return action(() => sendMove(move + piece));
    selected = "";
    renderSquares();
  };
  dialog.showModal();
}
// A press on a piece that can move becomes a drag after a few pixels; until then it is a click.
let drag,
  dragged = false;
const canMove = (prefix) =>
  (shown.legal || []).some((m) => m.startsWith(prefix));
$("board").onpointerdown = (e) => {
  if (drag) return;
  dragged = false;
  const square = e.target.closest(".square");
  if (busy || e.button || !e.isPrimary || !square) return;
  const from = square.dataset.square;
  if (!canMove(from)) return;
  square.setPointerCapture(e.pointerId);
  drag = { id: e.pointerId, square, from, x: e.clientX, y: e.clientY };
};
$("board").onpointermove = (e) => {
  if (e.pointerId !== drag?.id) return;
  if (!drag.piece) {
    if (Math.hypot(e.clientX - drag.x, e.clientY - drag.y) < 5) return;
    dragged = true;
    selected = "";
    clickSquare(drag.from);
    // The position changed, or a move is being sent, since the press.
    if (!selected) {
      drag = undefined;
      return;
    }
    drag.square.focus({ preventScroll: true }); // As a click does.
    // Inside its square the copy keeps the piece's colour and size.
    drag.piece = drag.square.querySelector("span").cloneNode(true);
    drag.piece.className = "drag-piece";
    drag.square.append(drag.piece);
  }
  drag.piece.style.transform = `translate(${e.clientX}px, ${e.clientY}px) translate(-50%, -50%)`;
};
function endDrag(e) {
  if (e.pointerId !== drag?.id) return;
  const { piece, from } = drag;
  drag = undefined;
  if (!piece) return;
  piece.remove();
  const to =
    e.type === "pointerup" &&
    document.elementFromPoint(e.clientX, e.clientY)?.closest(".square")?.dataset
      .square;
  // Back on its own square the piece stays selected, as after a click.
  if (to === from) return;
  if (selected === from && canMove(from + to)) return clickSquare(to);
  selected = "";
  renderSquares();
}
$("board").onpointerup = endDrag;
$("board").onpointercancel = endDrag;
$("board").onlostpointercapture = endDrag;
// The right button draws an arrow. These are mouse events because pressing a second button fires no pointerdown.
// Any other press, anywhere on the page, drops an unfinished arrow.
let arrowFrom;
document.addEventListener("mousedown", (e) => {
  const square = e.target.closest("#board .square")?.dataset.square;
  arrowFrom = e.buttons === 2 ? square : undefined;
  if (square && e.button === 0) drawnPath.removeAttribute("d");
});
$("board").onmouseup = (e) => {
  const to = e.target.closest(".square")?.dataset.square;
  if (arrowFrom && to && to !== arrowFrom) drawArrow(drawnPath, arrowFrom + to);
};
$("board").oncontextmenu = (e) => e.preventDefault();
// Each file loads once here. A clone would load it again in Safari, because the server sends no-store.
const sounds = Object.fromEntries(
  ["Move", "Capture", "Check", "GenericNotify"].map((name) => [
    name,
    new Audio(`./sounds/${name}.mp3`),
  ]),
);
let soundOn = true,
  waitingSounds = [];
try {
  soundOn = localStorage.getItem("sound") !== "off";
} catch {
  // Storage can be blocked. Sound is on by default.
}
$("soundButton").ariaPressed = soundOn;
$("soundButton").onclick = () => {
  soundOn = !soundOn;
  $("soundButton").ariaPressed = soundOn;
  if (!soundOn) {
    waitingSounds.forEach(clearTimeout);
    waitingSounds = [];
    for (const sound of Object.values(sounds)) sound.pause();
  }
  try {
    localStorage.setItem("sound", soundOn ? "on" : "off");
  } catch {
    // The choice still applies, but only until a reload.
  }
};
// One sound per move, with a gap before the next one, and one more when the game ends without checkmate.
function playSounds(sans, outcome = "*") {
  if (!soundOn) return;
  const names = sans.map((san) =>
    /[+#]$/.test(san) ? "Check" : san.includes("x") ? "Capture" : "Move",
  );
  if (outcome !== "*" && !sans.at(-1)?.endsWith("#"))
    names.push("GenericNotify");
  names.forEach((name, i) =>
    waitingSounds.push(
      setTimeout(() => {
        sounds[name].currentTime = 0;
        // The game goes on when the browser blocks the sound.
        sounds[name].play().catch(() => {});
      }, i * 400),
    ),
  );
}
async function sendMove(move) {
  const before = playedMoves().length;
  boardData =
    mode === "play"
      ? await api("play", { move })
      : await api("drill", { index: drillIndex, move });
  if (boardData.solution) boardData.message += " Play " + boardData.solution;
  drawBoard(mode === "play" ? moveSentence() : "");
  if (mode === "play")
    playSounds(
      boardData.history.slice(before).map((m) => m.san),
      boardData.outcome,
    );
  else if (boardData.correct) playSounds([boardData.solution]);
  $("move").value = "";
}
async function loadDrill(index = drillIndex) {
  const data = await api("drill", { index });
  // The index moves only after the request, so a failed one leaves the board and the counter on the position the user can see (#474).
  drillIndex = index;
  boardData = data;
  drawBoard();
}
function chatMessage(text, user = false) {
  const p = document.createElement("p");
  p.className = user ? "chat-user" : "chat-reply";
  p.textContent = clean(text);
  $("chatLog").append(p);
  while ($("chatLog").children.length > 6) $("chatLog").firstChild.remove();
  p.scrollIntoView({ block: "nearest" });
}
$("learnForm").onsubmit = (e) => {
  e.preventDefault();
  action(() => preview());
};
$("username").oninput = $("site").onchange = () => {
  $("samplePanel").hidden = true;
  sampleUser = "";
};
// The browser cannot point at a wrong name in a closed section, so Fetch would seem to do nothing.
$("otherUsername").oninvalid = () => ($("moreOptions").open = true);
// A second account sends accounts, which builds the profile from games stored by sync; the server's error says when none are stored.
$("analyseButton").onclick = () =>
  action(async () => {
    if (sampleUser !== $("username").value.trim())
      throw Error("Fetch games for this username first");
    const limit = Number($("limit").value);
    if (!Number.isInteger(limit) || limit < 1 || limit > Number($("limit").max))
      throw Error(`Choose from 1 to ${$("limit").max} games`);
    const other = $("otherUsername").value.trim();
    await api(
      "learn",
      other
        ? {
            accounts: [
              { site: sampleSite || "chesscom", username: sampleUser },
              { site: $("otherSite").value, username: other },
            ],
            limit,
          }
        : { username: sampleUser, site: sampleSite, limit },
    );
    await waitForJob();
  });
$("importButton").onclick = () =>
  action(async () => {
    const file = $("importFile").files[0];
    if (!file) throw Error("Choose a file first");
    await preview(file);
  });
// The saved list shows Lichess players as "<username> (Lichess)"; usernames have no spaces.
const savedPlayer = (name) => {
  const m = /^(\S+) \(Lichess\)$/.exec(name);
  return m ? { username: m[1], site: "lichess" } : { username: name };
};
$("loadButton").onclick = () =>
  action(async () => {
    state = await api("load", savedPlayer($("saved").value));
    openRoom();
  });
$("removeButton").onclick = () =>
  action(async () => {
    const name = $("saved").value;
    if (!confirm("Remove " + name + " from saved players")) return;
    await api("delete", savedPlayer(name));
    await refresh();
    toast("Removed " + name);
  });
$("back").onclick = () => {
  hintVersion++;
  $("roomBar").hidden = true;
  $("room").hidden = true;
  $("home").hidden = false;
  refresh().catch((e) => toast(e.message, true));
};
function setCoachOpen(open) {
  $("coachPanel").classList.toggle("closed", !open);
  $("toggleCoach").setAttribute("aria-expanded", String(open));
  if (!open) hintVersion++;
}
$("toggleCoach").onclick = () => {
  const open = $("coachPanel").classList.contains("closed");
  setCoachOpen(open);
  // While a move is being sent, the server can already be one position ahead of this board.
  if (open) updateHint(!busy);
};
$("closeCoach").onclick = () => setCoachOpen(false);
$("openSettings").onclick = () =>
  action(async () => {
    await fields();
    $("settingsStatus").textContent = "";
    // An open dialog covers the page, so the bar moves into it.
    $("settingsDialog").append($("waitBar"), $("waitPercent"));
    $("settingsDialog").showModal();
    if (state.settings.provider !== "builtin") await detectModels();
  });
$("closeSettings").onclick = () => {
  $("apiKey").value = "";
  $("settingsDialog").close();
};
$("settingsDialog").addEventListener("close", () => {
  $("apiKey").value = "";
  document.body.append($("waitBar"), $("waitPercent"));
});
$("provider").onchange = () => {
  showProvider();
  if ($("provider").value === "ollama")
    $("endpoint").value = "http://127.0.0.1:11434";
  if ($("provider").value === "api")
    $("endpoint").value = "https://your-provider.example/v1";
};
$("settingsForm").onsubmit = (e) => {
  e.preventDefault();
  action(saveSettings);
};
$("detect").onclick = () => action(detectModels);
$("browse").onclick = () =>
  action(async () => {
    const r = await api("browse", {});
    if (r.folder) $("folder").value = r.folder;
  });
$("startOllama").onclick = () =>
  action(async () => {
    $("endpoint").value = "http://127.0.0.1:11435";
    await saveSettings();
    const r = await api("ollama/start", {});
    $("modelStatus").textContent = clean(r.message);
  });
$("cancelButton").onclick = () =>
  api("cancel", {}).catch((e) => toast(e.message, true));
$("installEngine").onclick = () =>
  action(async () => {
    await api("engine/install", {});
    await waitForJob(false);
    await fields();
  });
$("syncButton").onclick = () =>
  action(async () => {
    await api("sync", {
      site: $("site").value,
      username: $("username").value.trim(),
    });
    await waitForJob(false);
  });
$("downloadGames").onclick = () =>
  action(async () => {
    const site = $("site").value,
      username = $("username").value.trim();
    const r = await fetch(
      "/api/games.pgn?" + new URLSearchParams({ site, username }),
      { headers: { "X-StockLlama": token } },
    );
    if (!r.ok)
      throw Error(
        r.status === 404
          ? "No stored games for this account"
          : r.status === 400
            ? "Enter a valid username"
            : "Download failed",
      );
    const url = URL.createObjectURL(await r.blob());
    const a = document.createElement("a");
    a.href = url;
    a.download = site + "-" + username + ".pgn";
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  });
$("chatForm").onsubmit = (e) => {
  e.preventDefault();
  action(async () => {
    const question = $("question").value.trim();
    if (question) chatMessage(question, true);
    $("question").value = "";
    const keep = replyKeeper();
    const r = await api("coach", { mode, index: drillIndex, question });
    keep(clean(r.text));
    chatMessage(r.text);
    hardware();
  });
};
$("moveForm").onsubmit = (e) => {
  e.preventDefault();
  if (shown !== boardData) {
    toast("Choose the last move in the list to play on");
    return;
  }
  if (mode === "drill" && boardData.correct) {
    toast("Choose Next position to go on");
    return;
  }
  if ($("move").value.trim()) action(() => sendMove($("move").value.trim()));
};
$("hint").onclick = async () => {
  // While a move is being sent, the server can already be one position ahead of this board.
  if (busy) return;
  const position = shown;
  try {
    const { text, move } = await api("hint", { mode, index: drillIndex });
    if (shown !== position) return;
    if (!move) return toast(text);
    drawArrow(hintPath, move);
    $("hintText").textContent = text;
    if (mode === "drill") updateHint();
  } catch (e) {
    toast(e.message, true);
  }
};
$("newGame").onclick = () =>
  action(async () => {
    boardData = await api("play", { reset: true, color: $("color").value });
    replies = [];
    setFlipped(false);
    drawBoard(moveSentence());
    playSounds(boardData.history.map((m) => m.san));
  });
// The mode changes only after the request, so a failed one leaves the word and the board as they were.
$("modeButton").onclick = () =>
  action(async () => {
    if (mode === "play") {
      boardData = await api("drill", { index: drillIndex });
      mode = "drill";
    } else {
      state = await api("state");
      boardData = state.board;
      mode = "play";
    }
    setModeUI();
    drawBoard();
  });
$("nextDrill").onclick = () =>
  action(async () => {
    await loadDrill(boardData.next ?? drillIndex);
  });
$("reveal").onclick = () =>
  action(async () => {
    const r = await api("drill", { index: drillIndex, reveal: true });
    $("workStatus").textContent = "Engine preferred " + r.solution;
  });
$("export").onclick = () =>
  action(async () => {
    const p = await api("export");
    const url = URL.createObjectURL(
      new Blob([JSON.stringify(p)], { type: "application/json" }),
    );
    const a = document.createElement("a");
    a.href = url;
    a.download = profile.username + ".json";
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  });
action(async () => {
  await refresh();
  if (state.job.busy) await waitForJob();
});
